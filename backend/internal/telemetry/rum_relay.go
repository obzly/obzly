package telemetry

import "github.com/prometheus/client_golang/prometheus"

// RumRelayRequests: result is one of a fixed set of words, and site is empty for a
// Site id that isn't one taking visitor data, as that is the sender's input.
var RumRelayRequests = factory.NewCounterVec(prometheus.CounterOpts{
	Namespace: namespace,
	Name:      "rum_relay_requests_total",
	Help:      "Visitors' RUM requests to a control plane's /ingest/<siteId>/v1/rum, by Site and what became of them.",
}, []string{"site", "result"})
