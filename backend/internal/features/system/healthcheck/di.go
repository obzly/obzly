package system_healthcheck

import (
	"sync"
	"time"

	"obzly/internal/features/disk"
	"obzly/internal/storage"
)

var healthcheckService = &HealthcheckService{
	disk.GetDiskService(),
	&databaseCheck{storage.GetDb, sync.Mutex{}, time.Time{}, nil},
}
var healthcheckController = &HealthcheckController{
	healthcheckService,
}

func GetHealthcheckController() *HealthcheckController {
	return healthcheckController
}
