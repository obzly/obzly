package ingestion

import "time"

// Health states of a source and of each of its signals.
const (
	HealthSending = "sending"
	HealthQuiet   = "quiet"
	HealthStopped = "stopped"
)

// IngestionStatusDTO is each source sending to a project.
type IngestionStatusDTO struct {
	Sources []SourceStatusDTO `json:"sources"`
	// Truncated: Sources is cut. It holds up to 200 of each health state: the
	// busiest, then the ones seen last.
	Truncated bool `json:"truncated"`
	// Totals: how many sources there are, listed or not.
	Totals      HealthCountsDTO `json:"totals"`
	GeneratedAt time.Time       `json:"generatedAt"`
	// QuietAfterMinutes: a signal with nothing for this long is quiet.
	QuietAfterMinutes int `json:"quietAfterMinutes"`
	// StoppedAfterHours: a signal with nothing for this long is stopped.
	StoppedAfterHours int `json:"stoppedAfterHours"`
	// RateWindowMinutes: PerMinute averages over this window.
	RateWindowMinutes int `json:"rateWindowMinutes"`
	// Refused: records refused in the last RefusedWindowHours, most first.
	Refused            []RefusedDTO `json:"refused"`
	RefusedWindowHours int          `json:"refusedWindowHours"`
}

// HealthCountsDTO is a number of sources per health state.
type HealthCountsDTO struct {
	Sending int64 `json:"sending"`
	Quiet   int64 `json:"quiet"`
	Stopped int64 `json:"stopped"`
}

// RefusedDTO is what receivers refused for one signal and reason. Counts are
// per attempt: a batch refused and retried counts each time.
type RefusedDTO struct {
	Signal string `json:"signal"`
	// Reason: an error code such as RATE_LIMIT_EXCEEDED, LOG_TOO_LARGE or OTHER.
	Reason string    `json:"reason"`
	Count  int64     `json:"count"`
	LastAt time.Time `json:"lastAt"`
	// Retried: the sender was told to retry (429/503), so the data is late
	// rather than lost. Otherwise the sender dropped it.
	Retried bool `json:"retried"`
	// Sources: who sent them, most first (at most 5; only refusals of single
	// records, such as MESSAGE_EMPTY, know their source).
	Sources []RefusedSourceDTO `json:"sources"`
}

// RefusedSourceDTO is one source's share of a refusal; ID and Name match the
// source in IngestionStatusDTO.Sources.
type RefusedSourceDTO struct {
	ID           string            `json:"id"`
	Name         string            `json:"name"`
	IdentifiedBy string            `json:"identifiedBy"`
	Location     SourceLocationDTO `json:"location"`
	Count        int64             `json:"count"`
	LastAt       time.Time         `json:"lastAt"`
}

// RefusalDetailDTO is who sent the records refused for one signal and reason
// in the last WindowHours, with samples of what they looked like.
type RefusalDetailDTO struct {
	Signal      string    `json:"signal"`
	Reason      string    `json:"reason"`
	WindowHours int       `json:"windowHours"`
	Count       int64     `json:"count"`
	LastAt      time.Time `json:"lastAt"`
	Retried     bool      `json:"retried"`
	// Attributed: how many of Count the sources account for (refusals of a
	// whole request don't know their source).
	Attributed int64                    `json:"attributed"`
	Sources    []RefusedSourceDetailDTO `json:"sources"`
}

type RefusedSourceDetailDTO struct {
	RefusedSourceDTO
	// Samples: the newest few refused records, at most 5.
	Samples []RefusedSampleDTO `json:"samples"`
}

// RefusedSampleDTO is enough of a refused record to recognise it.
type RefusedSampleDTO struct {
	ReceivedAt time.Time `json:"receivedAt"`
	// Timestamp and Level as the record had them.
	Timestamp string `json:"timestamp,omitempty"`
	Level     string `json:"level,omitempty"`
	// Message: its first 200 characters; Blank says what a message of only
	// whitespace was made of ("empty", "3 spaces").
	Message      string `json:"message,omitempty"`
	Blank        string `json:"blank,omitempty"`
	MessageBytes int    `json:"messageBytes"`
	// Fields: up to 20 of its fields (normalized names), values cut to 200 characters.
	Fields map[string]string `json:"fields,omitempty"`
}

type SourceStatusDTO struct {
	// ID is stable for the same source.
	ID   string `json:"id"`
	Name string `json:"name"`
	// IdentifiedBy: obzly_source, k8s_workload, service, k8s_cluster, host or unidentified.
	IdentifiedBy string `json:"identifiedBy"`
	// DataSource: the Data Sources catalog id it most likely is, "" when unknown.
	DataSource string            `json:"dataSource,omitempty"`
	Location   SourceLocationDTO `json:"location"`
	Health     string            `json:"health"`
	FirstSeen  time.Time         `json:"firstSeen"`
	LastSeen   time.Time         `json:"lastSeen"`
	Signals    []SignalStatusDTO `json:"signals"`
}

// SourceLocationDTO is where a source runs; empty fields are unknown.
type SourceLocationDTO struct {
	Host             string `json:"host,omitempty"`
	Cluster          string `json:"cluster,omitempty"`
	Namespace        string `json:"namespace,omitempty"`
	WorkloadKind     string `json:"workloadKind,omitempty"`
	Workload         string `json:"workload,omitempty"`
	ServiceName      string `json:"serviceName,omitempty"`
	ServiceNamespace string `json:"serviceNamespace,omitempty"`
	SDKLanguage      string `json:"sdkLanguage,omitempty"`
}

type SignalStatusDTO struct {
	// Signal: logs, traces, metrics or rum.
	Signal    string    `json:"signal"`
	Health    string    `json:"health"`
	FirstSeen time.Time `json:"firstSeen"`
	LastSeen  time.Time `json:"lastSeen"`
	// RecentCount: records (logs, spans, metric data points) accepted in the rate window.
	RecentCount int64 `json:"recentCount"`
	// PerMinute: RecentCount per minute over the window, or since first seen when later.
	PerMinute float64 `json:"perMinute"`
}
