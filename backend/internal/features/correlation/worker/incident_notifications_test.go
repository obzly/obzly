package correlation_worker_test

import (
	"encoding/json"
	"errors"
	"testing"
	"time"

	"obzly/internal/features/alerting"
	correlation_core "obzly/internal/features/correlation/core"
	correlation_worker "obzly/internal/features/correlation/worker"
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

// A worker stopped after it stored an incident, before it told the
// notifications: the next scan finds every signal stored already, and must
// tell them all the same, once.
func Test_CorrelateProject_AfterAStopBeforeTheNotifications_StillQueuesTheOpeningOnce(t *testing.T) {
	projectID := createTestProject(t)
	notifyIncidents(t, projectID, 2)
	storeErrorLog(t, projectID, "checkout", time.Now().UTC().Add(-time.Minute), "")
	storeErrorLog(t, projectID, "checkout", time.Now().UTC().Add(-50*time.Second), "")
	real := correlation_core.GetIncidentSessionRepository()
	correlation_core.SetRepository(stopsBeforeNotifying{real})
	t.Cleanup(func() { correlation_core.SetRepository(real) })
	_ = correlation_worker.GetCorrelationBackgroundService().ExecuteTaskForProjectForTest(projectID)
	correlation_core.SetRepository(real)
	queued := func() (count int) {
		require.NoError(t, storage.GetDb().Raw(`SELECT count(*) FROM notification_outbox WHERE project_id = ?`,
			projectID).Scan(&count).Error)
		return count
	}
	require.Zero(t, queued())
	require.Len(t, listSessions(t, projectID), 1)

	runWorker(t, projectID)
	runWorker(t, projectID)

	require.Equal(t, 1, queued())
	require.Len(t, listSessions(t, projectID), 1)
	var tracked int
	require.NoError(t, storage.GetDb().Raw(`SELECT signal_count FROM incident_notifications WHERE project_id = ?`,
		projectID).Scan(&tracked).Error)
	require.Equal(t, 2, tracked)
}

// Two workers overlap after the leader lock was lost: the other one adds
// signals, or counts them, between this one's reading and counting. None is
// lost and none counts twice.
func Test_CorrelateProject_WhenAnotherWorkerOverlaps_CountsEachSignalOnce(t *testing.T) {
	real := correlation_core.GetIncidentSessionRepository()
	overlapped := func(t *testing.T, other func(projectID uuid.UUID)) (tracked, openings int) {
		projectID := createTestProject(t)
		notifyIncidents(t, projectID, 5)
		storeErrorsOf(t, projectID, "checkout", time.Now().UTC().Add(-time.Minute), time.Second, 2)
		correlation_core.SetRepository(&overlappedByAnother{IncidentSessionRepository: real, other: func() {
			correlation_core.SetRepository(real)
			other(projectID)
		}})
		t.Cleanup(func() { correlation_core.SetRepository(real) })
		runWorker(t, projectID)
		correlation_core.SetRepository(real)
		runWorker(t, projectID)
		require.NoError(t, storage.GetDb().Raw(`SELECT signal_count FROM incident_notifications WHERE project_id = ?`,
			projectID).Scan(&tracked).Error)
		require.NoError(t, storage.GetDb().Raw(`SELECT count(*) FROM notification_outbox WHERE project_id = ?`,
			projectID).Scan(&openings).Error)
		return tracked, openings
	}

	t.Run("it adds signals", func(t *testing.T) {
		tracked, openings := overlapped(t, func(projectID uuid.UUID) {
			session := sessionOf(t, projectID, "checkout")
			var signals []*correlation_core.IncidentSessionSignal
			for range 10 {
				signals = append(signals, &correlation_core.IncidentSessionSignal{
					SignalType: correlation_core.SignalTypeLog, SignalRef: correlation_core.SignalRefLog(uuid.NewString()),
					OccurredAt: time.Now().UTC(),
				})
			}
			require.NoError(t, real.ExtendSession(projectID, uuid.MustParse(session.ID), signals, 0))
		})
		require.Equal(t, 12, tracked)
		require.Equal(t, 1, openings)
	})

	t.Run("it counts them", func(t *testing.T) {
		tracked, openings := overlapped(t, func(projectID uuid.UUID) { runWorker(t, projectID) })
		require.Equal(t, 2, tracked)
		require.Zero(t, openings)
	})
}

// Regression: one statement took a parameter per uncounted session, and
// Postgres refuses more than 65,535, so a long backlog was never counted.
func Test_CorrelateProject_WithMoreUncountedIncidentsThanOneTransactionTakes_CountsThemAll(t *testing.T) {
	projectID := createTestProject(t)
	notifyIncidents(t, projectID, 1_000_000)
	require.NoError(t, storage.GetDb().Exec(`
		INSERT INTO incident_sessions (id, project_id, service_name, services, window_start, window_end, trigger_type,
			trigger_summary, created_at, pending_logs, pending_from, pending_to)
		SELECT gen_random_uuid(), ?, 'service-' || g, jsonb_build_array('service-' || g), now(), now(), 'error_log',
			'x', now(), 1, now(), now()
		FROM generate_series(1, 2500) g`, projectID).Error)
	storeErrorsOf(t, projectID, "checkout", time.Now().UTC().Add(-time.Minute), time.Second, 2)

	runWorker(t, projectID)

	var uncounted, counted int
	require.NoError(t, storage.GetDb().Raw(`SELECT count(*) FROM incident_sessions
		WHERE project_id = ? AND pending_to IS NOT NULL`, projectID).Scan(&uncounted).Error)
	require.NoError(t, storage.GetDb().Raw(`SELECT sum(signal_count) FROM incident_notifications
		WHERE project_id = ?`, projectID).Scan(&counted).Error)
	require.Zero(t, uncounted)
	require.Equal(t, 2502, counted)
}

// overlappedByAnother runs other once, after the pending signals were read.
type overlappedByAnother struct {
	correlation_core.IncidentSessionRepository
	other func()
}

func (r *overlappedByAnother) PendingSignals(
	projectID uuid.UUID, since time.Time, limit int,
) ([]*correlation_core.PendingSignals, error) {
	pending, err := r.IncidentSessionRepository.PendingSignals(projectID, since, limit)
	r.other()
	return pending, err
}

type stopsBeforeNotifying struct {
	correlation_core.IncidentSessionRepository
}

func (stopsBeforeNotifying) PendingSignals(uuid.UUID, time.Time, int) ([]*correlation_core.PendingSignals, error) {
	return nil, errors.New("stopped")
}

func (stopsBeforeNotifying) SetWatermark(uuid.UUID, time.Time) error { return errors.New("stopped") }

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
