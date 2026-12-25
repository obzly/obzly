package rum_apps

import (
	"obzly/internal/features/audit_logs"
	system_health "obzly/internal/features/system/health"
)

var service = &Service{audit_logs.GetAuditLogService(), system_health.GetService()}

var controller = &Controller{service}

func GetController() *Controller { return controller }
