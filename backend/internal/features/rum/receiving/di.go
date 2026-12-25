package rum_receiving

import (
	"context"
	"net/netip"
	"time"

	"obzly/internal/config"
	"obzly/internal/features/ingestion"
	rum_apps "obzly/internal/features/rum/apps"
	rum_core "obzly/internal/features/rum/core"
	rum_usage "obzly/internal/features/rum/usage"
	"obzly/internal/util/geoip"
	"obzly/internal/util/logger"
	"obzly/internal/util/rate_limit"
	"obzly/internal/util/uploadslots"
)

var service = &Service{
	rum_apps.ActiveByKey,
	rum_apps.ActiveApps,
	config.GetEnv,
	rate_limit.NewKeyedLimiter[netip.Prefix](
		rum_core.AddressRequestsPerSecond, rum_core.AddressBurst, rum_core.MaxAddresses),
	newLimits(rum_usage.GetCounter(), "rum:events"),
	ingestion.GetTracker(),
	geoip.GetCountryDB(),
	&pressure{fill: logsQueueFill, now: utcNow},
	newBatcher(publishRows, heldMaxBytes, logger.GetLogger()),
	uploadslots.New(uploadLimits),
	logger.GetLogger(),
	utcNow,
	rum_apps.Loaded,
}

var controller = &Controller{service}

var stopCounting context.CancelFunc

func GetController() *Controller { return controller }

// Start runs what works behind the requests, until Stop.
func Start() {
	var ctx context.Context
	ctx, stopCounting = context.WithCancel(context.Background())
	service.batcher.start()
	go service.limits.usage.Run(ctx)
}

// Stop queues the events still held here. Call it once requests have ended and
// before segments are flushed: without an ingest buffer they go into one.
func Stop() {
	if stopCounting == nil {
		return
	}
	service.batcher.Stop()
	service.limits.usage.Flush()
	stopCounting()
}

func utcNow() time.Time { return time.Now().UTC() }
