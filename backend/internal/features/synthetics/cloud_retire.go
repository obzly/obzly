package synthetics

import (
	"slices"
	"time"

	"github.com/google/uuid"
	"gorm.io/gorm"

	"obzly/internal/storage"
	"obzly/internal/synthetics/spec"
)

// retirementsSentFor: how long probes keep telling a Site that a connection stopped reading cost, so
// one that is down or not upgraded yet still learns of it.
const retirementsSentFor = 90 * 24 * time.Hour

// costRetirement: the connection no longer reads cost into the destination.
type costRetirement struct {
	ConnectionID  uuid.UUID `gorm:"column:connection_id"`
	DestinationID uuid.UUID `gorm:"column:destination_id"`
	// Own is false when the connection's probe group is gone.
	Own bool `gorm:"column:own"`
}

// readsOwnCost: the connection reads billing data itself, not through another one.
func (c *CloudConnection) readsOwnCost() bool {
	return c != nil && slices.Contains(c.ScanTypes, spec.UseCost) && c.Cost.Settings != nil &&
		c.Cost.Settings.Scope != spec.CostScopeVia
}

// retireCost notes what a change from before to after (nil when deleted) means for the cost stored
// at the destinations. A disabled connection keeps its cost: it may be enabled again.
func (s *Service) retireCost(tx *gorm.DB, before, after *CloudConnection) error {
	if after.readsOwnCost() {
		if err := tx.Exec(`DELETE FROM cloud_cost_retirements WHERE connection_id = ? AND destination_id = ?`,
			before.ID, after.DestinationID).Error; err != nil {
			return err
		}
	}
	if !before.readsOwnCost() || (after.readsOwnCost() && after.DestinationID == before.DestinationID) {
		return nil
	}
	if err := tx.Exec(`DELETE FROM cloud_cost_retirements WHERE retired_at < ?`, s.now().Add(-retirementsSentFor)).
		Error; err != nil {
		return err
	}
	return tx.Exec(`INSERT INTO cloud_cost_retirements (connection_id, destination_id, probe_id, retired_at)
		VALUES (?, ?, ?, ?) ON CONFLICT (connection_id, destination_id)
		DO UPDATE SET probe_id = EXCLUDED.probe_id, retired_at = EXCLUDED.retired_at`,
		before.ID, before.DestinationID, before.ProbeID, s.now()).Error
}

// costRetirementsFor are the ones the probe group tells the Sites: those of its own connections and
// of groups that are gone. A connection that now reads into the same project through another
// destination (a new API key, say) is left out: told every hour, the Site would drop the connection's
// progress and recommendations each time, and they'd be read and paid for again. Without the Site or
// project noted on a destination that can't be told, so it's left out too.
func (s *Service) costRetirementsFor(probe *Probe) ([]costRetirement, error) {
	var retirements []costRetirement
	err := storage.GetDb().Raw(`SELECT connection_id, destination_id, probe_id = ? AS own
		FROM cloud_cost_retirements r
		WHERE retired_at > ? AND (probe_id = ? OR NOT EXISTS (SELECT 1 FROM synthetic_probes p WHERE p.id = r.probe_id))
			AND NOT EXISTS (SELECT 1 FROM cloud_connections c
				JOIN synthetic_destinations now_at ON now_at.id = c.destination_id
				JOIN synthetic_destinations left_at ON left_at.id = r.destination_id
				WHERE c.id = r.connection_id AND c.scan_types @> '["cost"]'
					AND COALESCE(c.cost_settings->>'scope', '') <> 'via'
					AND (now_at.site_id = left_at.site_id OR '' IN (now_at.site_id, left_at.site_id))
					AND (now_at.project_id = left_at.project_id OR '' IN (now_at.project_id, left_at.project_id)))
		ORDER BY connection_id, destination_id`, probe.ID, s.now().Add(-retirementsSentFor), probe.ID).
		Scan(&retirements).Error
	return retirements, err
}
