package main

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"math/rand/v2"
	"os"
	"path/filepath"
	"slices"
	"time"

	"obzly/internal/cloud/discovery"
	"obzly/internal/synthetics/report"
	"obzly/internal/synthetics/spec"
	"obzly/internal/util/recovery"
)

const (
	// costFirstRunWithin: a connection's first cost refresh comes soon, spread out.
	costFirstRunWithin = 3 * time.Minute
	costRunTimeout     = 30 * time.Minute
	// costSendTimeout bounds one batch: its chunks, their retries and the Site storing it.
	costSendTimeout     = 30 * time.Minute
	costProgressTimeout = 30 * time.Second
	// costOwnerCheckEvery: how soon a member notices that a connection became its own.
	costOwnerCheckEvery = time.Hour
	costRetryAfter      = 15 * time.Minute
	adviceRunTimeout    = 20 * time.Minute
	adviceRetryAfter    = 24 * time.Hour
)

// costFileState is how far a connection's cost was read, kept on its Site (for whichever member reads
// it next) and on disk; Scope resets it when what the connection reads or where it goes changes.
type costFileState struct {
	Scope     string              `json:"scope"`
	LastRunAt time.Time           `json:"lastRunAt"`
	State     discovery.CostState `json:"state"`
	// SavedAt: when the member on whose disk this is saved it.
	SavedAt time.Time `json:"savedAt,omitzero"`
	// OnSite, on disk only: the Site has this state too.
	OnSite bool `json:"onSite,omitempty"`
}

func hasUse(connection spec.CloudConnection, use string) bool {
	return slices.Contains(connection.Uses, use)
}

// readsCost: the connection reads its own billing data (not via another connection).
func readsCost(connection spec.CloudConnection) bool {
	return hasUse(connection, spec.UseCost) && connection.Cost != nil && connection.Cost.Scope != spec.CostScopeVia
}

// costLoop refreshes a connection's cost every RefreshHours on the member that owns it.
func (p *probe) costLoop(ctx context.Context, connection spec.CloudConnection, destination spec.Destination) {
	timer := time.NewTimer(time.Duration(rand.Int64N(int64(costFirstRunWithin))))
	defer timer.Stop()
	failures := 0
	for {
		select {
		case <-ctx.Done():
			return
		case <-timer.C:
		}
		if !p.owns(cloudKey(connection.ID)) {
			failures = 0
			timer.Reset(costOwnerCheckEvery)
			continue
		}
		wait, ok := p.refreshCost(ctx, connection, destination, time.Now().UTC())
		if ok {
			failures = 0
		} else {
			wait = retryIn(failures, wait)
			failures++
		}
		timer.Reset(wait)
	}
}

// refreshCost runs a refresh if one is due and returns when the next one is; false when the Site
// couldn't be reached or didn't take everything. The Site is asked first: another member may have
// read this connection already, and AWS charges for each time cost is read.
func (p *probe) refreshCost(
	ctx context.Context, connection spec.CloudConnection, destination spec.Destination, now time.Time,
) (wait time.Duration, ok bool) {
	every := costInterval(connection)
	wait = every // what a panic leaves: failed, tried again later
	defer recovery.Log(p.log, "cloud cost refresh")
	saved, err := p.costProgress(ctx, connection, destination)
	if err != nil {
		if ctx.Err() == nil {
			message := "couldn't read progress from the Site: " + err.Error()
			p.reportCost(ctx, connection, spec.CloudScan{
				Kind: spec.ScanCost, StartedAt: now, Errors: []string{message}, Cost: &spec.CostScanInfo{},
				Uses: map[string]spec.UseResult{spec.UseCost: {State: spec.UseError, Message: message}},
			})
		}
		return every, false
	}
	state, readAgain := saved.State.Prepared(trackedTags(connection))
	if rest := saved.LastRunAt.Add(every).Sub(now); rest > 0 && !readAgain {
		return min(rest, every), true
	}
	saved.State = state
	return every, p.runCost(ctx, connection, destination, saved)
}

// runCost reads what changed, sends it and reports; false when the Site didn't take all of it, which
// is then read again soon.
func (p *probe) runCost(
	ctx context.Context, connection spec.CloudConnection, destination spec.Destination, saved costFileState,
) bool {
	// Shutdown waits a moment for it: what was paid for is still sent and saved.
	p.running.Add(1)
	defer p.running.Add(-1)
	runCtx, cancel := context.WithTimeout(ctx, costRunTimeout)
	result := discovery.CollectCost(runCtx, connection, saved.State, p.cloudOptions(connection, false), time.Now())
	cancel()
	if ctx.Err() != nil {
		return false
	}
	sentAll := true
	for _, delivery := range result.Deliveries {
		sendCtx, cancelSend := context.WithTimeout(ctx, costSendTimeout)
		err := p.sender.out.SendCost(sendCtx, destination, delivery.Batch)
		cancelSend()
		if err != nil {
			sentAll = false
			result.Scan.Errors = append(result.Scan.Errors, "sending to the destination: "+err.Error())
			result.Scan.Uses[spec.UseCost] = spec.UseResult{
				State: spec.UseError, Message: "couldn't send cost to the Site: " + err.Error(),
			}
			break
		}
		delivery.Record(&saved.State)
	}
	if sentAll {
		saved.LastRunAt = time.Now().UTC()
	}
	p.saveCostProgress(ctx, connection, destination, saved)
	if sentAll && ctx.Err() == nil && p.refreshAdvice(ctx, connection, destination, &saved.State, &result.Scan) {
		p.saveCostProgress(ctx, connection, destination, saved)
	}
	p.reportCost(ctx, connection, result.Scan)
	return sentAll
}

