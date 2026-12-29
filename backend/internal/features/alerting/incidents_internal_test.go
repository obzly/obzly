package alerting

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"time"

	"obzly/internal/storage"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
)

// An incident notifies once when it crosses its thresholds, however many
// sessions the scanner folds into it, and once when it ends.
func Test_IncidentNotifications_CrossingThresholds_NotifiesOpenAndEndOnce(t *testing.T) {
	rec := newReceiver(t)
	f := newFixture(t, rec.server.URL, loopbackSender(t))
	saveIncidentSettings(t, f, true, true, 5, 3)
	start := time.Now().UTC().Add(-10 * time.Minute)

	// Below both thresholds: tracked, not notified.
	first := observed([]string{"checkout"}, 2, 1, start)
	require.NoError(t, ObserveIncidentSessions(f.projectID, []ObservedSession{first}, start, nil))
	require.Empty(t, f.outbox(t))

	// A session sharing checkout within the quiet period joins it and
	// crosses minSignals (3 + 3 >= 5).
	second := observed([]string{"checkout", "payments"}, 2, 1, start.Add(time.Minute))
	require.NoError(t, ObserveIncidentSessions(f.projectID, []ObservedSession{second}, start.Add(time.Minute), nil))
	items := f.outbox(t)
	require.Len(t, items, 1)
	require.Equal(t, StatusFiring, items[0].Status)
	require.Nil(t, items[0].RuleID)
	payload := items[0].Payload
	require.Equal(t, KindIncident, payload.Kind)
	require.Equal(t, SeverityCritical, payload.Severity)
	require.Equal(t, first.ID, payload.Incident.ID, "the link opens the incident's first session")
	require.Equal(t, []string{"checkout", "payments"}, payload.Incident.Services)
	require.Equal(t, 6, payload.Incident.SignalCount)

	// More sessions of the same incident: no new notification.
	third := observed([]string{"payments"}, 10, 0, start.Add(2*time.Minute))
	require.NoError(t, ObserveIncidentSessions(f.projectID, []ObservedSession{third}, start.Add(2*time.Minute), nil))
	require.Len(t, f.outbox(t), 1)

	// Still within the quiet period: not ended.
	require.NoError(t, f.endQuiet(third.WindowEnd.Add(IncidentQuietPeriod-time.Minute)))
	require.Len(t, f.outbox(t), 1)
	ended := third.WindowEnd.Add(IncidentQuietPeriod + time.Minute)
	require.NoError(t, f.endQuiet(ended))
	require.NoError(t, f.endQuiet(ended.Add(time.Minute)))
	items = f.outbox(t)
	require.Len(t, items, 2)
	require.Equal(t, StatusResolved, items[1].Status)
	require.Equal(t, items[0].Fingerprint, items[1].Fingerprint, "PagerDuty resolves the same incident")
	require.Equal(t, 16, items[1].Payload.Incident.SignalCount)

	// Delivered through the outbox like any alert.
	f.clock = ended.Add(time.Minute)
	for range 2 { // one after the other
		_, err := f.dispatcher.dispatchOnce(context.Background())
		require.NoError(t, err)
	}
	payloads := rec.payloads()
	require.Len(t, payloads, 2)
	require.Equal(t, "incident", payloads[0]["kind"])
	require.Equal(t, "critical", payloads[0]["severity"])
}

// Enough services alone open an incident; a session sharing none of its
// services, or starting after the quiet period, is another incident.
func Test_IncidentNotifications_ServicesThresholdAndSeparateIncidents(t *testing.T) {
	f := newFixture(t, "https://example.com/hook", newSender())
	saveIncidentSettings(t, f, true, false, 1000, 2)
	start := time.Now().UTC().Add(-time.Hour)

	require.NoError(t, ObserveIncidentSessions(f.projectID, []ObservedSession{
		observed([]string{"a", "b"}, 1, 0, start),
		observed([]string{"c", "d"}, 1, 0, start),
		observed([]string{"a", "b"}, 1, 0, start.Add(IncidentQuietPeriod+10*time.Minute)),
	}, start, nil))
	require.Len(t, f.outbox(t), 3)

	// notifyEnd off: ending queues nothing.
	require.NoError(t, f.endQuiet(time.Now().UTC()))
	require.Len(t, f.outbox(t), 3)
}

