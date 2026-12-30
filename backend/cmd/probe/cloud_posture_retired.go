package main

import (
	"context"
	"encoding/json"
	"time"

	"obzly/internal/synthetics/spec"
	"obzly/internal/util/recovery"
)

// retiredPostureEvery: a Site is told again this often, in case it was down, wasn't upgraded yet or
// got one more refresh from a member with an older config.
const retiredPostureEvery = time.Hour

// scheduleRetiredPosture starts the loop that tells Sites which connections stopped reading posture;
// called from apply with p.mu held.
func (p *probe) scheduleRetiredPosture(ctx context.Context, config *spec.ProbeConfig,
	destinations map[string]spec.Destination, wanted map[string]bool,
) {
	type retirement struct {
		Connection  spec.RetiredPosture
		Destination spec.Destination
	}
	var retired []retirement
	for _, item := range config.RetiredPosture {
		if destination, ok := destinations[item.DestinationID]; ok {
			retired = append(retired, retirement{item, destination})
		}
	}
	if len(retired) == 0 {
		return
	}
	encoded, _ := json.Marshal(retired)
	const key = "retired-posture"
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
		ticker := time.NewTicker(retiredPostureEvery)
		defer ticker.Stop()
		for {
			for _, item := range retired {
				if loopCtx.Err() == nil && p.owns(cloudKey(item.Connection.ConnectionID)) {
					p.sendRetiredPosture(loopCtx, item.Connection, item.Destination)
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

// sendRetiredPosture sends a refresh with nothing but the note; a Site before v1.3.11 ignores it.
func (p *probe) sendRetiredPosture(ctx context.Context, connection spec.RetiredPosture, destination spec.Destination) {
	defer recovery.Log(p.log, "retired posture")
	ctx, cancel := context.WithTimeout(ctx, cloudReportTimeout)
	defer cancel()
	err := p.sender.out.SendPosture(ctx, destination, spec.PostureBatch{
		ConnectionID: connection.ConnectionID, ConnectionName: connection.ConnectionName,
		Provider: connection.Provider, ScannedAt: time.Now().UTC(), Retired: true,
	})
	if err != nil && ctx.Err() == nil {
		p.log.Warn("Failed to tell a Site that a connection stopped reading posture", "connection",
			connection.ConnectionID, "error", err)
	}
}
