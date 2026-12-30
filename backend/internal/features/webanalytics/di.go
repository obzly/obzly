package webanalytics

import (
	"sync"
	"time"

	"obzly/internal/cache"
	"obzly/internal/features/audit_logs"
	logs_core "obzly/internal/features/logs/core"
	"obzly/internal/storage/segments"
	"obzly/internal/util/geoip"
	"obzly/internal/util/logger"
)

var repo = &repository{}

var geo = geoip.GetCountryDB()

var splits = newSharedSplitMemory(cache.GetCache)

var retries = newHourRetries(cache.GetCache)

var builder = &Builder{repo, logs_core.GetLogCoreRepository, geo, logger.GetLogger(), utcNow, splits,
	(&segments.SegmentRepository{}).ListSlimBetween, retries, newSliceCache(cache.GetCache), time.Time{}}

var service = &Service{repo, logs_core.GetLogCoreRepository, geo, audit_logs.GetAuditLogService(), utcNow,
	newLiveCache(utcNow), splits, newSliceCache(cache.GetCache), retries, &sync.Map{}}

var controller = &Controller{service}

func GetBuilder() *Builder { return builder }

func GetController() *Controller { return controller }

// GetService serves query jobs (logs/queryjobs), which run reports outside a request.
func GetService() *Service { return service }

func utcNow() time.Time { return time.Now().UTC() }
