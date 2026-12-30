package posture

import (
	"slices"
	"time"

	"github.com/google/uuid"
	"gorm.io/gorm"

	"obzly/internal/synthetics/spec"
)

const (
	// notCountedAfter: a connection, account or region not read for this long counts in no score or
	// total. Its findings stay as they are: not being read doesn't mean it is gone.
	notCountedAfter = 30 * 24 * time.Hour

	goneScopeNote  = "The connection no longer covers this account or region"
	goneConnection = "This connection no longer reads security posture into this project"
)

// countedSQL limits findings to connections read since then, without their accounts that weren't: one
// can leave a connection silently (see spec.PostureBatch.Accounts). An account without any run is not
// judged: a Security Hub administrator account's members were sent without theirs.
func countedSQL(projects []uuid.UUID, since time.Time) (string, []any) {
	return `(connection_id IN (SELECT connection_id FROM posture_scope_runs
			WHERE project_id IN ? AND scanned_at > ?)
		AND (project_id, connection_id, account) NOT IN (SELECT project_id, connection_id, account
			FROM posture_scope_runs WHERE project_id IN ? GROUP BY 1, 2, 3 HAVING max(scanned_at) <= ?))`,
		[]any{projects, since, projects, since}
}

// countedFindings is countedSQL for loaded findings, from all runs of their projects.
func countedFindings(runs []scopeRun, since time.Time) func(*Finding) bool {
	type account struct {
		project, connection uuid.UUID
		id                  string
	}
	connections, accounts := map[uuid.UUID]bool{}, map[account]bool{}
	for i := range runs {
		run := &runs[i]
		read := run.ScannedAt.After(since)
		connections[run.ConnectionID] = connections[run.ConnectionID] || read
		key := account{run.ProjectID, run.ConnectionID, run.Account}
		accounts[key] = accounts[key] || read
	}
	return func(finding *Finding) bool {
		read, known := accounts[account{finding.ProjectID, finding.ConnectionID, finding.Account}]
		return connections[finding.ConnectionID] && (read || !known)
	}
}

// retireConnection closes what a connection had once it stopped reading posture into the project.
// Probes repeat it, so it does nothing the second time.
func retireConnection(tx *gorm.DB, projectID, connectionID uuid.UUID, now time.Time) error {
	var open []Finding
	if err := tx.Select("id", "project_id", "severity").Where("project_id = ? AND connection_id = ? AND status = ?",
		projectID, connectionID, StatusOpen).Find(&open).Error; err != nil {
		return err
	}
	events := make([]Event, 0, len(open))
	ids := make([]uuid.UUID, 0, len(open))
	for i := range open {
		ids = append(ids, open[i].ID)
		events = append(events, event(&open[i], EventResolved, now, "", goneConnection))
	}
	if err := resolveFindings(tx, ids, events, now); err != nil {
		return err
	}
	if err := tx.Where("project_id = ? AND connection_id = ?", projectID, connectionID).
		Delete(&scopeRun{}).Error; err != nil {
		return err
	}
	return endScores(tx, projectID, connectionID, now)
}

// dropGoneRuns removes the runs of accounts and regions the connection no longer covers.
func dropGoneRuns(tx *gorm.DB, projectID, connectionID uuid.UUID, accounts []spec.CloudAccount, now time.Time) error {
	if len(accounts) == 0 {
		return nil
	}
	var scopes []struct{ Account, Region string }
	if err := tx.Raw(`SELECT DISTINCT account, region FROM posture_scope_runs
		WHERE project_id = ? AND connection_id = ?`, projectID, connectionID).Scan(&scopes).Error; err != nil {
		return err
	}
	gone := false
	for _, scope := range scopes {
		if spec.StillCovered(accounts, scope.Account, scope.Region) {
			continue
		}
		gone = true
		if err := tx.Where("project_id = ? AND connection_id = ? AND account = ? AND region = ?", projectID,
			connectionID, scope.Account, scope.Region).Delete(&scopeRun{}).Error; err != nil {
			return err
		}
	}
	if !gone {
		return nil
	}
	return endScores(tx, projectID, connectionID, now)
}

// endScores records that standards without any run left have no score from today on: Trends carries a
// connection's last score forward.
func endScores(tx *gorm.DB, projectID, connectionID uuid.UUID, now time.Time) error {
	day := now.UTC().Format(dayLayout)
	return tx.Exec(`INSERT INTO posture_scores_daily (project_id, connection_id, standard, day, passed, failed,
			passed_controls, failed_controls)
		SELECT ?, ?, standard, ?, 0, 0, '[]', '[]' FROM (
			SELECT DISTINCT ON (standard) standard, passed + failed AS evaluated FROM posture_scores_daily
			WHERE project_id = ? AND connection_id = ? ORDER BY standard, day DESC) latest
		WHERE evaluated > 0 AND standard NOT IN (SELECT standard FROM posture_scope_runs
			WHERE project_id = ? AND connection_id = ?)
		ON CONFLICT (project_id, connection_id, standard, day) DO UPDATE SET passed = 0, failed = 0,
			passed_controls = '[]', failed_controls = '[]'`,
		projectID, connectionID, day, projectID, connectionID, projectID, connectionID).Error
}

// resolveFindings closes findings with the events that say why.
func resolveFindings(tx *gorm.DB, ids []uuid.UUID, events []Event, at time.Time) error {
	for chunk := range slices.Chunk(ids, 1000) {
		if err := tx.Model(&Finding{}).Where("id IN ?", chunk).
			Updates(map[string]any{"status": StatusResolved, "resolved_at": at}).Error; err != nil {
			return err
		}
	}
	if len(events) == 0 {
		return nil
	}
	return tx.CreateInBatches(events, 500).Error
}
