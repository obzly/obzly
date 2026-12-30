package main

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"math/rand/v2"
	"os"
	"path/filepath"
	"time"

	"obzly/internal/cloud/discovery"
	"obzly/internal/synthetics/report"
	"obzly/internal/synthetics/spec"
	"obzly/internal/util/recovery"
)

const (
	// postureFirstRunWithin: a connection's first posture refresh comes soon, spread out.
	postureFirstRunWithin = 5 * time.Minute
	postureRunTimeout     = 45 * time.Minute
	postureSendTimeout    = 30 * time.Minute
	// postureOwnerCheckEvery: how soon a member notices that a connection became its own.
	postureOwnerCheckEvery = time.Hour
	postureLastReadTimeout = 30 * time.Second
)

// postureFileState keeps the last refresh's time across restarts; the Site keeps the findings.
type postureFileState struct {
	LastRunAt time.Time `json:"lastRunAt"`
	// DestinationID: where it went ("" before v1.3.11). Another project has none of it yet.
	DestinationID string `json:"destinationId,omitempty"`
	// TooLarge is what the connection covered when its Site couldn't store the refresh: once it
	// covers something else, the next one comes soon.
	TooLarge string `json:"tooLarge,omitempty"`
}

// postureLoop refreshes a connection's posture every RefreshHours on the member that owns it.
func (p *probe) postureLoop(ctx context.Context, connection spec.CloudConnection, destination spec.Destination) {
	timer := time.NewTimer(time.Duration(rand.Int64N(int64(postureFirstRunWithin))))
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
			timer.Reset(postureOwnerCheckEvery)
			continue
		}
		wait, ok := p.refreshPosture(ctx, connection, destination, time.Now().UTC())
		if ok {
			failures = 0
		} else {
			wait = retryIn(failures, wait)
			failures++
		}
		timer.Reset(wait)
	}
}

// refreshPosture runs a refresh if one is due and returns when the next one is; false when the Site
// didn't take it.
func (p *probe) refreshPosture(
	ctx context.Context, connection spec.CloudConnection, destination spec.Destination, now time.Time,
) (wait time.Duration, ok bool) {
	every := postureInterval(connection)
	if last := p.postureLastRead(ctx, connection, destination); !last.IsZero() {
		if rest := last.Add(every).Sub(now); rest > 0 {
			return min(rest, every), true
		}
	}
	return every, p.runPosture(ctx, connection, destination)
}

// postureLastRead is when this or another member last read the connection. A Site that is
// unreachable or older than v1.3.11 can't tell: only this member's own refreshes count then.
func (p *probe) postureLastRead(
	ctx context.Context, connection spec.CloudConnection, destination spec.Destination,
) time.Time {
	own := p.loadPostureState(connection).LastRunAt
	ctx, cancel := context.WithTimeout(ctx, postureLastReadTimeout)
	defer cancel()
	stored, err := p.sender.out.PostureLastRead(ctx, destination, connection.ID)
	if err != nil {
		if !errors.Is(err, report.ErrNotSupported) {
			p.log.Warn("Failed to ask a Site when a connection's posture was last read", "connection",
				connection.Name, "error", err)
		}
		return own
	}
	if stored.After(own) {
		return stored
	}
	return own
}

// runPosture reads, sends and reports one refresh; false when the Site didn't take it, which then
// changed nothing there and is tried again soon. One that is too large for the Site counts as done:
// it would be again, so it waits for the next interval.
func (p *probe) runPosture(
	ctx context.Context, connection spec.CloudConnection, destination spec.Destination,
) bool {
	defer recovery.Log(p.log, "cloud posture refresh")
	runCtx, cancel := context.WithTimeout(ctx, postureRunTimeout)
	result := discovery.CollectPosture(runCtx, connection, p.cloudOptions(connection, false), time.Now())
	cancel()
	if ctx.Err() != nil {
		return false
	}
	sent, tooLarge := true, ""
	if len(result.Batch.Runs) > 0 {
		sendCtx, cancelSend := context.WithTimeout(ctx, postureSendTimeout)
		if err := p.sender.out.SendPosture(sendCtx, destination, result.Batch); err != nil {
			message := "couldn't send posture to the Site: " + err.Error()
			if reason, never := report.TooLarge(err); never {
				tooLarge = postureCovers(connection)
				message = tooManyFindings(len(result.Batch.Findings), reason)
			} else {
				sent = false
			}
			result.Scan.Errors = append(result.Scan.Errors, message)
			result.Scan.Uses[spec.UsePosture] = spec.UseResult{State: spec.UseError, Message: message}
		}
		cancelSend()
	}
	result.Scan.Probe = p.instance
	reportCtx, cancelReport := context.WithTimeout(ctx, cloudReportTimeout)
	if err := p.api.reportCloudScan(reportCtx, connection.ID, result.Scan); err != nil {
		p.log.Warn("Failed to report a posture refresh", "connection", connection.Name, "error", err)
	}
	cancelReport()
	p.log.Info("Cloud posture refresh", "connection", connection.Name, "findings", result.Scan.Posture.Findings,
		"native", len(result.Scan.Posture.Native), "baseline", len(result.Scan.Posture.Baseline),
		"state", result.Scan.Uses[spec.UsePosture].State)
	if sent {
		p.savePostureState(connection, postureFileState{
			LastRunAt: time.Now().UTC(), DestinationID: destination.ID, TooLarge: tooLarge,
		})
	}
	return sent
}

func tooManyFindings(findings int, reason string) string {
	return fmt.Sprintf("too many findings to store (%d): %s. The last stored findings stay. Limit the connection "+
		"to fewer regions, or split its accounts over several connections", findings, reason)
}

// postureCovers identifies what a connection reads for posture.
func postureCovers(connection spec.CloudConnection) string {
	covers := cloudScope(connection)
	if connection.Posture != nil {
		covers += connection.Posture.Source
	}
	digest := sha256.Sum256([]byte(covers))
	return hex.EncodeToString(digest[:])
}

func (p *probe) loadPostureState(connection spec.CloudConnection) postureFileState {
	var saved postureFileState
	if data, err := os.ReadFile(p.postureStatePath(connection)); err == nil {
		_ = json.Unmarshal(data, &saved)
	}
	if saved.DestinationID != "" && saved.DestinationID != connection.DestinationID ||
		saved.TooLarge != "" && saved.TooLarge != postureCovers(connection) {
		return postureFileState{}
	}
	return saved
}

func (p *probe) savePostureState(connection spec.CloudConnection, saved postureFileState) {
	path := p.postureStatePath(connection)
	data, err := json.Marshal(saved)
	if err == nil {
		err = os.MkdirAll(filepath.Dir(path), 0o700)
	}
	if err == nil {
		err = os.WriteFile(path, data, 0o600)
	}
	if err != nil {
		p.log.Warn("Failed to save a connection's posture state", "connection", connection.Name, "error", err)
	}
}

func (p *probe) postureStatePath(connection spec.CloudConnection) string {
	return filepath.Join(filepath.Dir(p.cachePath), "cloud", connection.ID+".posture.json")
}

func postureInterval(connection spec.CloudConnection) time.Duration {
	hours := spec.DefaultPostureRefreshHours
	if connection.Posture != nil && connection.Posture.RefreshHours > 0 {
		hours = connection.Posture.RefreshHours
	}
	hours = min(max(hours, spec.MinPostureRefreshHours), spec.MaxPostureRefreshHours)
	return time.Duration(hours) * time.Hour
}
