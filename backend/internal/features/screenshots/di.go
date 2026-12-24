package screenshots

import (
	"sync"
	"time"

	"obzly/internal/util/logger"
	rate_limit "obzly/internal/util/rate_limit"
)

// service is built on first use: where pictures go depends on the loaded config.
var service = sync.OnceValue(func() *Service {
	return &Service{logger.GetLogger(), newStore(), func() time.Time { return time.Now().UTC() }}
})

var controller = sync.OnceValue(func() *Controller {
	return &Controller{
		service(), rate_limit.NewNamedRateLimiter("synthetic-screenshots"),
		rate_limit.NewNamedRateLimiter("synthetic-screenshots-passed"),
	}
})

func GetService() *Service { return service() }

func GetController() *Controller { return controller() }
