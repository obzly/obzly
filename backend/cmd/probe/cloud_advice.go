package main

import (
	"context"
	"time"

	"obzly/internal/cloud/discovery"
	"obzly/internal/synthetics/spec"
)

// adviceRetryEvery: what still can't be read after a first retry (a region an organization policy
// blocks, say) is tried once a day, not at every cost refresh.
const adviceRetryEvery = 24 * time.Hour

// adviceLastSend bounds sending what was paid for when the probe stops or its config changes.
const adviceLastSend = 30 * time.Second

// refreshAdvice reads recommendations when they're due, or again what the last refresh couldn't
// read; true when state has something to keep.
func (p *probe) refreshAdvice(
	ctx context.Context, connection spec.CloudConnection, destination spec.Destination, state *discovery.CostState,
	scan *spec.CloudScan,
) bool {
	now := time.Now().UTC()
	switch {
	case adviceDue(state.AdviceAt, now):
		state.AdviceAt = now
		if !p.runAdvice(ctx, connection, destination, state, scan) {
			if ctx.Err() != nil {
				return false
			}
			// Tried again after a day, not at every refresh: reading it takes some 75 paid calls.
			state.AdviceAt = now.Add(adviceRetryAfter - spec.AdviceRefreshDays*24*time.Hour)
		}
	case adviceRetryDue(state.AdviceRetry, now):
		return p.retryAdvice(ctx, connection, destination, state, scan) || ctx.Err() == nil
	default:
		return false
	}
	return true
}

// runAdvice reads the connection's recommendations, commitments and purchase options and sends
// them to the Site; false when they weren't sent (tried again after a day). state gets
// what couldn't be read.
func (p *probe) runAdvice(
	ctx context.Context, connection spec.CloudConnection, destination spec.Destination, state *discovery.CostState,
	scan *spec.CloudScan,
) bool {
	runCtx, cancel := context.WithTimeout(ctx, adviceRunTimeout)
	result := discovery.CollectAdvice(runCtx, connection, p.cloudOptions(connection, false), time.Now())
	cancel()
	if scan.Cost != nil {
		scan.Cost.Advice = &result.Info
	}
	if !p.sendAdvice(ctx, connection, destination, result, scan) {
		return false
	}
	state.AdviceRetry = result.Retry
	return true
}

// retryAdvice reads again only what the last refresh couldn't, so a fixed permission or a passing
// error doesn't wait for the weekly refresh. No paid call is repeated, except once a day when the
// Site didn't take what they answered. False when nothing was sent.
func (p *probe) retryAdvice(
	ctx context.Context, connection spec.CloudConnection, destination spec.Destination, state *discovery.CostState,
	scan *spec.CloudScan,
) bool {
	runCtx, cancel := context.WithTimeout(ctx, adviceRunTimeout)
	result := discovery.RetryAdvice(
		runCtx,
		connection,
		p.cloudOptions(connection, false),
		*state.AdviceRetry,
		time.Now(),
	)
	cancel()
	if !p.sendAdvice(ctx, connection, destination, result, scan) {
		if result.Requests > 0 {
			state.AdviceRetry.After = time.Now().UTC().Add(adviceRetryEvery)
		}
		return false
	}
	state.AdviceRetry = result.Retry
	if state.AdviceRetry != nil {
		state.AdviceRetry.After = time.Now().UTC().Add(adviceRetryEvery)
	}
	return true
}

// sendAdvice also sends a refresh that was cut off once its paid calls were answered: only the free
// rest is then read again.
func (p *probe) sendAdvice(
	ctx context.Context, connection spec.CloudConnection, destination spec.Destination, result discovery.AdviceResult,
	scan *spec.CloudScan,
) bool {
	if scan.Cost != nil {
		scan.Cost.Requests += result.Requests
	}
	send := func(ctx context.Context, timeout time.Duration) error {
		sendCtx, cancel := context.WithTimeout(ctx, timeout)
		defer cancel()
		return p.sender.out.SendAdvice(sendCtx, destination, result.Batch)
	}
	err := send(ctx, costSendTimeout)
	if err != nil && ctx.Err() != nil {
		if !result.PaidPartRead() {
			return false
		}
		err = send(context.WithoutCancel(ctx), adviceLastSend)
	}
	if err != nil {
		scan.Errors = append(scan.Errors, "sending recommendations to the destination: "+err.Error())
		p.log.Warn("Failed to send cost recommendations", "connection", connection.Name, "error", err)
		return false
	}
	p.log.Info("Cloud cost recommendations", "connection", connection.Name,
		"recommendations", result.Info.Recommendations, "commitments", result.Info.Commitments,
		"options", result.Info.Options, "requests", result.Requests)
	return true
}

func adviceRetryDue(retry *discovery.AdviceRetry, now time.Time) bool {
	return retry != nil && !now.Before(retry.After)
}
