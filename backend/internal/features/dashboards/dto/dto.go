package dashboards_dto

import (
	"time"

	dashboards_models "obzly/internal/features/dashboards/models"
	logs_core "obzly/internal/features/logs/core"

	"github.com/google/uuid"
)

type CreateDashboardRequestDTO struct {
	Title       string                       `json:"title"       binding:"required,min=1,max=255"`
	Description string                       `json:"description"`
	Tabs        []dashboards_models.Tab      `json:"tabs"`
	Variables   []dashboards_models.Variable `json:"variables"`
}

type UpdateDashboardRequestDTO struct {
	Title       string                       `json:"title"       binding:"required,min=1,max=255"`
	Description string                       `json:"description"`
	Tabs        []dashboards_models.Tab      `json:"tabs"`
	Variables   []dashboards_models.Variable `json:"variables"`
}

// AppendPanelRequestDTO adds one panel to the bottom of a tab. TabID "" means
// the first tab; the panel's ID is always assigned by the server.
type AppendPanelRequestDTO struct {
	TabID string                  `json:"tabId"`
	Panel dashboards_models.Panel `json:"panel"`
}

type AppendPanelResponseDTO struct {
	Dashboard *dashboards_models.Dashboard `json:"dashboard"`
	TabID     string                       `json:"tabId"`
	Panel     dashboards_models.Panel      `json:"panel"`
}

type SetPinnedRequestDTO struct {
	Pinned bool `json:"pinned"`
}

type SetKeepWarmRequestDTO struct {
	KeepWarm bool `json:"keepWarm"`
}

type CreateFolderRequestDTO struct {
	Title string `json:"title" binding:"required,min=1,max=255"`
}

type RenameFolderRequestDTO struct {
	Title string `json:"title" binding:"required,min=1,max=255"`
}

type ListFoldersResponseDTO struct {
	Folders []*dashboards_models.Folder `json:"folders"`
}

// SetDashboardFolderRequestDTO uses a pointer: an explicit null un-files the
// dashboard.
type SetDashboardFolderRequestDTO struct {
	FolderID *uuid.UUID `json:"folderId"`
}

type ListDashboardsResponseDTO struct {
	Dashboards []*dashboards_models.Dashboard `json:"dashboards"`
}

// PanelQueryRequestDTO carries the full panel definition, so unsaved panels
// can be previewed.
type PanelQueryRequestDTO struct {
	Panel     dashboards_models.Panel `json:"panel"`
	TimeRange *logs_core.TimeRangeDTO `json:"timeRange,omitempty"`
}

// PanelBucketDTO is one shape for every signal's panel data (logs count as
// int64, spans and metrics as float64), so the frontend renders them alike.
type PanelBucketDTO struct {
	Timestamp *time.Time `json:"timestamp,omitempty"`
	GroupKey  string     `json:"groupKey,omitempty"`
	Value     float64    `json:"value"`
}

// PanelTableDTO is a logs_sql panel's result: user SQL can project any
// columns, so it is not reduced to buckets.
type PanelTableDTO struct {
	Columns   []string `json:"columns"`
	Rows      [][]any  `json:"rows"`
	Truncated bool     `json:"truncated,omitempty"`
}

// PanelQueryResponseDTO: Table is set (and Buckets empty) for a logs_sql panel.
type PanelQueryResponseDTO struct {
	Buckets []PanelBucketDTO `json:"buckets"`
	Table   *PanelTableDTO   `json:"table,omitempty"`
}

// Streamed panel query frames (/query/stream).
const (
	PanelFrameBuckets   = "buckets"
	PanelFrameHeartbeat = "heartbeat"
	PanelFrameDone      = "done"
	PanelFrameError     = "error"
)

// PanelFrameDTO is one line of a streamed panel query: "buckets" (to add to
// the earlier frames' buckets; a logs_sql panel's one frame carries Table),
// "heartbeat", "done", or "error".
type PanelFrameDTO struct {
	Type    string           `json:"type"`
	Buckets []PanelBucketDTO `json:"buckets,omitempty"`
	Table   *PanelTableDTO   `json:"table,omitempty"`
	Status  int              `json:"status,omitempty"`
	Error   string           `json:"error,omitempty"`
}

// ImportDashboardRequestDTO is a dashboard JSON export; Format picks the parser
// ("obzly" is the UI's Export, which keeps queries).
type ImportDashboardRequestDTO struct {
	Format string `json:"format" binding:"required,oneof=obzly grafana openobserve"`
	JSON   string `json:"json"   binding:"required"`
}

type ImportDashboardResponseDTO struct {
	Dashboard *dashboards_models.Dashboard `json:"dashboard"`
	// Warnings are import caveats for the user, such as panels left without
	// a query.
	Warnings []string `json:"warnings,omitempty"`
}
