package main

import (
	"context"
	"encoding/json"
	"errors"
	"time"

	"obzly/internal/synthetics/report"
	"obzly/internal/synthetics/spec"
	"obzly/internal/util/recovery"
)

// retiredCostEvery: a Site is told again this often, in case it was down, wasn't upgraded yet or got
// one more batch from a member with an older config.
const retiredCostEvery = time.Hour

// scheduleRetiredCost starts the loop that tells Sites which connections stopped reading cost; called
// from apply with p.mu held.
func (p *probe) scheduleRetiredCost(ctx context.Context, config *spec.ProbeConfig,
	destinations map[string]spec.Destination, wanted map[string]bool,
) {
	if len(config.RetiredCost) == 0 {
		return
	}
	type retirement struct {
		ConnectionID string
		Destination  spec.Destination
	}
	var retired []retirement
	for _, item := range config.RetiredCost {
		if destination, ok := destinations[item.DestinationID]; ok {
			retired = append(retired, retirement{item.ConnectionID, destination})
		}
	}
	encoded, _ := json.Marshal(retired)
	const key = "retired-cost"
	wanted[key] = true
	if current, ok := p.checks[key]; ok {
		if current.fingerprint == string(encoded) {
			return
		}
		current.cancel()
	}
	loopCtx, cancel := context.WithCancel(ctx)
	p.checks[key] = &scheduled{fingerprint: string(encoded), cancel: cancel}
	go func() {
		ticker := time.NewTicker(retiredCostEvery)
		defer ticker.Stop()
		for {
			for _, item := range retired {
				if loopCtx.Err() == nil && p.owns(cloudKey(item.ConnectionID)) {
					p.sendRetiredCost(loopCtx, item.ConnectionID, item.Destination)
				}
			}
			select {
			case <-loopCtx.Done():
				return
			case <-ticker.C:
			}
		}
	}()
}

func (p *probe) sendRetiredCost(ctx context.Context, connectionID string, destination spec.Destination) {
	defer recovery.Log(p.log, "retired cost")
	ctx, cancel := context.WithTimeout(ctx, costProgressTimeout)
	defer cancel()
	err := p.sender.out.SaveCostProgress(ctx, destination, spec.CostProgress{ConnectionID: connectionID, Retired: true})
	if err != nil && ctx.Err() == nil && !errors.Is(err, report.ErrNotSupported) {
		p.log.Warn("Failed to tell a Site that a connection stopped reading cost", "connection", connectionID,
			"error", err)
	}
}
