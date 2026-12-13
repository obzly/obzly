package system_health

import (
	audit_logs "obzly/internal/features/audit_logs"
	projects_services "obzly/internal/features/projects/services"
)

var service = &Service{
	projectService:  projects_services.GetProjectService(),
	auditLogService: audit_logs.GetAuditLogService(),
}

var controller = &Controller{service}

func GetService() *Service {
	return service
}

func GetController() *Controller {
	return controller
}