// Off (or never set): sessions aren't even tracked.
func Test_IncidentNotifications_WhenOff_QueuesNothing(t *testing.T) {
	f := newFixture(t, "https://example.com/hook", newSender())
	start := time.Now().UTC()
	require.NoError(t, ObserveIncidentSessions(f.projectID, []ObservedSession{
		observed([]string{"a", "b", "c"}, 50, 50, start),
	}, start, nil))
	saveIncidentSettings(t, f, false, false, 1, 1)
	require.NoError(t, ObserveIncidentSessions(f.projectID, []ObservedSession{
		observed([]string{"a", "b", "c"}, 50, 50, start),
	}, start, nil))
	require.Empty(t, f.outbox(t))
	var tracked int64
	require.NoError(t, storage.GetDb().Model(&incidentRecord{}).Where("project_id = ?", f.projectID).
		Count(&tracked).Error)
	require.Zero(t, tracked)
}

// A silence matching an incident notification's labels mutes it.
func Test_IncidentNotifications_MatchingSilence_MutesIt(t *testing.T) {
	rec := newReceiver(t)
	f := newFixture(t, rec.server.URL, loopbackSender(t))
	saveIncidentSettings(t, f, true, false, 1, 1)
	require.NoError(t, f.repo.saveSilence(&Silence{
		ID: uuid.New(), ProjectID: f.projectID, Matchers: Matchers{{Name: "alertname", Value: incidentAlertName}},
		StartsAt: f.clock.Add(-time.Minute), EndsAt: f.clock.Add(time.Hour), CreatedAt: f.clock,
	}))
	require.NoError(t, ObserveIncidentSessions(f.projectID, []ObservedSession{
		observed([]string{"a"}, 3, 0, f.clock),
	}, f.clock, nil))
	_, err := f.dispatcher.dispatchOnce(context.Background())
	require.NoError(t, err)
	require.Empty(t, rec.payloads())
	require.Equal(t, "silenced", f.outbox(t)[0].LastError)
}

// A session the scanner extends stays one incident: one opening, with only
// the added signals counted each time.
func Test_IncidentNotifications_WhenASessionIsExtended_OpensOnceAndCountsEachSignalOnce(t *testing.T) {
	f := newFixture(t, "https://example.com/hook", newSender())
	saveIncidentSettings(t, f, true, false, 3, 5)
	start := time.Now().UTC().Add(-30 * time.Minute)
	session := observed([]string{"checkout"}, 2, 0, start)
	for i := range 4 {
		session.WindowStart = start.Add(time.Duration(i) * time.Minute)
		session.WindowEnd = session.WindowStart
		require.NoError(t, ObserveIncidentSessions(f.projectID, []ObservedSession{session}, session.WindowEnd, nil))
	}

	items := f.outbox(t)
	require.Len(t, items, 1)
	require.Equal(t, 4, items[0].Payload.Incident.SignalCount)
	require.Equal(t, 8, f.incidents(t)[0].SignalCount)
}

