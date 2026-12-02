package traces_jaeger

import (
	"time"

	"obzly/internal/cache"
	"obzly/internal/util/querylimit"
)

var jaegerService = &JaegerService{
	querylimit.New(cache.GetCache(), "jaeger-lookups", 8, 30*time.Second),
}

var jaegerController = &JaegerController{
	jaegerService,
}

func GetJaegerController() *JaegerController {
	return jaegerController
}
