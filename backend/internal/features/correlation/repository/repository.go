package correlation_repository

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strconv"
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

	// signalInsertBatch: rows per INSERT; Postgres takes at most 65,535
	// parameters per statement and a signal has five.
	signalInsertBatch = 1000

	// A session's detail holds its first and its latest signals: an incident
	// can last days, and those tell how it began and how it is now.
	detailFirstSignals  = 100
	detailLatestSignals = 200
)

// detailLookupLimit bounds the searches for one session's signals: those of an
// incident of many days are spread over dozens of them.
var detailLookupLimit = 30 * time.Second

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
		row.addPending(signals)
		if err := tx.Create(&row).Error; err != nil {
			return fmt.Errorf("failed to create incident session: %w", err)
		}

		return insertSignals(tx, session.ID, signals)
	})
}

func (r *IncidentSessionRepository) ExtendSession(
	projectID, sessionID uuid.UUID,
	signals []*correlation_core.IncidentSessionSignal,
	quiet time.Duration,
) error {
	if len(signals) == 0 {
		return nil
	}
	return storage.GetDb().Transaction(func(tx *gorm.DB) error {
		// Locked, so the summary matches the counts it is written with and
		// retention can't remove the session in between.
		var row sessionRow
		err := tx.Clauses(clause.Locking{Strength: "UPDATE"}).
			Where("id = ? AND project_id = ?", sessionID, projectID).First(&row).Error
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return correlation_core.ErrSessionNotFound
		}
		if err != nil {
			return fmt.Errorf("failed to load incident session to extend: %w", err)
		}

		session := row.toModel()
		for _, signal := range signals {
			if signal.OccurredAt.Before(session.WindowStart) {
				session.WindowStart = signal.OccurredAt
			}
			if signal.OccurredAt.After(session.WindowEnd) {
				session.WindowEnd = signal.OccurredAt
			}
			switch signal.SignalType {
			case correlation_core.SignalTypeLog:
				session.ErrorLogs++
			case correlation_core.SignalTypeSpan:
				session.ErrorSpans++
			}
		}
		row.addPending(signals)
		err = tx.Model(&sessionRow{}).Where("id = ?", sessionID).Updates(map[string]any{
			"window_start":    session.WindowStart,
			"window_end":      session.WindowEnd,
			"error_logs":      session.ErrorLogs,
			"error_spans":     session.ErrorSpans,
			"quiet_seconds":   max(row.QuietSeconds, int(quiet/time.Second)),
			"trigger_summary": session.Summary(),
			"pending_logs":    row.PendingLogs,
			"pending_spans":   row.PendingSpans,
			"pending_from":    row.PendingFrom,
			"pending_to":      row.PendingTo,
		}).Error
		if err != nil {
			return fmt.Errorf("failed to extend incident session: %w", err)
		}
		return insertSignals(tx, sessionID, signals)
	})
}

// OpenSessions: see correlation_core.IncidentSessionRepository. The names are
// joined as a set: `= ANY` and jsonb_exists_any compare every session with
// every name, seconds for a few thousand of each.
func (r *IncidentSessionRepository) OpenSessions(
	projectID uuid.UUID, monitors, services correlation_core.SessionFilter,
) ([]*correlation_core.IncidentSession, error) {
	var rows []sessionRow
	if len(monitors.Names) > 0 {
		err := storage.GetDb().
			Where("project_id = ? AND window_end >= ? AND window_start <= ?", projectID, monitors.From, monitors.To).
			Where("monitor_id IN (SELECT unnest(?::text[]))", storage.TextArray(monitors.Names)).
			Find(&rows).Error
		if err != nil {
			return nil, fmt.Errorf("failed to list open incident sessions of monitors: %w", err)
		}
	}
	if len(services.Names) > 0 {
		var ofServices []sessionRow
		err := storage.GetDb().
			Where(`id IN (
				SELECT i.id FROM incident_sessions i
				CROSS JOIN LATERAL jsonb_array_elements_text(i.services) AS s(name)
				JOIN unnest(?::text[]) AS wanted(name) ON wanted.name = s.name
				WHERE i.project_id = ? AND i.window_end >= ? AND i.window_start <= ? AND i.monitor_id = '')`,
				storage.TextArray(services.Names), projectID, services.From, services.To).
			Find(&ofServices).Error
		if err != nil {
			return nil, fmt.Errorf("failed to list open incident sessions of services: %w", err)
		}
		rows = append(rows, ofServices...)
	}
	sessions := make([]*correlation_core.IncidentSession, 0, len(rows))
	for _, row := range rows {
		sessions = append(sessions, row.toModel())
	}
	return sessions, nil
}