// Every failing monitor is its own incident, whatever its name, and its
// texts speak of runs.
func Test_IncidentNotifications_WhenMonitorsFail_NotifiesEachAndNamesIt(t *testing.T) {
	f := newFixture(t, "https://example.com/hook", newSender())
	saveIncidentSettings(t, f, true, false, 1, 5)
	start := time.Now().UTC().Add(-time.Hour)
	first, second := observed([]string{"Shop"}, 12, 0, start), observed([]string{"Shop"}, 3, 0, start)
	first.MonitorID, second.MonitorID = "mon-1", "mon-2"
	service := observed([]string{"Shop"}, 1, 0, start)

	require.NoError(t, ObserveIncidentSessions(f.projectID, []ObservedSession{first, second, service}, start, nil))
	renamed := observed([]string{"Web shop"}, 1, 0, start.Add(time.Minute))
	renamed.MonitorID = "mon-1"
	require.NoError(t, ObserveIncidentSessions(f.projectID, []ObservedSession{renamed}, start, nil))

	items := f.outbox(t)
	require.Len(t, items, 3, "a renamed monitor is still the same one")
	summaries := map[string]Notification{}
	for _, item := range items {
		require.Equal(t, "Incident: Shop", item.Payload.RuleName)
		summaries[item.Payload.Summary] = item.Payload
	}
	require.Contains(t, summaries, "3 failed run(s)")
	require.Contains(t, summaries, "1 error signal(s) across 1 service(s)")
	require.Equal(t, "mon-1", summaries["12 failed run(s)"].Incident.MonitorID)

	rc := renderContext{ProjectName: "Contoso Shop", Now: start.Add(time.Minute)}
	for _, kind := range []string{ChannelSlack, ChannelEmail} {
		message, err := renderWith(kind, DefaultTemplate(kind), summaries["12 failed run(s)"], rc)
		require.NoError(t, err)
		require.Contains(t, message.Text, "12 failed run(s)")
		require.Contains(t, message.Text, "Monitor: Shop")
		require.NotContains(t, message.Text, "Services:")
		require.NotContains(t, message.Text, "error spans")
	}
}

// A monitor that runs rarely gets the time it asked for, before its incident
// ends and to join it.
func Test_IncidentNotifications_WhenASessionAsksForALongerQuietPeriod_EndsOnlyAfterIt(t *testing.T) {
	f := newFixture(t, "https://example.com/hook", newSender())
	saveIncidentSettings(t, f, true, true, 1, 5)
	start := time.Now().UTC().Add(-3 * time.Hour)
	monitor := observed([]string{"Nightly report"}, 1, 0, start)
	monitor.MonitorID, monitor.Quiet = "mon-1", 65*time.Minute
	usual := observed([]string{"checkout"}, 1, 0, start)
	require.NoError(t, ObserveIncidentSessions(f.projectID, []ObservedSession{monitor, usual}, start, nil))
	require.Len(t, f.outbox(t), 2)

	require.NoError(t, f.endQuiet(monitor.WindowEnd.Add(20*time.Minute)))
	items := f.outbox(t)
	require.Len(t, items, 3, "only the service's ended")
	require.Equal(t, "Incident: checkout", items[2].Payload.RuleName)

	again := monitor
	again.Quiet = 0 // it moved to an older probe: the longest quiet period seen counts
	again.WindowStart = monitor.WindowEnd.Add(60 * time.Minute)
	again.WindowEnd = again.WindowStart
	require.NoError(t, ObserveIncidentSessions(f.projectID, []ObservedSession{again}, again.WindowEnd, nil))
	require.Len(t, f.outbox(t), 3, "the same incident")

	require.NoError(t, f.endQuiet(again.WindowEnd.Add(66*time.Minute)))
	items = f.outbox(t)
	require.Len(t, items, 4)
	require.Equal(t, StatusResolved, items[3].Status)
	require.Equal(t, "2 failed run(s)", items[3].Payload.Summary)
}

// Signals that arrive after their incident ended continue it: silently when
// nobody was told of the end, else announced again only once it crosses the
// thresholds anew.
func Test_IncidentNotifications_WhenSignalsArriveAfterTheEnd_ContinuesTheIncident(t *testing.T) {
	for _, notifyEnd := range []bool{false, true} {
		t.Run(fmt.Sprintf("notifyEnd %t", notifyEnd), func(t *testing.T) {
			f := newFixture(t, "https://example.com/hook", newSender())
			saveIncidentSettings(t, f, true, notifyEnd, 3, 5)
			start := time.Now().UTC().Add(-time.Hour)
			session := observed([]string{"checkout"}, 3, 0, start)
			require.NoError(t, ObserveIncidentSessions(f.projectID, []ObservedSession{session}, start, nil))
			ended := session.WindowEnd.Add(IncidentQuietPeriod + time.Minute)
			require.NoError(t, f.endQuiet(ended))
			told := len(f.outbox(t))

			late := session // the same session: its row can't be stored twice
			late.ErrorLogs = 1
			late.WindowStart = session.WindowEnd.Add(10 * time.Minute)
			late.WindowEnd = late.WindowStart
			require.NoError(t, ObserveIncidentSessions(f.projectID, []ObservedSession{late}, ended.Add(time.Minute), nil))

			require.Len(t, f.outbox(t), told, "one late signal announces nothing")
			records := f.incidents(t)
			require.Len(t, records, 1)
			require.Nil(t, records[0].EndedAt)

			late.ErrorLogs = 2
			require.NoError(t, ObserveIncidentSessions(f.projectID, []ObservedSession{late}, ended.Add(time.Minute), nil))
			if notifyEnd {
				items := f.outbox(t)
				require.Len(t, items, told+1, "told that it ended, the user hears that it goes on")
				require.Equal(t, StatusFiring, items[told].Status)
				require.Equal(t, 3, items[told].Payload.Incident.SignalCount)
			} else {
				require.Len(t, f.outbox(t), 1, "never a second opening")
				require.Equal(t, 6, f.incidents(t)[0].SignalCount)
			}
		})
	}
}

