package logs_querying

import (
	"obzly/internal/cache"
	projects_services "obzly/internal/features/projects/services"
	"obzly/internal/util/logger"
	"obzly/internal/util/querylimit"
)

var concurrentQueryLimiter = NewConcurrentQueryLimiter(querylimit.NewSlots(cache.GetCache(), 0), logger.GetLogger())

var queryValidator = &QueryValidator{
	logger.GetLogger(),
}

var logQueryService = &LogQueryService{
	projects_services.GetProjectService(),
	concurrentQueryLimiter,
	queryValidator,
	logger.GetLogger(),
	cache.GetCache(),
}

var logQueryController = &LogQueryController{
	logQueryService,
}

func GetLogQueryService() *LogQueryService {
	return logQueryService
}

func GetLogQueryController() *LogQueryController {
	return logQueryController
}
