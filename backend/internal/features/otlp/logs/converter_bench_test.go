package otlp_logs

import (
	"fmt"
	"testing"

	commonv1 "go.opentelemetry.io/proto/otlp/common/v1"
	logsv1 "go.opentelemetry.io/proto/otlp/logs/v1"
	resourcev1 "go.opentelemetry.io/proto/otlp/resource/v1"
)

// Benchmark_ConvertResourceLogs_10k: a collector export of 10,000 records
// from 10 pods, each with Kubernetes resource attributes.
func Benchmark_ConvertResourceLogs_10k(b *testing.B) {
	resourceLogs := benchResourceLogs(10, 1_000)
	b.ReportAllocs()
	for b.Loop() {
		if items := ConvertResourceLogs(resourceLogs); len(items) != 10_000 {
			b.Fatalf("converted %d records", len(items))
		}
	}
}

func benchResourceLogs(resources, records int) []*logsv1.ResourceLogs {
	result := make([]*logsv1.ResourceLogs, resources)
	for r := range result {
		var resourceAttributes []*commonv1.KeyValue
		for _, key := range []string{
			"service.name", "service.namespace", "service.version", "k8s.pod.name", "k8s.pod.uid",
			"k8s.namespace.name", "k8s.node.name", "k8s.deployment.name", "k8s.container.name",
			"host.name", "cloud.region", "cloud.provider",
		} {
			resourceAttributes = append(resourceAttributes,
				&commonv1.KeyValue{Key: key, Value: stringValue(fmt.Sprintf("%s-%d", key, r))})
		}
		logRecords := make([]*logsv1.LogRecord, records)
		for i := range logRecords {
			logRecords[i] = &logsv1.LogRecord{
				TimeUnixNano:   uint64(1_766_300_000_000_000_000 + i),
				SeverityText:   "INFO",
				SeverityNumber: logsv1.SeverityNumber_SEVERITY_NUMBER_INFO,
				Body:           stringValue(fmt.Sprintf("GET /api/orders/%d took %dms", i, i%300)),
				Attributes: []*commonv1.KeyValue{
					{Key: "http.method", Value: stringValue("GET")},
					{Key: "http.route", Value: stringValue("/api/orders/{id}")},
					{Key: "http.status_code", Value: &commonv1.AnyValue{Value: &commonv1.AnyValue_IntValue{IntValue: 200}}},
					{Key: "user.id", Value: stringValue(fmt.Sprintf("u%06d", i))},
					{Key: "code.function", Value: stringValue("handleOrder")},
				},
			}
		}
		result[r] = &logsv1.ResourceLogs{
			Resource: &resourcev1.Resource{Attributes: resourceAttributes},
			ScopeLogs: []*logsv1.ScopeLogs{{
				Scope:      &commonv1.InstrumentationScope{Name: "app", Version: "1.0.0"},
				LogRecords: logRecords,
			}},
		}
	}
	return result
}
