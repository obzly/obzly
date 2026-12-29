// Package correlation_core is the Postgres model for incident sessions:
// co-occurring anomaly signals (ERROR logs, non-OK spans, log/span pairs
// sharing a trace_id) grouped by service and time window. The correlation
// is dimensional and temporal, not semantic/ML; see correlation_worker. A
// session is one incident: it grows while its signals keep coming.
package correlation_core

import (
	"fmt"
	"time"

	"github.com/google/uuid"
)

// TriggerType is why a session was created. MetricThreshold is reserved in
// the schema; the worker does not produce it yet.
type TriggerType string

const (
	TriggerTypeErrorLog        TriggerType = "error_log"
	TriggerTypeSpanErrorStatus TriggerType = "span_error_status"
	TriggerTypeMetricThreshold TriggerType = "metric_threshold"
	TriggerTypeTraceIDLink     TriggerType = "trace_id_link"
	// TriggerTypeMonitorDown: failed runs of one synthetic monitor.
	TriggerTypeMonitorDown TriggerType = "monitor_down"
)

// SignalType is the stream a signal came from (Metric is reserved, unused).
type SignalType string

const (
	SignalTypeLog    SignalType = "log"
	SignalTypeSpan   SignalType = "span"
	SignalTypeMetric SignalType = "metric"
)

// MaxQuietPeriod bounds how long a rarely run monitor's incident stays open
// without a failed run.
const MaxQuietPeriod = 6 * time.Hour

// IncidentSession is a persisted group of co-occurring signals with at least
// one anomaly.
type IncidentSession struct {
	ID        uuid.UUID
	ProjectID uuid.UUID
	// ServiceName is its first service, or the monitor's name.
	ServiceName string
	// Services is every service of the incident, sorted, fixed when it is
	// created. Empty in rows from before v1.3.10, which are never extended.
	Services []string
	// MonitorID is set when the incident is a synthetic monitor's.
	MonitorID string
	// ErrorLogs and ErrorSpans count its signals (a monitor's failed runs are
	// error logs); 0 in rows from before v1.3.10.
	ErrorLogs   int64
	ErrorSpans  int64
	WindowStart time.Time
	WindowEnd   time.Time
	// Quiet: it is still open this long after WindowEnd, longer for a monitor
	// that runs rarely. Stored as 15 minutes when 0.
	Quiet          time.Duration
	TriggerType    TriggerType
	TriggerSummary string
	CreatedAt      time.Time
}

// PendingSignals is what incident notifications don't know of a session yet.
type PendingSignals struct {
	Session    *IncidentSession
	ErrorLogs  int64
	ErrorSpans int64
	From, To   time.Time
}

// IncidentSessionSignal is one signal of a session. SignalRef points at the
// row in its own stream (re-queried on read, never copied).
type IncidentSessionSignal struct {
	ID         uuid.UUID
	SessionID  uuid.UUID
	SignalType SignalType
	SignalRef  JSONMap
	OccurredAt time.Time
}

// SessionFilter is the sessions of any of Names that overlap [From, To].
type SessionFilter struct {
	Names    []string
	From, To time.Time
}

// Cover widens the filter's range to include [from, to].
func (f *SessionFilter) Cover(from, to time.Time) {
	if f.From.IsZero() || from.Before(f.From) {
		f.From = from
	}
	if f.To.IsZero() || to.After(f.To) {
		f.To = to
	}
}

// Summary is the session's trigger summary, from its current counts.
func (s *IncidentSession) Summary() string {
	if s.MonitorID != "" {
		return fmt.Sprintf("%d failed run(s) of monitor %q", s.ErrorLogs, s.ServiceName)
	}
	return fmt.Sprintf(
		"%d error log(s), %d error span(s) across service(s): %v (dimensional+temporal correlation only, not semantic/ML)",
		s.ErrorLogs,
		s.ErrorSpans,
		s.Services,
	)
}

// SignalRefLog builds a log SignalRef; the worker and repository share these
// builders so write and read paths can't drift apart.
func SignalRefLog(logID string) JSONMap {
	return JSONMap{"logId": logID}
}

func SignalRefSpan(traceID, spanID string) JSONMap {
	return JSONMap{"traceId": traceID, "spanId": spanID}
}

// SignalKey identifies the row a signal points at, so a signal read twice is
// stored once. Unknown types have no key ("").
func SignalKey(signalType SignalType, ref JSONMap) string {
	part := func(name string) string {
		value, _ := ref[name].(string)
		return value
	}
	switch signalType {
	case SignalTypeLog:
		return string(signalType) + "\x00" + part("logId")
	case SignalTypeSpan:
		return string(signalType) + "\x00" + part("traceId") + "\x00" + part("spanId")
	default:
		return ""
	}
}