// A project whose scan lags ends its incidents as of the time it was scanned
// to: later signals exist that nobody has read yet. One whose scan failed ends
// none.
func Test_EndQuietIncidents_WhenAProjectIsBehind_EndsWhatWasQuietByTheTimeItWasScannedTo(t *testing.T) {
	behind := newFixture(t, "https://example.com/hook", newSender())
	idle := newFixture(t, "https://example.com/hook", newSender())
	now := time.Now().UTC()
	start := now.Add(-2 * time.Hour)
	for _, f := range []*fixture{behind, idle} {
		saveIncidentSettings(t, f, true, true, 1, 1)
		require.NoError(t, ObserveIncidentSessions(f.projectID, []ObservedSession{
			observed([]string{"recovered"}, 1, 0, start),
			observed([]string{"failing"}, 1, 0, start.Add(50*time.Minute)),
		}, start, nil))
	}
	scope := IncidentScope{Only: []uuid.UUID{behind.projectID, idle.projectID}}

	scope.Behind = map[uuid.UUID]time.Time{behind.projectID: {}}
	require.NoError(t, EndQuietIncidents(now, now, scope))
	require.Len(t, behind.outbox(t), 2, "its scan failed")
	require.Len(t, idle.outbox(t), 4)

	scope.Behind[behind.projectID] = start.Add(time.Hour)
	require.NoError(t, EndQuietIncidents(now, now, scope))
	items := behind.outbox(t)
	require.Len(t, items, 3)
	require.Equal(t, "Incident: recovered", items[2].Payload.RuleName)

	scope.Behind = nil
	require.NoError(t, EndQuietIncidents(now, now, scope))
	require.Len(t, behind.outbox(t), 4)
}

// Regression: an outage read after it was over opens and ends in one pass, and
// what is due together is sent in any order. PagerDuty told of the end first
// kept the incident open for good. The order holds while deliveries fail too.
func Test_IncidentNotifications_WhenSeveralAreDue_SendsThemInOrder(t *testing.T) {
	rec := newReceiver(t)
	f := newFixture(t, rec.server.URL, loopbackSender(t))
	saveIncidentSettings(t, f, true, true, 1, 1)
	now := time.Now().UTC()
	session := observed([]string{"checkout"}, 3, 0, now.Add(-time.Hour))
	require.NoError(t, ObserveIncidentSessions(f.projectID, []ObservedSession{session}, now, nil))
	require.NoError(t, f.endQuiet(now.Add(time.Second)))
	require.NoError(t, ObserveIncidentSessions(f.projectID, []ObservedSession{session}, now.Add(2*time.Second), nil))
	require.Len(t, f.outbox(t), 3)
	dispatch := func(at time.Time) []string {
		f.clock = at
		_, err := f.dispatcher.dispatchOnce(context.Background())
		require.NoError(t, err)
		var sent []string
		for _, item := range f.outbox(t) {
			if item.SentAt != nil {
				sent = append(sent, item.Status)
			}
		}
		return sent
	}

	// The opening's channel is paused until later: nothing overtakes it.
	require.NoError(t, storage.GetDb().Model(&OutboxItem{}).Where("id = ?", f.outbox(t)[0].ID).
		Update("next_attempt_at", now.Add(5*time.Minute)).Error)
	require.Empty(t, dispatch(now.Add(4*time.Minute)))

	require.Equal(t, []string{StatusFiring}, dispatch(now.Add(6*time.Minute)))
	require.Equal(t, []string{StatusFiring, StatusResolved}, dispatch(now.Add(6*time.Minute)))
	require.Equal(t, []string{StatusFiring, StatusResolved, StatusFiring}, dispatch(now.Add(6*time.Minute)))
}

