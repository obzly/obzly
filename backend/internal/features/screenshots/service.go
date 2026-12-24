package screenshots

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"image/jpeg"
	"log/slog"
	"time"

	"github.com/google/uuid"
	"gorm.io/gorm"

	"obzly/internal/cache"
	"obzly/internal/config"
	"obzly/internal/storage"
	"obzly/internal/synthetics/spec"
	"obzly/internal/util/leaderlock"
)

const (
	sweepEvery = time.Hour
	sweepBatch = 500
	// maxPerProject: the sweep keeps each project's newest ones, failed and passed runs' apart (at
	// most about 600 MB each).
	maxPerProject = 2000
	// maxSide bounds a picture's width and height in pixels.
	maxSide = 4096
)

// ErrNotFound: no such screenshot in this project, or it was swept. ErrInvalid: not a small JPEG.
var (
	ErrNotFound = errors.New("screenshot not found")
	ErrInvalid  = fmt.Errorf("the screenshot must be a JPEG of at most %d KB", spec.MaxScreenshotBytes>>10)
)

type Service struct {
	log   *slog.Logger
	store *store
	now   func() time.Time
}

// Save stores one picture for a project and returns its ID; passed is for a run that didn't fail.
func (s *Service) Save(ctx context.Context, projectID uuid.UUID, picture []byte, passed bool) (uuid.UUID, error) {
	if len(picture) == 0 || len(picture) > spec.MaxScreenshotBytes {
		return uuid.Nil, ErrInvalid
	}
	size, err := jpeg.DecodeConfig(bytes.NewReader(picture))
	if err != nil || size.Width > maxSide || size.Height > maxSide {
		return uuid.Nil, ErrInvalid
	}
	now := s.now()
	id := uuid.New()
	folder := projectID.String()
	if passed {
		folder += "/" + passedFolder
	}
	shot := screenshot{
		ID: id, ProjectID: &projectID, InBucket: s.store.inBucket(), SizeBytes: len(picture), CreatedAt: now,
		Path: fmt.Sprintf("%s/%s/%s/%s.jpg", keyPrefix, folder, now.Format("2006-01-02"), id),
	}
	// The row first: a picture without one would never be swept.
	if err := storage.GetDb().WithContext(ctx).Create(&shot).Error; err != nil {
		return uuid.Nil, err
	}
	if err := s.store.put(ctx, shot.Path, picture); err != nil {
		return uuid.Nil, err
	}
	return id, nil
}

// Read is a project's stored picture.
func (s *Service) Read(ctx context.Context, projectID, id uuid.UUID) ([]byte, error) {
	var shot screenshot
	err := storage.GetDb().WithContext(ctx).Where("id = ? AND project_id = ?", id, projectID).Take(&shot).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, err
	}
	return s.store.get(ctx, shot)
}

// StartSweep deletes old, surplus and deleted projects' screenshots once an hour across replicas
// (leader-locked).
func (s *Service) StartSweep(ctx context.Context) {
	go func() {
		ticker := time.NewTicker(sweepEvery)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				_, err := leaderlock.RunAtMostEvery(ctx, cache.GetCache(), "synthetic-screenshots-sweep", sweepEvery,
					2*sweepEvery, s.sweep)
				if err != nil {
					s.log.Warn("Sweeping synthetic screenshots failed", "error", err)
				}
			}
		}
	}()
}

func (s *Service) sweep(ctx context.Context) error {
	cutoff := s.now().AddDate(0, 0, -config.GetEnv().SyntheticsScreenshotRetentionDays)
	for {
		var due []screenshot
		err := storage.GetDb().WithContext(ctx).Raw(`
			SELECT id, project_id, path, in_bucket, size_bytes, created_at
			FROM synthetic_screenshots WHERE project_id IS NULL OR created_at < ?
			UNION
			SELECT id, project_id, path, in_bucket, size_bytes, created_at FROM (
				SELECT *, row_number() OVER (PARTITION BY project_id, path LIKE ? ORDER BY created_at DESC) AS position
				FROM synthetic_screenshots WHERE project_id IS NOT NULL
			) ranked WHERE position > ?
			LIMIT ?`, cutoff, keyPrefix+"/%/"+passedFolder+"/%", maxPerProject, sweepBatch).Scan(&due).Error
		if err != nil || len(due) == 0 {
			return err
		}
		// The picture first: its row is how the next sweep finds it again.
		for _, shot := range due {
			if err := s.store.remove(ctx, shot); err != nil {
				return err
			}
			if err := storage.GetDb().WithContext(ctx).Delete(&screenshot{}, "id = ?", shot.ID).Error; err != nil {
				return err
			}
		}
	}
}
