package metrics_promapi

import (
	"time"

	"obzly/internal/cache"
	"obzly/internal/config"
	"obzly/internal/query/resultcache"
	"obzly/internal/util/querylimit"
)

var metricsQueryService = &MetricsQueryService{
	func() time.Duration { return time.Duration(config.GetEnv().PrometheusAPITimeoutSeconds) * time.Second },
}

var controller = &Controller{
	metricsQueryService,
	querylimit.New(cache.GetCache(), "promapi", config.GetEnv().PrometheusAPIConcurrency, slotWait),
	newReplicaLimit(config.GetEnv().PrometheusAPIReplicaConcurrency),
	resultcache.New(cache.GetCache()),
}

func GetService() *MetricsQueryService {
	return metricsQueryService
}

func GetController() *Controller {
	return controller
}
