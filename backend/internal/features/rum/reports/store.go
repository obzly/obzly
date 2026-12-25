package rum_reports

import (
	"bytes"
	"compress/gzip"
	"context"
	"io"
	"time"

	rum_core "obzly/internal/features/rum/core"
	"obzly/internal/storage"

	"github.com/google/uuid"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

const (
	granularityHour = "hour"
	granularityDay  = "day"
	// granularityLost marks hours that lost raw events to a quota (NoteLost):
	// what is read of them raw from then on is incomplete.
	granularityLost = "lost"

	// maxErrorGroups per app: past it the groups seen longest ago are
	// forgotten, and count as new if they come back.
	maxErrorGroups = 5000
)

// summaryBucket marks an hour or day of a project as summarised. Once it is
// there the bucket never changes: its raw events may be gone.
type summaryBucket struct {
	ProjectID   uuid.UUID `gorm:"column:project_id;primaryKey"`
	Granularity string    `gorm:"column:granularity;primaryKey"`
	Bucket      time.Time `gorm:"column:bucket;primaryKey"`
	BuiltAt     time.Time `gorm:"column:built_at"`
	// Complete is false for an hour that lost events to a quota before it was
	// summarised, and for a day with such hours or ones never summarised.
	Complete   bool  `gorm:"column:complete"`
	RowsRead   int64 `gorm:"column:rows_read"`
	Bytes      int64 `gorm:"column:bytes"`
	DurationMs int64 `gorm:"column:duration_ms"`
}

func (summaryBucket) TableName() string { return "rum_summary_buckets" }

// summary is one part of an app's bucket: gzipped JSON (state.encode).
type summary struct {
	AppID       uuid.UUID `gorm:"column:app_id;primaryKey"`
	Granularity string    `gorm:"column:granularity;primaryKey"`
	Part        string    `gorm:"column:part;primaryKey"`
	Bucket      time.Time `gorm:"column:bucket;primaryKey"`
	Data        []byte    `gorm:"column:data"`
}

func (summary) TableName() string { return "rum_summaries" }

type errorSeen struct {
	AppID      uuid.UUID `gorm:"column:app_id;primaryKey"`
	ErrorGroup string    `gorm:"column:error_group;primaryKey"`
	FirstSeen  time.Time `gorm:"column:first_seen"`
	LastSeen   time.Time `gorm:"column:last_seen"`
}

func (errorSeen) TableName() string { return "rum_error_groups" }

type store struct{}

func (store) apps(ctx context.Context, projectID uuid.UUID) ([]rum_core.App, error) {
	var apps []rum_core.App
	err := storage.GetDb().WithContext(ctx).Where("project_id = ?", projectID).Order("created_at, id").
		Find(&apps).Error
	return apps, err
}

// buckets are the summarised buckets in [from, to), and whether each is complete.
func (store) buckets(
	ctx context.Context, projectID uuid.UUID, granularity string, from, to time.Time,
) (map[time.Time]bool, error) {
	var rows []summaryBucket
	if err := storage.GetDb().WithContext(ctx).Select("bucket", "complete").
		Where("project_id = ? AND granularity = ? AND bucket >= ? AND bucket < ?", projectID, granularity, from, to).
		Find(&rows).Error; err != nil {
		return nil, err
	}
	buckets := make(map[time.Time]bool, len(rows))
	for _, row := range rows {
		buckets[row.Bucket.UTC()] = row.Complete
	}
	return buckets, nil
}

// noteLost marks hours of a project that lose events (granularityLost).
func (store) noteLost(ctx context.Context, projectID uuid.UUID, hours []time.Time, now time.Time) error {
	db := storage.GetDb().WithContext(ctx)
	var projects int64
	if err := db.Table("projects").Where("id = ?", projectID).Count(&projects).Error; err != nil {
		return err
	}
	if projects == 0 || len(hours) == 0 {
		return nil
	}
	rows := make([]summaryBucket, len(hours))
	for i, hour := range hours {
		rows[i] = summaryBucket{ProjectID: projectID, Granularity: granularityLost, Bucket: hour, BuiltAt: now}
	}
	return db.Clauses(clause.OnConflict{DoNothing: true}).Create(&rows).Error
}

// read hands each stored bucket of parts in [from, to) to each, oldest first,
// as a state holding those parts.
func (store) read(
	ctx context.Context, appID uuid.UUID, granularity string, parts []string, from, to time.Time,
	each func(bucket time.Time, s *state),
) error {
	rows, err := storage.GetDb().WithContext(ctx).Model(&summary{}).Select("part", "bucket", "data").
		Where("app_id = ? AND granularity = ? AND part IN ? AND bucket >= ? AND bucket < ?",
			appID, granularity, parts, from, to).
		Order("bucket").Rows()
	if err != nil {
		return err
	}
	defer func() { _ = rows.Close() }()
	var current *state
	var at time.Time
	for rows.Next() {
		var part string
		var bucket time.Time
		var data []byte
		if err := rows.Scan(&part, &bucket, &data); err != nil {
			return err
		}
		if current != nil && !bucket.Equal(at) {
			each(at.UTC(), current)
			current = nil
		}
		if current == nil {
			current, at = newState(), bucket
		}
		if data, err = gunzip(data); err != nil {
			return err
		}
		if err := current.decode(part, data); err != nil {
			return err
		}
	}
	if err := rows.Err(); err != nil {
		return err
	}
	if current != nil {
		each(at.UTC(), current)
	}
	return nil
}

// save stores a bucket and its apps' states, unless the bucket is there
// already. An app deleted meanwhile is left out.
func (s store) save(ctx context.Context, bucket *summaryBucket, states map[uuid.UUID]*state) error {
	type encoded struct {
		app  uuid.UUID
		part string
		data []byte
	}
	var parts []encoded
	for app, st := range states {
		encodedParts, err := st.encode()
		if err != nil {
			return err
		}
		for part, data := range encodedParts {
			if data, err = gzipBytes(data); err != nil {
				return err
			}
			parts = append(parts, encoded{app, part, data})
			bucket.Bytes += int64(len(data))
		}
	}
	return storage.GetDb().WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		created := tx.Clauses(clause.OnConflict{DoNothing: true}).Create(bucket)
		if created.Error != nil || created.RowsAffected == 0 {
			return created.Error
		}
		exists, err := existingApps(tx, bucket.ProjectID)
		if err != nil {
			return err
		}
		for _, part := range parts {
			if !exists[part.app] {
				continue
			}
			if err := tx.Create(
				&summary{part.app, bucket.Granularity, part.part, bucket.Bucket, part.data},
			).Error; err != nil {
				return err
			}
		}
		return nil
	})
}