func (p *probe) reportCost(ctx context.Context, connection spec.CloudConnection, scan spec.CloudScan) {
	scan.Probe = p.instance
	reportCtx, cancelReport := context.WithTimeout(ctx, cloudReportTimeout)
	defer cancelReport()
	if err := p.api.reportCloudScan(reportCtx, connection.ID, scan); err != nil {
		p.log.Warn("Failed to report a cost refresh", "connection", connection.Name, "error", err)
	}
	p.log.Info("Cloud cost refresh", "connection", connection.Name, "source", scan.Cost.Source,
		"rows", scan.Cost.Rows, "requests", scan.Cost.Requests, "state", scan.Uses[spec.UseCost].State)
}

// retryIn is the wait after a refresh failed (failures times before): costRetryAfter, then twice as
// long each time, never more than the usual interval.
func retryIn(failures int, every time.Duration) time.Duration {
	return min(costRetryAfter<<min(failures, 10), every)
}

// adviceDue: recommendations are read once a week.
func adviceDue(last, now time.Time) bool {
	return last.IsZero() || now.Sub(last) >= spec.AdviceRefreshDays*24*time.Hour
}

// costProgress is how far the connection was read. The Site's state counts, except when this member
// saved a newer one that the Site didn't take, or the Site keeps none (before v1.3.11).
func (p *probe) costProgress(
	ctx context.Context, connection spec.CloudConnection, destination spec.Destination,
) (costFileState, error) {
	local := p.loadCostState(connection)
	ctx, cancel := context.WithTimeout(ctx, costProgressTimeout)
	defer cancel()
	data, err := p.sender.out.CostProgress(ctx, destination, connection.ID)
	if errors.Is(err, report.ErrNotSupported) {
		return local, nil
	}
	if err != nil {
		return costFileState{}, err
	}
	var saved costFileState
	if data != nil && (json.Unmarshal(data, &saved) != nil || saved.Scope != costScope(connection)) {
		saved = costFileState{}
	}
	if !local.OnSite && local.SavedAt.After(saved.SavedAt) {
		return local, nil
	}
	return saved, nil
}

// saveCostProgress also runs when ctx has ended: what was sent isn't read again then.
func (p *probe) saveCostProgress(
	ctx context.Context, connection spec.CloudConnection, destination spec.Destination, saved costFileState,
) {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), costProgressTimeout)
	defer cancel()
	saved.Scope, saved.SavedAt, saved.OnSite = costScope(connection), time.Now().UTC(), false
	data, err := json.Marshal(saved)
	if err == nil {
		err = p.sender.out.SaveCostProgress(ctx, destination, spec.CostProgress{
			ConnectionID: connection.ID, State: data,
		})
	}
	if err != nil && !errors.Is(err, report.ErrNotSupported) {
		p.log.Warn("Failed to save a connection's cost progress on its Site", "connection", connection.Name,
			"error", err)
	}
	saved.OnSite = err == nil
	p.saveCostState(connection, saved)
}

func (p *probe) loadCostState(connection spec.CloudConnection) costFileState {
	data, err := os.ReadFile(p.costStatePath(connection))
	if err != nil {
		return costFileState{}
	}
	var saved costFileState
	if json.Unmarshal(data, &saved) != nil || saved.Scope != costScope(connection) {
		return costFileState{}
	}
	return saved
}

func (p *probe) saveCostState(connection spec.CloudConnection, saved costFileState) {
	path := p.costStatePath(connection)
	data, err := json.Marshal(saved)
	if err == nil {
		err = os.MkdirAll(filepath.Dir(path), 0o700)
	}
	if err == nil {
		err = os.WriteFile(path+".tmp", data, 0o600)
	}
	if err == nil {
		err = os.Rename(path+".tmp", path)
	}
	if err != nil {
		p.log.Warn("Failed to save a connection's cost state", "connection", connection.Name, "error", err)
	}
}

func (p *probe) costStatePath(connection spec.CloudConnection) string {
	return filepath.Join(filepath.Dir(p.cachePath), "cloud", connection.ID+".cost.json")
}

// costScope identifies what a connection reads for cost and where it goes: its account and sign-in,
// its destination, and the cost settings except how often they refresh and the tracked tags (a change
// of those only reads the export again).
func costScope(connection spec.CloudConnection) string {
	scope := struct {
		Provider, ScopeID, Access, Identity, DestinationID string
		Cost                                               spec.CostSettings
	}{Provider: connection.Provider, ScopeID: connection.ScopeID, Access: connection.Access,
		Identity: connection.Identity, DestinationID: connection.DestinationID}
	if connection.Cost != nil {
		scope.Cost = *connection.Cost
		scope.Cost.RefreshHours, scope.Cost.TrackedTags = 0, nil
	}
	encoded, _ := json.Marshal(scope)
	digest := sha256.Sum256(encoded)
	return hex.EncodeToString(digest[:])
}

func trackedTags(connection spec.CloudConnection) []string {
	if connection.Cost == nil {
		return nil
	}
	return connection.Cost.TrackedTags
}

func costInterval(connection spec.CloudConnection) time.Duration {
	hours := spec.DefaultCostRefreshHours
	if connection.Cost != nil && connection.Cost.RefreshHours > 0 {
		hours = connection.Cost.RefreshHours
	}
	hours = min(max(hours, spec.MinCostRefreshHours), spec.MaxCostRefreshHours)
	return time.Duration(hours) * time.Hour
}
