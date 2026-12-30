package synthetics

import (
	"slices"
	"time"

	"github.com/google/uuid"
	"gorm.io/gorm"

	"obzly/internal/storage"
	"obzly/internal/synthetics/spec"
)

// postureRetirementsSentFor: how long probes keep telling a Site that a connection stopped reading
// posture, so one that is down or not upgraded yet still learns of it.
const postureRetirementsSentFor = 90 * 24 * time.Hour

// postureRetirement: the connection no longer reads posture into the destination.
type postureRetirement struct {
	ConnectionID   uuid.UUID `gorm:"column:connection_id"`
	DestinationID  uuid.UUID `gorm:"column:destination_id"`
	ConnectionName string    `gorm:"column:connection_name"`
	Provider       string    `gorm:"column:provider"`
	// Own is false when the connection's probe group is gone.
	Own bool `gorm:"column:own"`
}

func (c *CloudConnection) readsPosture() bool {
	return c != nil && slices.Contains(c.ScanTypes, spec.UsePosture)
}

// retirePosture notes what a change from before to after (nil when deleted) means for the findings
// stored at the destinations. A disabled connection keeps them: it may be enabled again.
func (s *Service) retirePosture(tx *gorm.DB, before, after *CloudConnection) error {
	if after.readsPosture() {
		if err := tx.Exec(`DELETE FROM cloud_posture_retirements WHERE connection_id = ? AND destination_id = ?`,
			before.ID, after.DestinationID).Error; err != nil {
			return err
		}
	}
	if !before.readsPosture() || (after.readsPosture() && after.DestinationID == before.DestinationID) {
		return nil
	}
	if err := tx.Exec(`DELETE FROM cloud_posture_retirements WHERE retired_at < ?`,
		s.now().Add(-postureRetirementsSentFor)).Error; err != nil {
		return err
	}
	return tx.Exec(`INSERT INTO cloud_posture_retirements (connection_id, destination_id, probe_id, connection_name,
			provider, retired_at)
		VALUES (?, ?, ?, ?, ?, ?) ON CONFLICT (connection_id, destination_id)
		DO UPDATE SET probe_id = EXCLUDED.probe_id, connection_name = EXCLUDED.connection_name,
			provider = EXCLUDED.provider, retired_at = EXCLUDED.retired_at`,
		before.ID, before.DestinationID, before.ProbeID, before.Name, before.Provider, s.now()).Error
}

// postureRetirementsFor are the ones the probe group tells the Sites: those of its own connections
// and of groups that are gone. A connection that now reads into the same project through another
// destination (a new API key, say) is left out: the Site would close findings that are still read.
// Without the Site or project noted on a destination that can't be told, so it's left out too.
func (s *Service) postureRetirementsFor(probe *Probe) ([]postureRetirement, error) {
	var retirements []postureRetirement
	err := storage.GetDb().Raw(`SELECT connection_id, destination_id, connection_name, provider,
			probe_id = ? AS own
		FROM cloud_posture_retirements r
		WHERE retired_at > ? AND (probe_id = ? OR NOT EXISTS (SELECT 1 FROM synthetic_probes p WHERE p.id = r.probe_id))
			AND NOT EXISTS (SELECT 1 FROM cloud_connections c
				JOIN synthetic_destinations now_at ON now_at.id = c.destination_id
				JOIN synthetic_destinations left_at ON left_at.id = r.destination_id
				WHERE c.id = r.connection_id AND c.scan_types @> '["posture"]'
					AND (now_at.site_id = left_at.site_id OR '' IN (now_at.site_id, left_at.site_id))
					AND (now_at.project_id = left_at.project_id OR '' IN (now_at.project_id, left_at.project_id)))
		ORDER BY connection_id, destination_id`, probe.ID, s.now().Add(-postureRetirementsSentFor), probe.ID).
		Scan(&retirements).Error
	return retirements, err
}
