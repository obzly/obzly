package telemetry

import "github.com/prometheus/client_golang/prometheus"

// RUMRequests and RUMEvents carry only a fixed set of results: a web app, key
// or origin is the sender's input.
var (
	RUMRequests = factory.NewCounterVec(prometheus.CounterOpts{
		Namespace: namespace,
		Name:      "rum_requests_total",
		Help:      "Visitors' RUM requests to this Site by result: accepted, or why they were refused or ignored.",
	}, []string{"result"})

	RUMEvents = factory.NewCounterVec(prometheus.CounterOpts{
		Namespace: namespace,
		Name:      "rum_events_total",
		Help:      "RUM events by result: accepted, invalid (dropped by validation) or lost (accepted but never queued).",
	}, []string{"result"})

	RUMBufferedBytes = factory.NewGauge(prometheus.GaugeOpts{
		Namespace: namespace,
		Name:      "rum_buffered_bytes",
		Help:      "RUM events held in memory before they are queued, at most a second's worth; lost on a hard kill.",
	})
)
