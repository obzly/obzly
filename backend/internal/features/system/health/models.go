// Package system_health is Obzly watching itself: every replica reports what it sees, a
// set of checks turns that and the database's state into Site health, and one managed
// alert rule notifies when a check fails.
package system_health

import (
	"database/sql/driver"
	"encoding/json"
	"fmt"
	"time"

	"obzly/internal/features/alerting"

	"github.com/google/uuid"
)

// Check statuses, best first.
const (
	StatusOK       = "ok"
	StatusWarning  = "warning"
	StatusCritical = "critical"
)

// Alert modes: which channels the Site health alert goes to.
const (
	// AlertModeAll: every channel available to all projects, ones added later included.
	AlertModeAll    = "all"
	AlertModeCustom = "custom"
	AlertModeNone   = "none"
)

// Check is one health check's result.
type Check struct {
	ID     string `json:"id"`
	Title  string `json:"title"`
	Status string `json:"status"`
	// Detail says what was found, with the numbers.
	Detail string `json:"detail"`
	// Hint is what to do about it; empty when ok.
	Hint string `json:"hint,omitempty"`
	// Quiet: a problem that went away by itself, such as a replaced replica or a short
	// blip. It shows here but doesn't alert.
	Quiet bool `json:"quiet,omitempty"`

	loud bool
}

// Response is a deployment's health.
type Response struct {
	Status      string    `json:"status"`
	ServiceMode string    `json:"serviceMode"`
	Version     string    `json:"version"`
	CheckedAt   time.Time `json:"checkedAt"`
	Checks      []Check   `json:"checks"`
	Replicas    []Replica `json:"replicas"`
	// Alerts is absent on a control plane, which evaluates no alert rules.
	Alerts *AlertSettings `json:"alerts,omitempty"`
}

// AlertSettings is where the Site health alert goes.
type AlertSettings struct {
	Mode       string      `json:"mode"`
	ChannelIDs []uuid.UUID `json:"channelIds"`
	// Channels are those the alert can use.
	Channels []alerting.ChannelChoice `json:"channels"`
}

// AlertSettingsRequest replaces the alert settings.
type AlertSettingsRequest struct {
	Mode       string      `json:"mode"`
	ChannelIDs []uuid.UUID `json:"channelIds"`
}

// Replica is one running process's last report.
type Replica struct {
	Instance    string       `json:"instance"    gorm:"column:instance;primaryKey"`
	ServiceMode string       `json:"serviceMode" gorm:"column:service_mode;primaryKey"`
	Version     string       `json:"version"     gorm:"column:version"`
	StartedAt   time.Time    `json:"startedAt"   gorm:"column:started_at"`
	ReportedAt  time.Time    `json:"reportedAt"  gorm:"column:reported_at"`
	Crashes     Times        `json:"crashes"     gorm:"column:crashes"`
	Stats       ReplicaStats `json:"stats"       gorm:"column:stats"`
}

func (Replica) TableName() string { return "system_replicas" }

