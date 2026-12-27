package logs_queryjobs

import (
	"context"
	"time"

	"obzly/internal/cache"
	"obzly/internal/config"
	logs_querying "obzly/internal/features/logs/querying"
	"obzly/internal/storage/segments"
	"obzly/internal/util/leaderlock"
	"obzly/internal/util/logger"
)

var queryJobService = &QueryJobService{
	store:        &jobStore{cache.GetCache()},
	results:      &resultStore{},
	queryService: logs_querying.GetLogQueryService(),
	logger:       logger.GetLogger(),
	running:      map[string]context.CancelFunc{},
	finished:     map[string]chan struct{}{},
	replica:      hostname(),
	limits:       defaultLimits(),
	kinds:        defaultKinds(),
}

var queryJobController = &QueryJobController{queryJobService}

// expireEvery is how often stored results past their TTL are deleted.
const expireEvery = 5 * time.Minute

func GetQueryJobService() *QueryJobService {
	return queryJobService
}

func GetQueryJobController() *QueryJobController {
	return queryJobController
}

// SetUp gives the service its storage, from the Site's configuration: rows
// under dataDir/query-jobs, and in the object store when there is one. Call
// once at startup on replicas that serve the API.
func SetUp(dataDir string, store *segments.ObjectStore) {
	env := config.GetEnv()
	queryJobService.results = &resultStore{
		dir:     segments.QueryJobsDir(dataDir),
		store:   store,
		ttl:     time.Duration(env.QueryJobResultTTLMinutes) * time.Minute,
		uploads: queryJobService.store,
	}
	queryJobService.slots = make(chan struct{}, env.QueryJobConcurrency)
	queryJobService.limits = jobLimits{
		perUser:     env.QueryJobsPerUser,
		resultBytes: int64(env.QueryJobResultMaxMB) << 20,
		userBytes:   int64(env.QueryJobResultsPerUserMB) << 20,
		totalBytes:  segments.ScratchResultsLimit(int64(env.QueryJobResultsTotalMB) << 20),
		orphanAfter: time.Duration(env.QueryJobOrphanSeconds) * time.Second,
	}
}

func defaultLimits() jobLimits {
	return jobLimits{
		perUser:     config.DefaultQueryJobsPerUser,
		resultBytes: config.DefaultQueryJobResultMaxMB << 20,
		userBytes:   config.DefaultQueryJobResultsPerUserMB << 20,
		totalBytes:  config.DefaultQueryJobResultsTotalMB << 20,
		orphanAfter: config.DefaultQueryJobOrphanSeconds * time.Second,
	}
}

// RunExpiry deletes expired results until ctx ends: this replica's local
// copies on every tick, the shared objects on one replica per interval.
func RunExpiry(ctx context.Context) {
	log := logger.GetLogger()
	_ = queryJobService.ExpireResults(ctx, false)
	ticker := time.NewTicker(expireEvery)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
		if err := queryJobService.ExpireResults(ctx, false); err != nil {
			log.Warn("Failed to expire local query results", "error", err)
		}
		_, err := leaderlock.RunAtMostEvery(ctx, cache.GetCache(), "query-job-results-expiry", expireEvery,
			time.Minute, func(ctx context.Context) error { return queryJobService.ExpireResults(ctx, true) })
		if err != nil {
			log.Warn("Failed to expire stored query results", "error", err)
		}
	}
}