// StoredSignalKeys: see correlation_core.IncidentSessionRepository. The
// sessions are read one by one (OFFSET 0) and the refs' IN is within IS TRUE
// so that Postgres joins neither: taking a busy project's signals for a few,
// it compared each with every session, or (up to version 17) with every ref,
// for minutes.
func (r *IncidentSessionRepository) StoredSignalKeys(
	projectID uuid.UUID, refs []correlation_core.JSONMap, from, to time.Time,
) (map[string]bool, error) {
	wanted, err := json.Marshal(refs)
	if err != nil {
		return nil, fmt.Errorf("failed to marshal signal refs: %w", err)
	}
	var rows []signalRow
	err = storage.GetDb().Raw(`
		SELECT s.signal_type, s.signal_ref
		FROM unnest(ARRAY(
			SELECT i.id FROM incident_sessions i
			WHERE i.project_id = ? AND i.window_end >= ? AND i.window_start <= ?)) AS near(id)
		CROSS JOIN LATERAL (
			SELECT signal_type, signal_ref FROM incident_session_signals
			WHERE session_id = near.id AND occurred_at >= ? AND occurred_at <= ?
				AND (signal_ref IN (SELECT jsonb_array_elements(?::jsonb))) IS TRUE
			OFFSET 0) s`,
		projectID, from, to, from, to, string(wanted)).Scan(&rows).Error
	if err != nil {
		return nil, fmt.Errorf("failed to list stored incident signals: %w", err)
	}
	keys := make(map[string]bool, len(rows))
	for _, row := range rows {
		keys[correlation_core.SignalKey(correlation_core.SignalType(row.SignalType), row.SignalRef)] = true
	}
	return keys, nil
}

func (r *IncidentSessionRepository) PendingSignals(
	projectID uuid.UUID, since time.Time, limit int,
) ([]*correlation_core.PendingSignals, error) {
	var rows []sessionRow
	err := storage.GetDb().Where("project_id = ? AND pending_to >= ?", projectID, since).
		Order("pending_from, id").Limit(limit).Find(&rows).Error
	if err != nil {
		return nil, fmt.Errorf("failed to list incident sessions with pending signals: %w", err)
	}
	pending := make([]*correlation_core.PendingSignals, 0, len(rows))
	for _, row := range rows {
		pending = append(pending, &correlation_core.PendingSignals{
			Session: row.toModel(), ErrorLogs: row.PendingLogs, ErrorSpans: row.PendingSpans,
			From: row.PendingFrom.UTC(), To: row.PendingTo.UTC(),
		})
	}
	return pending, nil
}

