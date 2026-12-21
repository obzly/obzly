package aiusage

import (
	"time"

	"obzly/internal/config"
	"obzly/internal/features/audit_logs"
	projects_services "obzly/internal/features/projects/services"
	"obzly/internal/storage/segments"
	"obzly/internal/util/logger"
)

var segmentRepository = &segments.SegmentRepository{}

var rollups = &usageRollups{
	store:        &rollupStore{},
	enabled:      func() bool { return config.GetEnv().AIUsageRollups.On() },
	listSegments: segmentRepository.ListSlimBetween,
	log:          logger.GetLogger(),
}

var aiUsageService = &AIUsageService{
	projects_services.GetProjectService(),
	audit_logs.GetAuditLogService(),
	valkeySpendCache{},
	storedSpend{},
	func() int64 { return config.GetEnv().QueryMaxScanBytes },
	rollups,
}

var rollupBuilder = &RollupBuilder{rollups, logger.GetLogger(), func() time.Time { return time.Now().UTC() }}

var aiUsageController = &AIUsageController{
	aiUsageService,
}

var budgetController = &BudgetController{
	aiUsageService,
}

func GetAIUsageController() *AIUsageController {
	return aiUsageController
}

func GetBudgetController() *BudgetController {
	return budgetController
}

func GetAIUsageService() *AIUsageService {
	return aiUsageService
}

// GetRollupBuilder builds the hourly AI usage rollups (worker).
func GetRollupBuilder() *RollupBuilder {
	return rollupBuilder
}
