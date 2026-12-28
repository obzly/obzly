package correlation_worker_test

import (
	"encoding/json"
	"testing"
	"time"

	"obzly/internal/features/alerting"
	"obzly/internal/storage"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
)

// The scanner queues one "incident opened" notification for a session past
// the project's thresholds, and none again when it rescans the window.
func Test_CorrelateProject_WithIncidentNotifications_QueuesTheOpeningOnce(t *testing.T) {
	projectID := createTestProject(t)
	notifyIncidents(t, projectID, 2)
	now := time.Now().UTC()

	storeErrorLog(t, projectID, "checkout", now.Add(-time.Minute), "")
	storeErrorLog(t, projectID, "checkout", now.Add(-50*time.Second), "")
	runWorker(t, projectID)
	require.NoError(t, storage.GetDb().Exec("DELETE FROM correlation_watermarks WHERE project_id = ?", projectID).Error)
	runWorker(t, projectID) // rescans the same window: nothing new
	storeErrorLog(t, projectID, "checkout", time.Now().UTC(), "")
	runWorker(t, projectID) // extends the incident

	var payloads []string
	require.NoError(t, storage.GetDb().Raw(`SELECT payload::text FROM notification_outbox WHERE project_id = ?`,
		projectID).Scan(&payloads).Error)
	require.Len(t, payloads, 1)
	var payload alerting.Notification
	require.NoError(t, json.Unmarshal([]byte(payloads[0]), &payload))
	require.Equal(t, alerting.KindIncident, payload.Kind)
	require.Equal(t, alerting.StatusFiring, payload.Status)
	require.Equal(t, []string{"checkout"}, payload.Incident.Services)
	require.Equal(t, 2, payload.Incident.SignalCount)
	var tracked int
	require.NoError(t, storage.GetDb().Raw(`SELECT signal_count FROM incident_notifications WHERE project_id = ?`,
		projectID).Scan(&tracked).Error)
	require.Equal(t, 3, tracked, "each signal counts once")
}

// Each monitor that fails is its own incident, named after the monitor.
func Test_CorrelateProject_WhenMonitorsFail_NotifiesOneIncidentPerMonitor(t *testing.T) {
	projectID := createTestProject(t)
	notifyIncidents(t, projectID, 2)
	now := time.Now().UTC()
	for i := range 2 {
		at := now.Add(-time.Duration(i+1) * time.Minute)
		storeFailedRun(t, projectID, "mon-1", "Public API health", at, 60)
		storeFailedRun(t, projectID, "mon-2", "Checkout page", at, 1800)
	}

	runWorker(t, projectID)

	var texts []string
	require.NoError(t, storage.GetDb().Raw(`SELECT (payload->>'ruleName') || ' - ' || (payload->>'summary')
		FROM notification_outbox WHERE project_id = ?`, projectID).Scan(&texts).Error)
	require.ElementsMatch(t, []string{
		"Incident: Public API health - 2 failed run(s)", "Incident: Checkout page - 2 failed run(s)",
	}, texts)
	var quiet []int
	require.NoError(t, storage.GetDb().Raw(`SELECT quiet_seconds FROM incident_notifications WHERE project_id = ?
		ORDER BY quiet_seconds`, projectID).Scan(&quiet).Error)
	require.Equal(t, []int{900, 3900}, quiet, "a monitor run every 30 minutes gets longer")
}

// notifyIncidents turns the project's incident notifications on, from
// minSignals signals.
func notifyIncidents(t *testing.T, projectID uuid.UUID, minSignals int) {
	t.Helper()
	channelID := uuid.New()
	require.NoError(t, storage.GetDb().Exec(`INSERT INTO notification_channels
		(id, name, kind, config_encrypted, source, all_projects, project_ids)
		VALUES (?, ?, 'webhook', 'x', 'local', FALSE, ?::jsonb)`,
		channelID, "incident-hook "+channelID.String()[:8], `["`+projectID.String()+`"]`).Error)
	t.Cleanup(func() { storage.GetDb().Exec("DELETE FROM notification_channels WHERE id = ?", channelID) })
	now := time.Now().UTC()
	require.NoError(t, storage.GetDb().Save(&alerting.IncidentNotificationSettings{
		ProjectID: projectID, NotifyOpen: true, MinSignals: minSignals, MinServices: 5, Severity: alerting.SeverityHigh,
		ChannelIDs: alerting.UUIDList{channelID}, UpdatedAt: &now,
	}).Error)
}