// One that is given up doesn't hold the next one back.
func Test_IncidentNotifications_WhenTheOpeningWasGivenUp_StillSendsTheEnding(t *testing.T) {
	rec := newReceiver(t)
	f := newFixture(t, rec.server.URL, loopbackSender(t))
	saveIncidentSettings(t, f, true, true, 1, 1)
	now := time.Now().UTC()
	require.NoError(t, ObserveIncidentSessions(f.projectID,
		[]ObservedSession{observed([]string{"checkout"}, 3, 0, now.Add(-time.Hour))}, now, nil))
	require.NoError(t, f.endQuiet(now.Add(time.Second)))
	require.NoError(t, storage.GetDb().Model(&OutboxItem{}).Where("id = ?", f.outbox(t)[0].ID).
		Update("failed_at", now).Error)

	f.clock = now.Add(time.Minute)
	_, err := f.dispatcher.dispatchOnce(context.Background())

	require.NoError(t, err)
	require.Len(t, rec.payloads(), 1)
	require.Equal(t, StatusResolved, rec.payloads()[0]["status"])
}

// Regression: with ended incidents in the condition too, every scan of every
// project read the whole table.
func Test_ContinuableIncidents_HasAnIndexForEveryCondition(t *testing.T) {
	require.NoError(t, storage.GetDb().Transaction(func(tx *gorm.DB) error {
		statement := tx.ToSQL(func(tx *gorm.DB) *gorm.DB {
			return continuableIncidents(tx, uuid.New(), []uuid.UUID{uuid.New()}, time.Now().UTC()).
				Find(&[]*incidentRecord{})
		})
		// Without a choice, whatever the size and statistics of the test table.
		if err := tx.Exec("SET LOCAL enable_seqscan = off").Error; err != nil {
			return err
		}
		var plan []string
		if err := tx.Raw("EXPLAIN " + statement).Scan(&plan).Error; err != nil {
			return err
		}
		require.NotContains(t, strings.Join(plan, "\n"), "Seq Scan")
		require.Contains(t, statement, "FOR UPDATE")
		return nil
	}))
}

// endQuiet ends the project's incidents that were quiet by now.
func (f *fixture) endQuiet(now time.Time) error { return EndQuietIncidents(now, now, f.scope()) }

// scope is the fixture's project: other packages' tests share the database.
func (f *fixture) scope() IncidentScope {
	return IncidentScope{Only: []uuid.UUID{f.projectID}}
}

// incidents is the project's incident records, oldest first.
func (f *fixture) incidents(t *testing.T) []incidentRecord {
	t.Helper()
	var records []incidentRecord
	require.NoError(t, storage.GetDb().Where("project_id = ?", f.projectID).Order("opened_at").Find(&records).Error)
	return records
}

func saveIncidentSettings(t *testing.T, f *fixture, open, end bool, minSignals, minServices int) {
	t.Helper()
	now := time.Now().UTC()
	require.NoError(t, storage.GetDb().Save(&IncidentNotificationSettings{
		ProjectID: f.projectID, NotifyOpen: open, NotifyEnd: end, MinSignals: minSignals, MinServices: minServices,
		Severity: SeverityCritical, ChannelIDs: UUIDList{f.channel.ID}, UpdatedAt: &now,
	}).Error)
}

func observed(services []string, errorLogs, errorSpans int, start time.Time) ObservedSession {
	return ObservedSession{
		ID: uuid.New(), Services: services, ErrorLogs: errorLogs, ErrorSpans: errorSpans,
		WindowStart: start, WindowEnd: start.Add(30 * time.Second),
	}
}
