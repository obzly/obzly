package cloudcost

import (
	"context"
	"encoding/json"
	"fmt"

	"github.com/google/uuid"

	"obzly/internal/storage"
	"obzly/internal/synthetics/spec"
)

const (
	maxProgressBytes = 256 << 10
	// maxProgressRows: connections per project, so a key can't fill the table with made-up ones.
	maxProgressRows = 1000
)

// Progress is how far a connection's cost was read, nil when this Site doesn't know.
func (s *Service) Progress(ctx context.Context, projectID, connectionID uuid.UUID) (json.RawMessage, error) {
	var states []string
	err := storage.GetDb().WithContext(ctx).Raw(`SELECT state FROM cloud_cost_progress
		WHERE project_id = ? AND connection_id = ?`, projectID, connectionID).Scan(&states).Error
	if err != nil || len(states) == 0 {
		return nil, err
	}
	return json.RawMessage(states[0]), nil
}

// SaveProgress keeps a probe's progress for whichever instance reads the connection next, or
// records that the connection stopped reading cost into this project.
func (s *Service) SaveProgress(ctx context.Context, projectID uuid.UUID, progress spec.CostProgress) error {
	connectionID, err := uuid.Parse(progress.ConnectionID)
	if err != nil {
		return fmt.Errorf("%w: the connection ID isn't a UUID", ErrInvalidBatch)
	}
	if progress.Retired {
		return s.retire(ctx, projectID, connectionID)
	}
	var state map[string]any
	if len(progress.State) > maxProgressBytes || json.Unmarshal(progress.State, &state) != nil || state == nil {
		return fmt.Errorf("%w: the state must be a JSON object of up to %d KB", ErrInvalidBatch, maxProgressBytes>>10)
	}
	result := storage.GetDb().WithContext(ctx).Exec(`INSERT INTO cloud_cost_progress (project_id, connection_id, state)
		SELECT ?, ?, ?::jsonb WHERE (SELECT count(*) FROM cloud_cost_progress
			WHERE project_id = ? AND connection_id <> ?) < ?
		ON CONFLICT (project_id, connection_id) DO UPDATE SET state = EXCLUDED.state, updated_at = NOW()`,
		projectID, connectionID, string(progress.State), projectID, connectionID, maxProgressRows)
	if result.Error == nil && result.RowsAffected == 0 {
		return fmt.Errorf("%w: too many connections for one project", ErrInvalidBatch)
	}
	return result.Error
}
