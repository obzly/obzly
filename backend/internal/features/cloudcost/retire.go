package cloudcost

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"time"

	"github.com/google/uuid"
	"gorm.io/gorm"

	"obzly/internal/features/audit_logs"
	users_models "obzly/internal/features/users/models"
	"obzly/internal/storage"
	"obzly/internal/util/retention"
)

// Cost of a connection that was deleted, or whose account another connection reads now
// (docs/CLOUD_COST_POSTURE.md "Connections that go away"). The control plane says which ones, a
// probe passes it on. A day of an account is removed only where another connection has it too;
// what nobody else has stays.

// currentTables hold what is only true of a connection that still reads cost.
var currentTables = []string{
	"cloud_cost_forecasts", "cloud_cost_progress", "cost_recommendations", "cost_commitments",
	"cost_commitment_coverage", "cost_purchase_options", "cost_advice_sections",
}

type retiredConnection struct {
	ProjectID    uuid.UUID `gorm:"column:project_id"`
	ConnectionID uuid.UUID `gorm:"column:connection_id"`
	RetiredAt    time.Time `gorm:"column:retired_at"`
	RemoveAll    bool      `gorm:"column:remove_all"`
	Asked        int       `gorm:"column:asked"`
}

// retire notes that a connection stopped reading cost into the project. Saying it again changes
// nothing, so a probe repeats it until the control plane forgets about it.
func (s *Service) retire(ctx context.Context, projectID, connectionID uuid.UUID) error {
	return storage.GetDb().WithContext(ctx).Exec(`INSERT INTO cloud_cost_retired (project_id, connection_id)
		SELECT ?, ? WHERE EXISTS (SELECT 1 FROM cloud_cost_sources WHERE project_id = ? AND connection_id = ?)
		ON CONFLICT DO NOTHING`, projectID, connectionID, projectID, connectionID).Error
}

// RemoveConnection has all of a connection's cost data removed, within minutes: it can be millions
// of rows. A connection that delivers again before that keeps its data.
func (s *Service) RemoveConnection(
	ctx context.Context, user *users_models.User, projectID, connectionID uuid.UUID,
) error {
	names, err := s.connectionNames(ctx, []uuid.UUID{projectID})
	if err != nil {
		return err
	}
	name, ok := names[connectionID]
	if !ok {
		return ErrNotFound
	}
	if err := storage.GetDb().WithContext(ctx).Exec(`INSERT INTO cloud_cost_retired
			(project_id, connection_id, remove_all) VALUES (?, ?, TRUE)
		ON CONFLICT (project_id, connection_id) DO UPDATE SET remove_all = TRUE, cleaned_at = NULL,
			asked = cloud_cost_retired.asked + 1`,
		projectID, connectionID).Error; err != nil {
		return err
	}
	audit_logs.GetAuditLogService().WriteAuditLog(
		fmt.Sprintf("Removed the cost data of cloud connection %s (%s)", name, connectionID), &user.ID, &projectID)
	return nil
}

// recheckRetired has the retired connections with cost on the days from..to compared again, after a
// delivery of those days. Asking also counts while a pass runs: it may have compared already.
func recheckRetired(tx *gorm.DB, projectID, connectionID uuid.UUID, from, to string) error {
	return tx.Exec(`UPDATE cloud_cost_retired r SET cleaned_at = NULL, asked = asked + 1
		WHERE (r.project_id = ? OR r.connection_id = ?) AND EXISTS (SELECT 1 FROM cloud_cost_daily d
			WHERE d.project_id = r.project_id AND d.connection_id = r.connection_id AND d.day BETWEEN ? AND ?)`,
		projectID, connectionID, from, to).Error
}

// cleanRetired works through the retired connections with something to compare or remove. One that
// fails doesn't hold up the others, and is tried again at the next pass.
func (s *Service) cleanRetired(ctx context.Context) error {
	var retired []retiredConnection
	if err := storage.GetDb().WithContext(ctx).Raw(`SELECT project_id, connection_id, retired_at, remove_all, asked
		FROM cloud_cost_retired WHERE cleaned_at IS NULL ORDER BY retired_at, connection_id`).
		Scan(&retired).Error; err != nil {
		return err
	}
	var failed error
	for _, each := range retired {
		if err := ctx.Err(); err != nil {
			return errors.Join(failed, err)
		}
		if err := s.clean(ctx, each); err != nil {
			failed = errors.Join(failed, fmt.Errorf("connection %s: %w", each.ConnectionID, err))
		}
	}
	return failed
}

func (s *Service) clean(ctx context.Context, retired retiredConnection) error {
	if err := s.removeRetired(ctx, retired); err != nil {
		return err
	}
	// Marked last, so a pass that is killed halfway is picked up again.
	return storage.GetDb().WithContext(ctx).Exec(`UPDATE cloud_cost_retired SET cleaned_at = ?
		WHERE project_id = ? AND connection_id = ? AND asked = ?`, s.now(), retired.ProjectID, retired.ConnectionID,
		retired.Asked).Error
}

