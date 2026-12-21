package correlation_repository

import (
	"context"
	"errors"
	"fmt"
	"time"

	correlation_core "obzly/internal/features/correlation/core"
	"obzly/internal/storage"

	"github.com/google/uuid"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

const (
	defaultSessionListLimit = 100
	maxSessionListLimit     = 500
)

// IncidentSessionRepository implements correlation_core.IncidentSessionRepository.
type IncidentSessionRepository struct{}

func New() *IncidentSessionRepository {
	return &IncidentSessionRepository{}
}

func (r *IncidentSessionRepository) CreateSession(
	session *correlation_core.IncidentSession,
	signals []*correlation_core.IncidentSessionSignal,
) error {
	if len(signals) == 0 {
		return errors.New("correlation_repository: a session must have at least one signal")
	}

	if session.ID == uuid.Nil {
		session.ID = uuid.New()
	}
	if session.CreatedAt.IsZero() {
		session.CreatedAt = time.Now().UTC()
	}

	return storage.GetDb().Transaction(func(tx *gorm.DB) error {
		row := sessionRowFromModel(session)
		if err := tx.Create(&row).Error; err != nil {
			return fmt.Errorf("failed to create incident session: %w", err)
		}

		signalRows := make([]signalRow, 0, len(signals))
		for _, signal := range signals {
			if signal.ID == uuid.Nil {
				signal.ID = uuid.New()
			}
			signal.SessionID = session.ID
			signalRows = append(signalRows, signalRowFromModel(signal))
		}

		if err := tx.Create(&signalRows).Error; err != nil {
			return fmt.Errorf("failed to create incident session signals: %w", err)
		}

		return nil
	})
}

func (r *IncidentSessionRepository) ListSessions(
	projectID uuid.UUID,
	request *correlation_core.ListSessionsRequestDTO,
) (*correlation_core.ListSessionsResponseDTO, error) {
	limit := defaultSessionListLimit
	if request != nil && request.Limit > 0 {
		limit = request.Limit
	}
	if limit > maxSessionListLimit {
		limit = maxSessionListLimit
	}

	query := storage.GetDb().
		Where("project_id = ?", projectID).
		Order("window_start DESC").
		Limit(limit)

	if request != nil && request.TimeRange != nil {
		if request.TimeRange.From != nil {
			query = query.Where("window_end >= ?", *request.TimeRange.From)
		}
		if request.TimeRange.To != nil {
			query = query.Where("window_start <= ?", *request.TimeRange.To)
		}
	}

	var rows []sessionRow
	if err := query.Find(&rows).Error; err != nil {
		return nil, fmt.Errorf("failed to list incident sessions: %w", err)
	}

	sessions := make([]correlation_core.SessionSummaryDTO, 0, len(rows))
	for _, row := range rows {
		sessions = append(sessions, row.toModel().ToSummaryDTO())
	}

	return &correlation_core.ListSessionsResponseDTO{Sessions: sessions}, nil
}

func (r *IncidentSessionRepository) GetSessionDetail(
	projectID, sessionID uuid.UUID,
) (*correlation_core.SessionDetailDTO, error) {
	var sessionRow_ sessionRow
	err := storage.GetDb().
		Where("id = ? AND project_id = ?", sessionID, projectID).
		First(&sessionRow_).Error
	if err != nil {
		return nil, fmt.Errorf("failed to load incident session: %w", err)
	}

	var signalRows []signalRow
	err = storage.GetDb().
		Where("session_id = ?", sessionID).
		Order("occurred_at ASC").
		Find(&signalRows).Error
	if err != nil {
		return nil, fmt.Errorf("failed to load incident session signals: %w", err)
	}

	return &correlation_core.SessionDetailDTO{
		Session: sessionRow_.toModel().ToSummaryDTO(),
		Signals: rehydrateSignals(context.Background(), projectID, signalRows),
	}, nil
}

func (r *IncidentSessionRepository) GetSessionSignals(
	projectID, sessionID uuid.UUID,
) (*correlation_core.IncidentSession, []*correlation_core.IncidentSessionSignal, error) {
	var session sessionRow
	err := storage.GetDb().
		Where("id = ? AND project_id = ?", sessionID, projectID).
		First(&session).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return nil, nil, correlation_core.ErrSessionNotFound
	}
	if err != nil {
		return nil, nil, fmt.Errorf("failed to load incident session: %w", err)
	}

	var rows []signalRow
	if err := storage.GetDb().Where("session_id = ?", sessionID).Find(&rows).Error; err != nil {
		return nil, nil, fmt.Errorf("failed to load incident session signals: %w", err)
	}

	signals := make([]*correlation_core.IncidentSessionSignal, 0, len(rows))
	for _, row := range rows {
		signals = append(signals, &correlation_core.IncidentSessionSignal{
			ID:         row.ID,
			SessionID:  row.SessionID,
			SignalType: correlation_core.SignalType(row.SignalType),
			SignalRef:  row.SignalRef,
			OccurredAt: row.OccurredAt,
		})
	}
	return session.toModel(), signals, nil
}

// GetWatermark returns (zero time, nil) for a never-scanned project.
func (r *IncidentSessionRepository) GetWatermark(projectID uuid.UUID) (time.Time, error) {
	var row watermarkRow
	err := storage.GetDb().Where("project_id = ?", projectID).First(&row).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return time.Time{}, nil
	}
	if err != nil {
		return time.Time{}, fmt.Errorf("failed to load correlation watermark: %w", err)
	}
	return row.LastScannedAt, nil
}

func (r *IncidentSessionRepository) SetWatermark(projectID uuid.UUID, t time.Time) error {
	row := watermarkRow{ProjectID: projectID, LastScannedAt: t}
	err := storage.GetDb().
		Clauses(clause.OnConflict{
			Columns:   []clause.Column{{Name: "project_id"}},
			DoUpdates: clause.AssignmentColumns([]string{"last_scanned_at"}),
		}).
		Create(&row).Error
	if err != nil {
		return fmt.Errorf("failed to set correlation watermark: %w", err)
	}
	return nil
}

// ProjectsToScan: see correlation_core.IncidentSessionRepository. Reads one
// row per project, with index lookups on ingestion_sources (project_id,
// last_seen) and stream_segments (project_id, stream, ...).
func (r *IncidentSessionRepository) ProjectsToScan(floor time.Time, slack time.Duration) ([]uuid.UUID, error) {
	var ids []uuid.UUID
	err := storage.GetDb().Raw(`
		SELECT p.id FROM projects p
		LEFT JOIN correlation_watermarks w ON w.project_id = p.id
		WHERE w.project_id IS NULL
			OR EXISTS (SELECT 1 FROM ingestion_sources s
				WHERE s.project_id = p.id AND s.signal IN ('logs', 'traces')
					AND s.last_seen >= GREATEST(w.last_scanned_at, ?) - make_interval(secs => ?))
			OR EXISTS (SELECT 1 FROM stream_segments g
				WHERE g.project_id = p.id AND g.stream IN ('logs', 'spans')
					AND g.max_time >= GREATEST(w.last_scanned_at, ?) - make_interval(secs => ?))`,
		floor, slack.Seconds(), floor, slack.Seconds()).Scan(&ids).Error
	if err != nil {
		return nil, fmt.Errorf("failed to list projects to correlate: %w", err)
	}
	return ids, nil
}

func (r *IncidentSessionRepository) TestConnection() error {
	return storage.GetDb().Exec("SELECT 1").Error
}
