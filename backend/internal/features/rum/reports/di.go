package rum_reports

import (
	"time"

	"obzly/internal/cache"
	logs_core "obzly/internal/features/logs/core"
	rum_apps "obzly/internal/features/rum/apps"
	"obzly/internal/util/logger"
	"obzly/internal/util/querylimit"
)

var service = &Service{
	store{},
	logs_core.GetRUMRepository,
	rum_apps.GetApp,
	querylimit.New(cache.GetCache(), "rum", 4, 30*time.Second),
	newAnswerCache(),
	utcNow,
}

var controller = &Controller{service}

var builder = &Builder{
	logs:     logs_core.GetRUMRepository,
	projects: rum_apps.ProjectsWithApps,
	behind:   ingestBehind,
	log:      logger.GetLogger(),
	now:      utcNow,
}

func GetController() *Controller { return controller }

func GetBuilder() *Builder { return builder }

func utcNow() time.Time { return time.Now().UTC() }
