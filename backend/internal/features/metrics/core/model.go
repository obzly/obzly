package metrics_core

import (
	"math"
	"time"

	time_parser "obzly/internal/util/time"

	"github.com/google/uuid"
	"github.com/prometheus/prometheus/model/value"
)

// LabelIndexKeep is how long metric_label_index keeps a label value after
// it was last seen. Short-lived pods (CronJob runs) add a value per metric
// and pod label every run, which filled a 2M-row cap within days while the
// rows waited for rollup retention; lookups starting earlier read series.
const LabelIndexKeep = 7 * 24 * time.Hour

// LabelIndexLastSeenStep: a flush moves a metric_label_index or
// metric_name_index row's last_seen only once it is this much newer, instead
// of rewriting every active row (and its index entries) on each flush.
// Readers widen their windows by it.
const LabelIndexLastSeenStep = 10 * time.Minute

// MetricSample is one value at one instant for one series. As in
// Prometheus, each distinct MetricName + Labels set is its own series.
type MetricSample struct {
	ID         uuid.UUID         `json:"id"`
	ProjectID  uuid.UUID         `json:"projectId"`
	MetricName string            `json:"metricName"`
	Labels     map[string]string `json:"labels,omitempty"`
	Value      float64           `json:"value"`
	Timestamp  time.Time         `json:"timestamp"`
	Type       MetricType        `json:"type"`
}

// RowID is the row's id (ingest.Identified).
func (r *MetricSample) RowID() uuid.UUID { return r.ID }

// KeepStorable drops samples whose timestamp a segment can't hold (one would
// fail the project's flushes) and returns how many it dropped.
func KeepStorable(samples []*MetricSample) ([]*MetricSample, int) {
	kept := samples[:0]
	for _, sample := range samples {
		if time_parser.IsStorable(sample.Timestamp) {
			kept = append(kept, sample)
		}
	}
	return kept, len(samples) - len(kept)
}

// KeepFinite drops samples that are NaN or infinite, which the ingest buffer's
// JSON can't hold: one failed its whole batch. refused leaves out Prometheus'
// staleness markers, which only say that a series ended.
func KeepFinite(samples []*MetricSample) (kept []*MetricSample, refused int) {
	kept = samples[:0]
	for _, sample := range samples {
		switch {
		case value.IsStaleNaN(sample.Value):
		case math.IsNaN(sample.Value) || math.IsInf(sample.Value, 0):
			refused++
		default:
			kept = append(kept, sample)
		}
	}
	return kept, refused
}
