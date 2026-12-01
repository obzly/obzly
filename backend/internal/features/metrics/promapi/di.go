package metrics_promapi

var metricsQueryService = &MetricsQueryService{}

var controller = &Controller{metricsQueryService}

func GetController() *Controller {
	return controller
}
