package logs_livetail

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"sync"
	"time"

	"obzly/internal/authz"
	logs_core "obzly/internal/features/logs/core"
	projects_services "obzly/internal/features/projects/services"
	users_models "obzly/internal/features/users/models"
	users_services "obzly/internal/features/users/services"

	"github.com/google/uuid"
	"github.com/valkey-io/valkey-go"
)

type Service struct {
	client         valkey.Client
	projectService *projects_services.ProjectService
	logger         *slog.Logger
	userService    *users_services.UserService
}

func NewService(
	client valkey.Client, projectService *projects_services.ProjectService, logger *slog.Logger,
	userService *users_services.UserService,
) *Service {
	return &Service{client, projectService, logger, userService}
}

// ErrForbidden is a sentinel the controller maps to 403 without matching the
// error string.
var ErrForbidden = errors.New("insufficient permissions to tail project logs")

// ErrAccessUnknown: Recheck couldn't run (storage or Valkey unavailable).
var ErrAccessUnknown = errors.New("live tail access could not be checked")

// CheckAccess runs before any response header is written, so a permission
// failure is a normal 403 rather than a stream that opens and goes silent.
// Tail checks again, and the controller with Recheck on every heartbeat.
func (s *Service) CheckAccess(projectID uuid.UUID, user *users_models.User) error {
	canAccess, _, err := s.projectService.CanUserAccessProject(projectID, user)
	if err != nil {
		return fmt.Errorf("failed to verify project access: %w", err)
	}
	if !canAccess {
		return ErrForbidden
	}
	return nil
}

// Recheck signs the open tail's session token in again (revoked, expired,
// deactivated) and checks the user can still read the project.
func (s *Service) Recheck(projectID uuid.UUID, token string) error {
	user, _, err := s.userService.GetUserAndClaimsFromToken(token)
	if errors.Is(err, users_services.ErrAuthUnavailable) {
		return fmt.Errorf("%w: %w", ErrAccessUnknown, err)
	}
	if err != nil {
		return fmt.Errorf("%w: %w", ErrForbidden, err)
	}
	decision, err := authz.Authorize(context.Background(), user, authz.ProjectRead, authz.Project(projectID))
	if err != nil {
		return fmt.Errorf("%w: %w", ErrAccessUnknown, err)
	}
	if !decision.Allowed {
		return ErrForbidden
	}
	return nil
}

// SetTimingForTest shortens the heartbeat and a tail's life; the returned
// func restores them.
func SetTimingForTest(heartbeat, maxAge time.Duration) func() {
	previousHeartbeat, previousMaxAge := heartbeatInterval, maxTailAge
	heartbeatInterval, maxTailAge = heartbeat, maxAge
	return func() { heartbeatInterval, maxTailAge = previousHeartbeat, previousMaxAge }
}

// Tail calls onLog for every published log matching query (nil matches
// everything) until ctx ends or onLog fails, returning that error or nil.
//
// onReady fires only once the subscription is live: neither transport
// replays, so an earlier "ready" frame could hide a dropped log. Read access
// (authz.ProjectRead) is enough, as for search.
func (s *Service) Tail(
	ctx context.Context,
	projectID uuid.UUID,
	query *logs_core.QueryNode,
	user *users_models.User,
	onReady func(),
	onLog func(logs_core.LogItemDTO) error,
) error {
	if err := s.CheckAccess(projectID, user); err != nil {
		return err
	}

	// A NATS handler may still be running when subscribe returns.
	var mu sync.Mutex
	var callbackErr error
	receiveCtx, stop := context.WithCancel(ctx)
	defer stop()
	receiveErr := currentBus(s.client, s.logger).subscribe(receiveCtx, projectID, onReady,
		func(items []*logs_core.LogItem) {
			mu.Lock()
			defer mu.Unlock()
			if callbackErr != nil {
				return
			}
			for _, item := range items {
				if !logs_core.Matches(query, item) {
					continue
				}
				if err := onLog(item.ToDTO()); err != nil {
					callbackErr = err
					stop()
					return
				}
			}
		})

	mu.Lock()
	defer mu.Unlock()
	if callbackErr != nil {
		return callbackErr
	}
	if receiveErr != nil && !errors.Is(receiveErr, context.Canceled) {
		return receiveErr
	}
	return nil
}
