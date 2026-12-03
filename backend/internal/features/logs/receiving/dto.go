package logs_receiving

import (
	logs_core "obzly/internal/features/logs/core"
)

type SubmitLogsRequestDTO struct {
	Logs []LogItemRequestDTO `json:"logs" binding:"required,min=1"`
}

// LogItemRequestDTO is one log. Only an item without a message is refused
// (MESSAGE_EMPTY); otherwise LogReceivingService.keepLogItem keeps it, e.g. a
// missing or unknown level is stored as info.
type LogItemRequestDTO struct {
	Level     logs_core.LogLevel `json:"level"`
	Message   string             `json:"message"`
	Timestamp any                `json:"timestamp,omitempty"`
	Fields    map[string]any     `json:"fields,omitempty"`
	// TraceID/SpanID are optional hex W3C IDs that correlate this log with a trace.
	TraceID string `json:"traceId,omitempty" binding:"omitempty,max=32"`
	SpanID  string `json:"spanId,omitempty"  binding:"omitempty,max=16"`
}

// SubmitLogsResponseDTO: Rejected and Errors list the items refused for an
// empty message; every other item of an accepted batch is kept.
type SubmitLogsResponseDTO struct {
	Accepted int                  `json:"accepted"`
	Rejected int                  `json:"rejected"`
	Errors   []LogSubmissionError `json:"errors,omitempty"`
}

type LogSubmissionError struct {
	Index   int    `json:"index"`
	Message string `json:"message"`
}