// noteErrors records when groups were seen, and keeps the table small.
func (store) noteErrors(
	ctx context.Context, projectID uuid.UUID, states map[uuid.UUID]*state, expired time.Time,
) error {
	return storage.GetDb().WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		exists, err := existingApps(tx, projectID)
		if err != nil {
			return err
		}
		for app, st := range states {
			if !exists[app] || len(st.errors) == 0 {
				continue
			}
			rows := make([]errorSeen, 0, len(st.errors))
			for id, group := range st.errors {
				rows = append(rows, errorSeen{app, id, timeOf(group.FirstMs), timeOf(group.LastMs)})
			}
			if err := tx.Clauses(clause.OnConflict{
				Columns: []clause.Column{{Name: "app_id"}, {Name: "error_group"}},
				DoUpdates: clause.Assignments(map[string]any{
					"first_seen": gorm.Expr("LEAST(rum_error_groups.first_seen, excluded.first_seen)"),
					"last_seen":  gorm.Expr("GREATEST(rum_error_groups.last_seen, excluded.last_seen)"),
				}),
			}).CreateInBatches(rows, 500).Error; err != nil {
				return err
			}
			if err := tx.Exec(`DELETE FROM rum_error_groups WHERE app_id = ? AND (last_seen < ? OR error_group IN (
				SELECT error_group FROM rum_error_groups WHERE app_id = ? ORDER BY last_seen DESC, error_group OFFSET ?))`,
				app, expired, app, maxErrorGroups).Error; err != nil {
				return err
			}
		}
		return nil
	})
}

// firstSeen are the groups' first times, for those that are known.
func (store) firstSeen(ctx context.Context, appID uuid.UUID, groups []string) (map[string]time.Time, error) {
	seen := make(map[string]time.Time, len(groups))
	if len(groups) == 0 {
		return seen, nil
	}
	var rows []errorSeen
	if err := storage.GetDb().WithContext(ctx).Where("app_id = ? AND error_group IN ?", appID, groups).
		Find(&rows).Error; err != nil {
		return nil, err
	}
	for _, row := range rows {
		seen[row.ErrorGroup] = row.FirstSeen.UTC()
	}
	return seen, nil
}

// lastSeen is when a group was last seen; zero when it isn't known.
func (store) lastSeen(ctx context.Context, appID uuid.UUID, group string) (time.Time, error) {
	var rows []errorSeen
	err := storage.GetDb().WithContext(ctx).Where("app_id = ? AND error_group = ?", appID, group).Find(&rows).Error
	if err != nil || len(rows) == 0 {
		return time.Time{}, err
	}
	return rows[0].LastSeen.UTC(), nil
}

// deleteBefore drops a project's buckets of granularity older than cutoff.
func (store) deleteBefore(ctx context.Context, projectID uuid.UUID, granularity string, cutoff time.Time) error {
	return storage.GetDb().WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		if err := tx.Exec(`DELETE FROM rum_summaries WHERE granularity = ? AND bucket < ? AND app_id IN (
			SELECT id FROM rum_apps WHERE project_id = ?)`, granularity, cutoff, projectID).Error; err != nil {
			return err
		}
		return tx.Where("project_id = ? AND granularity = ? AND bucket < ?", projectID, granularity, cutoff).
			Delete(&summaryBucket{}).Error
	})
}

// existingApps are the project's apps, locked against deletion until tx ends.
func existingApps(tx *gorm.DB, projectID uuid.UUID) (map[uuid.UUID]bool, error) {
	var ids []uuid.UUID
	if err := tx.Raw("SELECT id FROM rum_apps WHERE project_id = ? FOR KEY SHARE", projectID).
		Scan(&ids).
		Error; err != nil {
		return nil, err
	}
	exists := make(map[uuid.UUID]bool, len(ids))
	for _, id := range ids {
		exists[id] = true
	}
	return exists, nil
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
