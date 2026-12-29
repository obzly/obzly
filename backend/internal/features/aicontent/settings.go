// Package aicontent holds a project's AI observability settings and keeps
// LLM prompts and responses out of spans: dropped unless the project turns
// capture on, and then redacted, sampled and stored apart (StreamAIContent)
// with their own short retention.
package aicontent

import (
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"

	logs_core "obzly/internal/features/logs/core"
	"obzly/internal/storage"
	"obzly/internal/util/attrnames"

	"github.com/google/uuid"
	"gorm.io/gorm"
)

const (
	DefaultContentRetentionDays = 7
	MaxContentRetentionDays     = 30
	// settingsCacheTTL: how long ingest may use a project's settings before
	// reading them again; a change applies within it.
	settingsCacheTTL = 30 * time.Second
	maxAttributeName = 128
)

var ErrInvalidSettings = errors.New("invalid AI settings")

// Settings is a project's AI observability settings (ai_project_settings);
// a project without a row has DefaultSettings.
type Settings struct {
	ProjectID            uuid.UUID  `json:"projectId"            gorm:"column:project_id;primaryKey"`
	CaptureContent       bool       `json:"captureContent"       gorm:"column:capture_content"`
	ContentSamplePercent int        `json:"contentSamplePercent" gorm:"column:content_sample_percent"`
	ContentRetentionDays int        `json:"contentRetentionDays" gorm:"column:content_retention_days"`
	RedactContent        bool       `json:"redactContent"        gorm:"column:redact_content"`
	CustomerAttribute    string     `json:"customerAttribute"    gorm:"column:customer_attribute"`
	FeatureAttribute     string     `json:"featureAttribute"     gorm:"column:feature_attribute"`
	UpdatedBy            *uuid.UUID `json:"updatedBy"            gorm:"column:updated_by"`
	UpdatedAt            time.Time  `json:"updatedAt"            gorm:"column:updated_at"`
}

func (Settings) TableName() string { return "ai_project_settings" }

type SettingsRequest struct {
	CaptureContent       bool   `json:"captureContent"`
	ContentSamplePercent int    `json:"contentSamplePercent"`
	ContentRetentionDays int    `json:"contentRetentionDays"`
	RedactContent        bool   `json:"redactContent"`
	CustomerAttribute    string `json:"customerAttribute"`
	FeatureAttribute     string `json:"featureAttribute"`
}

type cachedSettings struct {
	settings Settings
	read     time.Time
}

var (
	settingsCache   = map[uuid.UUID]cachedSettings{}
	settingsCacheMu sync.Mutex
)

// DefaultSettings: capture off; the other values apply once it is turned on.
func DefaultSettings(projectID uuid.UUID) Settings {
	return Settings{
		ProjectID: projectID, ContentSamplePercent: 100, ContentRetentionDays: DefaultContentRetentionDays,
		RedactContent: true,
	}
}

// Get reads a project's settings from the database.
func Get(projectID uuid.UUID) (Settings, error) {
	settings := Settings{}
	err := storage.GetDb().Where("project_id = ?", projectID).First(&settings).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return DefaultSettings(projectID), nil
	}
	if err != nil {
		return Settings{}, fmt.Errorf("failed to read AI settings: %w", err)
	}
	return settings, nil
}

// Cached is Get for the ingest path: at most settingsCacheTTL old, and the
// defaults (capture off) when the database can't be read.
func Cached(projectID uuid.UUID) Settings {
	now := time.Now().UTC()
	settingsCacheMu.Lock()
	cached, ok := settingsCache[projectID]
	settingsCacheMu.Unlock()
	if ok && now.Sub(cached.read) < settingsCacheTTL {
		return cached.settings
	}
	settings, err := Get(projectID)
	if err != nil {
		if ok {
			return cached.settings
		}
		settings = DefaultSettings(projectID)
	}
	settingsCacheMu.Lock()
	settingsCache[projectID] = cachedSettings{settings: settings, read: now}
	settingsCacheMu.Unlock()
	return settings
}

// RetentionDays is each project's content retention; projects without
// settings keep DefaultContentRetentionDays.
func RetentionDays() (map[uuid.UUID]int, error) {
	var rows []Settings
	if err := storage.GetDb().Select("project_id", "content_retention_days").Find(&rows).Error; err != nil {
		return nil, fmt.Errorf("failed to read AI content retention: %w", err)
	}
	days := make(map[uuid.UUID]int, len(rows))
	for _, row := range rows {
		days[row.ProjectID] = row.ContentRetentionDays
	}
	return days, nil
}

// DeleteContent removes every kept prompt and response of a project.
func DeleteContent(projectID uuid.UUID) error {
	repository, ok := logs_core.LookupAIContentRepository()
	if !ok {
		return nil
	}
	_, err := repository.DeleteOldLogs(projectID, time.Now().UTC().Add(time.Minute))
	return err
}

// Save validates and stores a project's settings.
func Save(projectID uuid.UUID, request SettingsRequest, userID uuid.UUID) (*Settings, error) {
	settings, err := Validate(projectID, request)
	if err != nil {
		return nil, err
	}
	settings.UpdatedBy = &userID
	settings.UpdatedAt = time.Now().UTC()
	if err := storage.GetDb().Save(settings).Error; err != nil {
		return nil, fmt.Errorf("failed to save AI settings: %w", err)
	}
	settingsCacheMu.Lock()
	settingsCache[projectID] = cachedSettings{settings: *settings, read: settings.UpdatedAt}
	settingsCacheMu.Unlock()
	return settings, nil
}

// Validate turns a request into settings: attribute names are stored as
// PromQL-safe names, the form spans keep them in.
func Validate(projectID uuid.UUID, request SettingsRequest) (*Settings, error) {
	if request.ContentSamplePercent < 1 || request.ContentSamplePercent > 100 {
		return nil, fmt.Errorf("%w: the sample is 1 to 100 percent of calls", ErrInvalidSettings)
	}
	if request.ContentRetentionDays < 1 || request.ContentRetentionDays > MaxContentRetentionDays {
		return nil, fmt.Errorf("%w: prompts are kept 1 to %d days", ErrInvalidSettings, MaxContentRetentionDays)
	}
	customer, err := attributeName(request.CustomerAttribute)
	if err != nil {
		return nil, err
	}
	feature, err := attributeName(request.FeatureAttribute)
	if err != nil {
		return nil, err
	}
	return &Settings{
		ProjectID: projectID, CaptureContent: request.CaptureContent,
		ContentSamplePercent: request.ContentSamplePercent, ContentRetentionDays: request.ContentRetentionDays,
		RedactContent: request.RedactContent, CustomerAttribute: customer, FeatureAttribute: feature,
	}, nil
}

// ForgetCached drops a project's cached settings (tests).
func ForgetCached(projectID uuid.UUID) {
	settingsCacheMu.Lock()
	delete(settingsCache, projectID)
	settingsCacheMu.Unlock()
}

func attributeName(raw string) (string, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return "", nil
	}
	if len(raw) > maxAttributeName {
		return "", fmt.Errorf("%w: an attribute name is at most %d characters", ErrInvalidSettings, maxAttributeName)
	}
	name := attrnames.Normalize(raw)
	if !attrnames.IsNormal(name) || strings.Trim(name, "_") == "" {
		return "", fmt.Errorf("%w: %q is not an attribute name", ErrInvalidSettings, raw)
	}
	return name, nil
}
