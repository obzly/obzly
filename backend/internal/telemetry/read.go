package telemetry

import (
	"github.com/prometheus/client_golang/prometheus"
	dto "github.com/prometheus/client_model/go"
)

// Sum adds up a counter, gauge or histogram (its observation count) over the series whose
// labels match, so a process can read its own metrics without a scrape.
func Sum(collector prometheus.Collector, matches func(labels map[string]string) bool) float64 {
	total := 0.0
	Each(collector, func(labels map[string]string, value float64) {
		if matches == nil || matches(labels) {
			total += value
		}
	})
	return total
}

// Each calls fn with every series of collector.
func Each(collector prometheus.Collector, fn func(labels map[string]string, value float64)) {
	metrics := make(chan prometheus.Metric)
	go func() {
		collector.Collect(metrics)
		close(metrics)
	}()
	for metric := range metrics {
		var out dto.Metric
		if metric.Write(&out) != nil {
			continue
		}
		labels := make(map[string]string, len(out.GetLabel()))
		for _, pair := range out.GetLabel() {
			labels[pair.GetName()] = pair.GetValue()
		}
		switch {
		case out.Counter != nil:
			fn(labels, out.GetCounter().GetValue())
		case out.Gauge != nil:
			fn(labels, out.GetGauge().GetValue())
		case out.Histogram != nil:
			fn(labels, float64(out.GetHistogram().GetSampleCount()))
		}
	}
}
