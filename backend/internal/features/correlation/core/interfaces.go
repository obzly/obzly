package correlation_core

import (
	"context"
	"time"

	"github.com/google/uuid"
)

// IncidentSessionRepository stores incident sessions in Postgres: they are
// low-volume and relational, unlike the Parquet signal streams.
type IncidentSessionRepository interface {
	// CreateSession persists a session and its signals atomically.
	CreateSession(session *IncidentSession, signals []*IncidentSessionSignal) error
	// ExtendSession adds signals to a stored session: its window, counts and
	// summary grow with them, and its quiet period to quiet, atomically.
	// ErrSessionNotFound when the project has no such session (any more).
	ExtendSession(projectID, sessionID uuid.UUID, signals []*IncidentSessionSignal, quiet time.Duration) error
	// OpenSessions is the sessions of the named monitors, and those that have
	// one of the named services, within each filter's range. Rows from before
	// sessions grew name none and are never returned.
	OpenSessions(projectID uuid.UUID, monitors, services SessionFilter) ([]*IncidentSession, error)
	// StoredSignalKeys is the SignalKey of every signal stored for the project
	// that occurred within [from, to].
	StoredSignalKeys(projectID uuid.UUID, from, to time.Time) (map[string]bool, error)
	// ListSessions is the latest active first.
	ListSessions(
		projectID uuid.UUID,
		request *ListSessionsRequestDTO,
	) (*ListSessionsResponseDTO, error)
	// GetSessionDetail re-hydrates the session's first and latest signals from
	// their live streams, within ctx and a time limit; rows that are missing
	// or weren't found in time come back with Available: false.
	GetSessionDetail(ctx context.Context, projectID, sessionID uuid.UUID) (*SessionDetailDTO, error)
	// GetSession is one session; ErrSessionNotFound when the project has none
	// with that id.
	GetSession(projectID, sessionID uuid.UUID) (*IncidentSession, error)
	// NewestSignals is a session's newest raw signal refs (nothing
	// re-hydrated), at most limit.
	NewestSignals(sessionID uuid.UUID, limit int) ([]*IncidentSessionSignal, error)
	// GetWatermark returns zero time for a never-scanned project; the
	// cold-start lookback cap is the worker's policy, not storage's.
	GetWatermark(projectID uuid.UUID) (time.Time, error)
	SetWatermark(projectID uuid.UUID, t time.Time) error
	// ProjectsToScan is every project never scanned, or with logs or spans
	// received (ingestion sources) or stored (segments) since slack before
	// its watermark (or since floor): the rest have nothing new to correlate.
	ProjectsToScan(floor time.Time, slack time.Duration) ([]uuid.UUID, error)
	TestConnection() error
}
