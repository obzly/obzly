// Package correlation_repository implements
// correlation_core.IncidentSessionRepository on Postgres. It lives outside
// correlation_core because it imports logs_core/spans_core to re-hydrate
// signals.
package correlation_repository

import (
	"database/sql/driver"
	"encoding/json"
	"fmt"
	"time"

	correlation_core "obzly/internal/features/correlation/core"

	"github.com/google/uuid"
)

// sessionRow and signalRow are the GORM models, so correlation_core's
// domain structs stay free of gorm tags.
type sessionRow struct {
	ID             uuid.UUID  `gorm:"column:id"`
	ProjectID      uuid.UUID  `gorm:"column:project_id"`
	ServiceName    string     `gorm:"column:service_name"`
	WindowStart    time.Time  `gorm:"column:window_start"`
	WindowEnd      time.Time  `gorm:"column:window_end"`
	TriggerType    string     `gorm:"column:trigger_type"`
	TriggerSummary string     `gorm:"column:trigger_summary"`
	CreatedAt      time.Time  `gorm:"column:created_at"`
	Services       stringList `gorm:"column:services;type:jsonb"`
	MonitorID      string     `gorm:"column:monitor_id"`
	ErrorLogs      int64      `gorm:"column:error_logs"`
	ErrorSpans     int64      `gorm:"column:error_spans"`
	// QuietSeconds 0 is stored as the column's default.
	QuietSeconds int `gorm:"column:quiet_seconds;default:900"`
	// Signals the incident notifications haven't counted (see PendingSignals).
	PendingLogs  int64      `gorm:"column:pending_logs"`
	PendingSpans int64      `gorm:"column:pending_spans"`
	PendingFrom  *time.Time `gorm:"column:pending_from"`
	PendingTo    *time.Time `gorm:"column:pending_to"`
}

func (r *sessionRow) addPending(signals []*correlation_core.IncidentSessionSignal) {
	for _, signal := range signals {
		at := signal.OccurredAt
		if r.PendingFrom == nil || at.Before(*r.PendingFrom) {
			r.PendingFrom = &at
		}
		if r.PendingTo == nil || at.After(*r.PendingTo) {
			r.PendingTo = &at
		}
		switch signal.SignalType {
		case correlation_core.SignalTypeLog:
			r.PendingLogs++
		case correlation_core.SignalTypeSpan:
			r.PendingSpans++
		}
	}
}

func (sessionRow) TableName() string {
	return "incident_sessions"
}

func (r sessionRow) toModel() *correlation_core.IncidentSession {
	return &correlation_core.IncidentSession{
		ID:             r.ID,
		ProjectID:      r.ProjectID,
		ServiceName:    r.ServiceName,
		WindowStart:    r.WindowStart,
		WindowEnd:      r.WindowEnd,
		TriggerType:    correlation_core.TriggerType(r.TriggerType),
		TriggerSummary: r.TriggerSummary,
		CreatedAt:      r.CreatedAt,
		Services:       r.Services,
		MonitorID:      r.MonitorID,
		ErrorLogs:      r.ErrorLogs,
		ErrorSpans:     r.ErrorSpans,
		Quiet:          time.Duration(r.QuietSeconds) * time.Second,
	}
}

func sessionRowFromModel(s *correlation_core.IncidentSession) sessionRow {
	return sessionRow{
		ID:             s.ID,
		ProjectID:      s.ProjectID,
		ServiceName:    s.ServiceName,
		WindowStart:    s.WindowStart,
		WindowEnd:      s.WindowEnd,
		TriggerType:    string(s.TriggerType),
		TriggerSummary: s.TriggerSummary,
		CreatedAt:      s.CreatedAt,
		Services:       s.Services,
		MonitorID:      s.MonitorID,
		ErrorLogs:      s.ErrorLogs,
		ErrorSpans:     s.ErrorSpans,
		QuietSeconds:   int(s.Quiet / time.Second),
	}
}

// stringList is a JSON array of strings; nil is stored as [].
type stringList []string

func (l stringList) Value() (driver.Value, error) {
	if l == nil {
		return "[]", nil
	}
	encoded, err := json.Marshal([]string(l))
	if err != nil {
		return nil, fmt.Errorf("failed to marshal string list: %w", err)
	}
	return string(encoded), nil
}

func (l *stringList) Scan(value any) error {
	switch typed := value.(type) {
	case nil:
		*l = nil
		return nil
	case []byte:
		return json.Unmarshal(typed, (*[]string)(l))
	case string:
		return json.Unmarshal([]byte(typed), (*[]string)(l))
	default:
		return fmt.Errorf("unsupported type %T for stringList.Scan", value)
	}
}

type signalRow struct {
	ID         uuid.UUID                `gorm:"column:id"`
	SessionID  uuid.UUID                `gorm:"column:session_id"`
	SignalType string                   `gorm:"column:signal_type"`
	SignalRef  correlation_core.JSONMap `gorm:"column:signal_ref;type:jsonb"`
	OccurredAt time.Time                `gorm:"column:occurred_at"`
}

func (signalRow) TableName() string {
	return "incident_session_signals"
}

func signalRowFromModel(s *correlation_core.IncidentSessionSignal) signalRow {
	return signalRow{
		ID:         s.ID,
		SessionID:  s.SessionID,
		SignalType: string(s.SignalType),
		SignalRef:  s.SignalRef,
		OccurredAt: s.OccurredAt,
	}
}

func (r signalRow) toModel() *correlation_core.IncidentSessionSignal {
	return &correlation_core.IncidentSessionSignal{
		ID:         r.ID,
		SessionID:  r.SessionID,
		SignalType: correlation_core.SignalType(r.SignalType),
		SignalRef:  r.SignalRef,
		OccurredAt: r.OccurredAt,
	}
}

// watermarkRow is the worker's per-project scan position.
type watermarkRow struct {
	ProjectID     uuid.UUID `gorm:"column:project_id"`
	LastScannedAt time.Time `gorm:"column:last_scanned_at"`
}

func (watermarkRow) TableName() string {
	return "correlation_watermarks"
}