func (r *IncidentSessionRepository) ClearPending(tx *gorm.DB, counted []*correlation_core.PendingSignals) error {
	var ids, logs, spans []string
	var ends []time.Time
	for _, pending := range counted {
		ids = append(ids, pending.Session.ID.String())
		logs = append(logs, strconv.FormatInt(pending.ErrorLogs, 10))
		spans = append(spans, strconv.FormatInt(pending.ErrorSpans, 10))
		ends = append(ends, pending.To)
	}
	cleared := tx.Exec(`
		UPDATE incident_sessions s
		SET pending_logs = 0, pending_spans = 0, pending_from = NULL, pending_to = NULL
		FROM unnest(?::uuid[], ?::bigint[], ?::bigint[], ?::timestamptz[]) AS counted(id, logs, spans, ends)
		WHERE s.id = counted.id AND s.pending_logs = counted.logs AND s.pending_spans = counted.spans
			AND s.pending_to = counted.ends`,
		storage.TextArray(ids), storage.TextArray(logs), storage.TextArray(spans), storage.TimeArray(ends))
	if cleared.Error != nil {
		return fmt.Errorf("failed to clear pending incident signals: %w", cleared.Error)
	}
	if cleared.RowsAffected != int64(len(counted)) {
		return correlation_core.ErrPendingChanged
	}
	return nil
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
		// Latest activity first: an incident that began long ago and goes on
		// must not be what the limit cuts.
		Order("window_end DESC, window_start DESC, id").
		Limit(limit)

	if request != nil && request.TimeRange != nil {
		if from := request.TimeRange.From; from != nil {
			until := time.Now().UTC()
			if to := request.TimeRange.To; to != nil && to.Before(until) {
				until = *to
			}
			// One still open at the range's end belongs even when its last signal is
			// older than a short range, as an hourly monitor's can be. The first
			// condition is for the index.
			earliest := until.Add(-correlation_core.MaxQuietPeriod)
			if from.Before(earliest) {
				earliest = *from
			}
			query = query.Where("window_end >= ?", earliest).
				Where("(window_end >= ? OR window_end + make_interval(secs => quiet_seconds) >= ?)", *from, until)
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
	ctx context.Context, projectID, sessionID uuid.UUID,
) (*correlation_core.SessionDetailDTO, error) {
	var sessionRow_ sessionRow
	err := storage.GetDb().WithContext(ctx).
		Where("id = ? AND project_id = ?", sessionID, projectID).
		First(&sessionRow_).Error
	if err != nil {
		return nil, fmt.Errorf("failed to load incident session: %w", err)
	}

	signalRows, signalCount, err := detailSignals(ctx, sessionID)
	if err != nil {
		return nil, err
	}
	lookupCtx, cancel := context.WithTimeout(ctx, detailLookupLimit)
	defer cancel()

	return &correlation_core.SessionDetailDTO{
		Session:     sessionRow_.toModel().ToSummaryDTO(),
		Signals:     rehydrateSignals(lookupCtx, projectID, signalRows),
		SignalCount: signalCount,
	}, nil
}

func (r *IncidentSessionRepository) GetSession(
	projectID, sessionID uuid.UUID,
) (*correlation_core.IncidentSession, error) {
	var session sessionRow
	err := storage.GetDb().
		Where("id = ? AND project_id = ?", sessionID, projectID).
		First(&session).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return nil, correlation_core.ErrSessionNotFound
	}
	if err != nil {
		return nil, fmt.Errorf("failed to load incident session: %w", err)
	}
	return session.toModel(), nil
}

func (r *IncidentSessionRepository) NewestSignals(
	sessionID uuid.UUID, limit int,
) ([]*correlation_core.IncidentSessionSignal, error) {
	rows, err := sessionSignals(context.Background(), sessionID, "occurred_at DESC, id DESC", limit)
	if err != nil {
		return nil, err
	}
	signals := make([]*correlation_core.IncidentSessionSignal, 0, len(rows))
	for _, row := range rows {
		signals = append(signals, row.toModel())
	}
	return signals, nil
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

func insertSignals(tx *gorm.DB, sessionID uuid.UUID, signals []*correlation_core.IncidentSessionSignal) error {
	rows := make([]signalRow, 0, len(signals))
	for _, signal := range signals {
		if signal.ID == uuid.Nil {
			signal.ID = uuid.New()
		}
		signal.SessionID = sessionID
		rows = append(rows, signalRowFromModel(signal))
	}
	if err := tx.CreateInBatches(&rows, signalInsertBatch).Error; err != nil {
		return fmt.Errorf("failed to create incident session signals: %w", err)
	}
	return nil
}

// detailSignals is the session's first and latest signals, oldest first, and
// how many it has.
func detailSignals(ctx context.Context, sessionID uuid.UUID) ([]signalRow, int64, error) {
	var count int64
	err := storage.GetDb().WithContext(ctx).Model(&signalRow{}).Where("session_id = ?", sessionID).Count(&count).Error
	if err != nil {
		return nil, 0, fmt.Errorf("failed to count incident session signals: %w", err)
	}
	const most = detailFirstSignals + detailLatestSignals
	if count <= most {
		rows, err := sessionSignals(ctx, sessionID, "occurred_at, id", most)
		return rows, count, err
	}
	rows, err := sessionSignals(ctx, sessionID, "occurred_at, id", detailFirstSignals)
	if err != nil {
		return nil, 0, err
	}
	latest, err := sessionSignals(ctx, sessionID, "occurred_at DESC, id DESC", detailLatestSignals)
	if err != nil {
		return nil, 0, err
	}
	slices.Reverse(latest)
	return append(rows, latest...), count, nil
}

func sessionSignals(ctx context.Context, sessionID uuid.UUID, order string, limit int) ([]signalRow, error) {
	var rows []signalRow
	err := storage.GetDb().WithContext(ctx).Where("session_id = ?", sessionID).
		Order(order).Limit(limit).Find(&rows).Error
	if err != nil {
		return nil, fmt.Errorf("failed to load incident session signals: %w", err)
	}
	return rows, nil
}
