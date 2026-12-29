package correlation_core

import (
	"context"
	"errors"
	"time"

	"github.com/google/uuid"
	"gorm.io/gorm"
)

// activeRepository is set at startup; read it lazily, never during
// package-level var init (it is still nil then).
var activeRepository IncidentSessionRepository

func SetRepository(repo IncidentSessionRepository) {
	activeRepository = repo
}

func GetIncidentSessionRepository() IncidentSessionRepository {
	if activeRepository == nil {
		panic(
			"correlation_core: IncidentSessionRepository accessed before SetRepository was called",
		)
	}
	return activeRepository
}

func GetUnavailableIncidentSessionRepository() IncidentSessionRepository {
	return unavailableRepository{}
}

var errRepositoryUnavailable = errors.New("correlation storage is unavailable")

// ErrSessionNotFound: the project has no session with that id.
var ErrSessionNotFound = errors.New("incident session not found")

// ErrPendingChanged: see IncidentSessionRepository.ClearPending.
var ErrPendingChanged = errors.New("another worker changed the pending incident signals")

type unavailableRepository struct{}

func (unavailableRepository) CreateSession(*IncidentSession, []*IncidentSessionSignal) error {
	return errRepositoryUnavailable
}

func (unavailableRepository) ExtendSession(uuid.UUID, uuid.UUID, []*IncidentSessionSignal, time.Duration) error {
	return errRepositoryUnavailable
}

func (unavailableRepository) OpenSessions(uuid.UUID, SessionFilter, SessionFilter) ([]*IncidentSession, error) {
	return nil, errRepositoryUnavailable
}

func (unavailableRepository) StoredSignalKeys(uuid.UUID, []JSONMap, time.Time, time.Time) (map[string]bool, error) {
	return nil, errRepositoryUnavailable
}

func (unavailableRepository) PendingSignals(uuid.UUID, time.Time, int) ([]*PendingSignals, error) {
	return nil, errRepositoryUnavailable
}

func (unavailableRepository) ClearPending(*gorm.DB, []*PendingSignals) error {
	return errRepositoryUnavailable
}

func (unavailableRepository) ListSessions(
	uuid.UUID,
	*ListSessionsRequestDTO,
) (*ListSessionsResponseDTO, error) {
	return nil, errRepositoryUnavailable
}

func (unavailableRepository) GetSessionDetail(context.Context, uuid.UUID, uuid.UUID) (*SessionDetailDTO, error) {
	return nil, errRepositoryUnavailable
}

func (unavailableRepository) GetSession(uuid.UUID, uuid.UUID) (*IncidentSession, error) {
	return nil, errRepositoryUnavailable
}

func (unavailableRepository) NewestSignals(uuid.UUID, int) ([]*IncidentSessionSignal, error) {
	return nil, errRepositoryUnavailable
}

func (unavailableRepository) GetWatermark(uuid.UUID) (time.Time, error) {
	return time.Time{}, errRepositoryUnavailable
}

func (unavailableRepository) ProjectsToScan(time.Time, time.Duration) ([]uuid.UUID, error) {
	return nil, errRepositoryUnavailable
}

func (unavailableRepository) SetWatermark(uuid.UUID, time.Time) error {
	return errRepositoryUnavailable
}

func (unavailableRepository) TestConnection() error {
	return errRepositoryUnavailable
}