func (s *Service) removeRetired(ctx context.Context, retired retiredConnection) error {
	for _, table := range currentTables {
		if _, err := retention.DeleteBatched(ctx, table, "project_id = ? AND connection_id = ? AND "+stillRetired,
			retired.args()...); err != nil {
			return err
		}
	}
	if retired.RemoveAll {
		for _, table := range []string{"cloud_cost_daily", "cost_anomalies"} {
			if _, err := retention.DeleteBatched(ctx, table, "project_id = ? AND connection_id = ? AND "+stillRetired,
				retired.args()...); err != nil {
				return err
			}
		}
	} else if err := removeDuplicates(ctx, retired); err != nil {
		return err
	}
	// Nothing left of it: it leaves the Cost pages altogether.
	return storage.GetDb().WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		gone := tx.Exec(`DELETE FROM cloud_cost_retired r WHERE r.project_id = ? AND r.connection_id = ?
			AND NOT EXISTS (SELECT 1 FROM cloud_cost_daily d WHERE d.project_id = r.project_id
				AND d.connection_id = r.connection_id)`, retired.ProjectID, retired.ConnectionID)
		if gone.Error != nil || gone.RowsAffected == 0 {
			return gone.Error
		}
		return tx.Exec(`DELETE FROM cloud_cost_sources WHERE project_id = ? AND connection_id = ?`,
			retired.ProjectID, retired.ConnectionID).Error
	})
}

// stillRetired stops a delete once the connection delivers again.
const stillRetired = `EXISTS (SELECT 1 FROM cloud_cost_retired WHERE project_id = ? AND connection_id = ?)`

func (r retiredConnection) args(more ...any) []any {
	return append([]any{r.ProjectID, r.ConnectionID, r.ProjectID, r.ConnectionID}, more...)
}

// accountDay is what must not be counted twice: one account's cost on one day. Cost without an
// account is told apart by its bill.
type accountDay struct {
	Day            string
	Provider       string
	SubAccount     string
	BillingAccount string
}

// removeDuplicates deletes the retired connection's account days another connection has: one of the
// project that is live or was retired later, or the same connection in the project it moved to.
func removeDuplicates(ctx context.Context, retired retiredConnection) error {
	const days = `SELECT DISTINCT to_char(d.day, 'YYYY-MM-DD') AS day, d.provider, d.sub_account,
		CASE WHEN d.sub_account = '' THEN d.billing_account ELSE '' END AS billing_account FROM cloud_cost_daily d`
	db := storage.GetDb().WithContext(ctx)
	var own, others []accountDay
	if err := db.Raw(days+` WHERE d.project_id = ? AND d.connection_id = ?`, retired.ProjectID, retired.ConnectionID).
		Scan(&own).Error; err != nil || len(own) == 0 {
		return err
	}
	first, last := own[0].Day, own[0].Day
	for _, each := range own {
		first, last = min(first, each.Day), max(last, each.Day)
	}
	if err := db.Raw(days+` LEFT JOIN cloud_cost_retired r ON r.project_id = d.project_id
			AND r.connection_id = d.connection_id
		WHERE d.day BETWEEN ? AND ? AND NOT COALESCE(r.remove_all, FALSE) AND (
			(d.project_id = ? AND d.connection_id <> ?
				AND (r.connection_id IS NULL OR (r.retired_at, r.connection_id) > (?, ?::uuid)))
			OR (d.project_id <> ? AND d.connection_id = ? AND r.connection_id IS NULL))`,
		first, last, retired.ProjectID, retired.ConnectionID, retired.RetiredAt, retired.ConnectionID,
		retired.ProjectID, retired.ConnectionID).Scan(&others).Error; err != nil {
		return err
	}
	elsewhere := make(map[accountDay]bool, len(others))
	for _, each := range others {
		elsewhere[each] = true
	}
	byDay := map[string][]accountDay{}
	for _, each := range own {
		if elsewhere[each] {
			byDay[each.Day] = append(byDay[each.Day], each)
		}
	}
	for _, day := range sortedKeys(byDay) {
		for chunk := range slices.Chunk(byDay[day], 1000) {
			keys := make([][]any, 0, len(chunk))
			for _, each := range chunk {
				keys = append(keys, []any{each.Provider, each.SubAccount, each.BillingAccount})
			}
			if _, err := retention.DeleteBatched(ctx, "cloud_cost_daily", `project_id = ? AND connection_id = ?
				AND `+stillRetired+` AND source IN ('api', 'export') AND day = ? AND (provider, sub_account,
				CASE WHEN sub_account = '' THEN billing_account ELSE '' END) IN ?`, retired.args(day, keys)...); err != nil {
				return err
			}
		}
	}
	// The same anomaly found through both connections is one.
	return db.Exec(`DELETE FROM cost_anomalies a WHERE a.project_id = ? AND a.connection_id = ? AND EXISTS (
		SELECT 1 FROM cost_anomalies b WHERE b.project_id = a.project_id AND b.connection_id <> a.connection_id
			AND b.day = a.day AND b.sub_account = a.sub_account AND b.service = a.service AND b.currency = a.currency
			AND NOT EXISTS (SELECT 1 FROM cloud_cost_retired r WHERE r.project_id = b.project_id
				AND r.connection_id = b.connection_id))`, retired.ProjectID, retired.ConnectionID).Error
}