// ReplicaStats is what a replica measures about itself.
type ReplicaStats struct {
	// The volume holding LOGS_DATA_DIR.
	DiskUsedBytes  uint64 `json:"diskUsedBytes"`
	DiskTotalBytes uint64 `json:"diskTotalBytes"`
	// Resident memory against what the container may use (0: no limit).
	MemoryUsedBytes  uint64 `json:"memoryUsedBytes"`
	MemoryLimitBytes uint64 `json:"memoryLimitBytes"`
	// The container's limit and the machine's memory, only when the limit is the larger:
	// MemoryLimitBytes then follows the machine.
	ContainerLimitBytes uint64 `json:"containerLimitBytes,omitempty"`
	MachineMemoryBytes  uint64 `json:"machineMemoryBytes,omitempty"`
	// Postgres connections in use, of at most DBConnectionsMax.
	DBConnections    int `json:"dbConnections"`
	DBConnectionsMax int `json:"dbConnectionsMax"`
	// Recent counts events over the last counterWindow.
	Recent Counters `json:"recent"`
	// FailedMinutes are the Unix minutes of the last counterWindow in which each failure*
	// happened: a blip fills one or two, a lasting problem most of them.
	FailedMinutes map[string][]int64 `json:"failedMinutes,omitempty"`
	// Buffer is the ingest buffer by stream, from the replica that samples the broker.
	Buffer map[string]BufferStats `json:"buffer,omitempty"`
	// Compaction is when this process last finished each compaction pass; zero when it ran
	// one and none finished.
	Compaction map[string]time.Time `json:"compaction,omitempty"`
	// CompactionSharded: this worker compacts only the projects whose ingest shard it
	// owns, so no other worker's pass stands in for its own.
	CompactionSharded bool `json:"compactionSharded,omitempty"`
	// ReadsCompressed: it reads compressed ingest batches (v1.3.9).
	ReadsCompressed bool `json:"readsCompressed,omitempty"`
}

// BufferStats is one ingest stream on the brokers.
type BufferStats struct {
	Bytes           float64 `json:"bytes"`
	MaxBytes        float64 `json:"maxBytes"`
	Messages        float64 `json:"messages"`
	LaggingReplicas float64 `json:"laggingReplicas"`
	// OldestSeconds: how long the oldest batch has waited.
	OldestSeconds float64 `json:"oldestSeconds"`
}

// What FailedMinutes tells apart.
const (
	failureValkey        = "valkey"
	failureIngest        = "ingest"
	failureQueries       = "queries"
	failureObjectStorage = "object-storage"
)

// Counters are event counts, cumulative in a reading and a difference in a report.
type Counters struct {
	Queries             float64 `json:"queries"`
	QueryErrors         float64 `json:"queryErrors"`
	IngestRequests      float64 `json:"ingestRequests"`
	IngestErrors        float64 `json:"ingestErrors"`
	RowsLost            float64 `json:"rowsLost"`
	ObjectStoreRequests float64 `json:"objectStoreRequests"`
	ObjectStoreErrors   float64 `json:"objectStoreErrors"`
	ValkeyUnreachable   float64 `json:"valkeyUnreachable"`
	// UntrustedForwarded: requests with X-Forwarded-For from a peer not in TRUSTED_PROXIES.
	UntrustedForwarded float64 `json:"untrustedForwarded,omitempty"`
}

func (s ReplicaStats) Value() (driver.Value, error) { return jsonValue(s) }
func (s *ReplicaStats) Scan(value any) error        { return scanJSON(value, s) }

// Times is a JSON array of times.
type Times []time.Time

func (t Times) Value() (driver.Value, error) {
	if t == nil {
		t = Times{}
	}
	return jsonValue(t)
}
func (t *Times) Scan(value any) error { return scanJSON(value, t) }

type settings struct {
	ID         int        `gorm:"column:id;primaryKey"`
	AlertMode  string     `gorm:"column:alert_mode"`
	ChannelIDs ids        `gorm:"column:channel_ids"`
	UpdatedBy  *uuid.UUID `gorm:"column:updated_by"`
	UpdatedAt  time.Time  `gorm:"column:updated_at"`
}

func (settings) TableName() string { return "site_health_settings" }

type ids []uuid.UUID

func (i ids) Value() (driver.Value, error) {
	if i == nil {
		i = ids{}
	}
	return jsonValue(i)
}
func (i *ids) Scan(value any) error { return scanJSON(value, i) }

func jsonValue(v any) (driver.Value, error) {
	encoded, err := json.Marshal(v)
	return string(encoded), err
}

func scanJSON(value any, target any) error {
	switch v := value.(type) {
	case nil:
		return nil
	case []byte:
		return json.Unmarshal(v, target)
	case string:
		return json.Unmarshal([]byte(v), target)
	}
	return fmt.Errorf("unexpected JSON column type %T", value)
}
