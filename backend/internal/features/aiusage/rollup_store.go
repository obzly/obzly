package aiusage

import (
	"bytes"
	"compress/gzip"
	"context"
	"io"
	"time"

	"obzly/internal/storage"

	"github.com/google/uuid"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

// rollupHour marks one built hour of a project's events or LLM calls.
type rollupHour struct {
	ProjectID uuid.UUID `gorm:"column:project_id;primaryKey"`
	Kind      string    `gorm:"column:kind;primaryKey"`
	Hour      time.Time `gorm:"column:hour;primaryKey"`
	BuiltAt   time.Time `gorm:"column:built_at"`
	// Settings: what else shaped the parts (the LLM customer and feature
	// attributes); a build with other settings isn't used.
	Settings string `gorm:"column:settings"`
	// Segments: the hour's segments when the build started (segmentPrint).
	Segments   []byte `gorm:"column:segments"`
	RowsRead   int64  `gorm:"column:rows_read"`
	Bytes      int64  `gorm:"column:bytes"`
	DurationMs int64  `gorm:"column:duration_ms"`
	// Usable is false for an hour too large to roll up: it is read raw.
	Usable bool `gorm:"column:usable"`
}

func (rollupHour) TableName() string { return "ai_usage_rollup_hours" }

type rollupPart struct {
	ProjectID uuid.UUID `gorm:"column:project_id;primaryKey"`
	Kind      string    `gorm:"column:kind;primaryKey"`
	Hour      time.Time `gorm:"column:hour;primaryKey"`
	Part      string    `gorm:"column:part;primaryKey"`
	Data      []byte    `gorm:"column:data"`
}

func (rollupPart) TableName() string { return "ai_usage_rollup_parts" }

// rollupProject: someone opened the project's AI view of kind lately, so
// the builder keeps its hours.
type rollupProject struct {
	ProjectID   uuid.UUID `gorm:"column:project_id;primaryKey"`
	Kind        string    `gorm:"column:kind;primaryKey"`
	RequestedAt time.Time `gorm:"column:requested_at"`
}

func (rollupProject) TableName() string { return "ai_usage_rollup_projects" }

type rollupStore struct{}

// hours are the built hours in [from, to).
func (r *rollupStore) hours(
	ctx context.Context, projectID uuid.UUID, kind string, from, to time.Time,
) (map[time.Time]*rollupHour, error) {
	var rows []*rollupHour
	if err := storage.GetDb().WithContext(ctx).
		Where("project_id = ? AND kind = ? AND hour >= ? AND hour < ?", projectID, kind, from, to).
		Find(&rows).Error; err != nil {
		return nil, err
	}
	hours := make(map[time.Time]*rollupHour, len(rows))
	for _, row := range rows {
		row.Hour = row.Hour.UTC()
		hours[row.Hour] = row
	}
	return hours, nil
}

// parts are the named part of hours, uncompressed, by hour.
func (r *rollupStore) parts(
	ctx context.Context, projectID uuid.UUID, kind, part string, hours []time.Time,
) (map[time.Time][]byte, error) {
	result := make(map[time.Time][]byte, len(hours))
	for start := 0; start < len(hours); start += 500 {
		batch := hours[start:min(start+500, len(hours))]
		var rows []*rollupPart
		if err := storage.GetDb().WithContext(ctx).
			Where("project_id = ? AND kind = ? AND part = ? AND hour IN ?", projectID, kind, part, batch).
			Find(&rows).Error; err != nil {
			return nil, err
		}
		for _, row := range rows {
			data, err := gunzip(row.Data)
			if err != nil {
				return nil, err
			}
			result[row.Hour.UTC()] = data
		}
	}
	return result, nil
}

// save replaces an hour's parts and marks it built.
func (r *rollupStore) save(ctx context.Context, hour *rollupHour, parts map[string][]byte) error {
	return storage.GetDb().WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		if err := tx.Where("project_id = ? AND kind = ? AND hour = ?", hour.ProjectID, hour.Kind, hour.Hour).
			Delete(&rollupPart{}).Error; err != nil {
			return err
		}
		hour.Bytes = 0
		for name, data := range parts {
			compressed, err := gzipBytes(data)
			if err != nil {
				return err
			}
			hour.Bytes += int64(len(compressed))
			if err := tx.Create(&rollupPart{ProjectID: hour.ProjectID, Kind: hour.Kind, Hour: hour.Hour, Part: name,
				Data: compressed}).Error; err != nil {
				return err
			}
		}
		return tx.Clauses(clause.OnConflict{UpdateAll: true}).Create(hour).Error
	})
}

// deleteBefore drops a project's hours of kind older than cutoff.
func (r *rollupStore) deleteBefore(ctx context.Context, projectID uuid.UUID, kind string, cutoff time.Time) error {
	db := storage.GetDb().WithContext(ctx)
	if err := db.Where("project_id = ? AND kind = ? AND hour < ?", projectID, kind, cutoff).
		Delete(&rollupPart{}).Error; err != nil {
		return err
	}
	return db.Where("project_id = ? AND kind = ? AND hour < ?", projectID, kind, cutoff).
		Delete(&rollupHour{}).Error
}

func (r *rollupStore) noteRequested(ctx context.Context, projectID uuid.UUID, kind string, at time.Time) error {
	return storage.GetDb().WithContext(ctx).Clauses(clause.OnConflict{
		Columns:   []clause.Column{{Name: "project_id"}, {Name: "kind"}},
		DoUpdates: clause.AssignmentColumns([]string{"requested_at"}),
	}).Create(&rollupProject{ProjectID: projectID, Kind: kind, RequestedAt: at}).Error
}

// requested are the projects and kinds asked for since.
func (r *rollupStore) requested(ctx context.Context, since time.Time) ([]rollupProject, error) {
	var rows []rollupProject
	err := storage.GetDb().WithContext(ctx).Where("requested_at >= ?", since).
		Order("requested_at DESC").Find(&rows).Error
	return rows, err
}

// forgetIdle drops the rollups of projects and kinds not asked for since:
// they are rebuilt if someone asks again.
func (r *rollupStore) forgetIdle(ctx context.Context, before time.Time) error {
	var idle []rollupProject
	db := storage.GetDb().WithContext(ctx)
	if err := db.Where("requested_at < ?", before).Find(&idle).Error; err != nil {
		return err
	}
	for _, project := range idle {
		if err := r.deleteBefore(ctx, project.ProjectID, project.Kind, time.Now().UTC().Add(time.Hour)); err != nil {
			return err
		}
		if err := db.Where("project_id = ? AND kind = ? AND requested_at < ?", project.ProjectID, project.Kind,
			before).Delete(&rollupProject{}).Error; err != nil {
			return err
		}
	}
	return nil
}

func gzipBytes(data []byte) ([]byte, error) {
	var buffer bytes.Buffer
	writer := gzip.NewWriter(&buffer)
	if _, err := writer.Write(data); err != nil {
		return nil, err
	}
	if err := writer.Close(); err != nil {
		return nil, err
	}
	return buffer.Bytes(), nil
}

func gunzip(data []byte) ([]byte, error) {
	reader, err := gzip.NewReader(bytes.NewReader(data))
	if err != nil {
		return nil, err
	}
	defer func() { _ = reader.Close() }()
	return io.ReadAll(reader)
}
