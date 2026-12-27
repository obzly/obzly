package system_health

import (
	"context"
	"net/http"
	"os"
	"testing"
	"time"

	"obzly/internal/features/alerting"
	logs_testsupport "obzly/internal/features/logs/testsupport"
	metrics_testsupport "obzly/internal/features/metrics/testsupport"
	spans_testsupport "obzly/internal/features/spans/testsupport"
	users_enums "obzly/internal/features/users/enums"
	users_middleware "obzly/internal/features/users/middleware"
	users_services "obzly/internal/features/users/services"
	users_testing "obzly/internal/features/users/testing"
	"obzly/internal/storage"
	"obzly/internal/util/logger"
	test_utils "obzly/internal/util/testing"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestMain(m *testing.M) {
	logs_testsupport.SetupRepository()
	metrics_testsupport.SetupRepository()
	spans_testsupport.SetupRepository()
	os.Exit(m.Run())
}

func createTestRouter() *gin.Engine {
	gin.SetMode(gin.TestMode)
	router := gin.New()
	protected := router.Group("/api/v1")
	protected.Use(users_middleware.AuthMiddleware(users_services.GetUserService()))
	GetController().RegisterRoutes(protected)
	return router
}

func createChannel(t *testing.T, allProjects bool) uuid.UUID {
	t.Helper()
	now := time.Now().UTC()
	channel := &alerting.NotificationChannel{
		ID: uuid.New(), Name: "health-" + uuid.NewString()[:8], Kind: alerting.ChannelWebhook, Source: "local",
		AllProjects: allProjects, HealthAlerts: true, CreatedAt: now, UpdatedAt: now,
	}
	require.NoError(t, storage.GetDb().Create(channel).Error)
	t.Cleanup(func() { storage.GetDb().Delete(&alerting.NotificationChannel{}, "id = ?", channel.ID) })
	return channel.ID
}

func resetAlertSettings(t *testing.T) {
	t.Helper()
	reset := func() {
		storage.GetDb().Exec("DELETE FROM site_health_settings")
		_ = alerting.DeleteManagedRule(alerting.ManagedBySiteHealth)
	}
	reset()
	t.Cleanup(reset)
}

func Test_Health_WhenNotAdmin_ReturnsForbidden(t *testing.T) {
	router := createTestRouter()
	member := "Bearer " + users_testing.CreateTestUser(users_enums.UserRoleMember).Token

	test_utils.MakeGetRequest(t, router, "/api/v1/system/site-health", member, http.StatusForbidden)
	test_utils.MakePutRequest(t, router, "/api/v1/system/site-health/alerts", member,
		AlertSettingsRequest{Mode: AlertModeNone}, http.StatusForbidden)
}

func Test_Health_WhenAdmin_ListsChecksReplicasAndAlertChannels(t *testing.T) {
	resetAlertSettings(t)
	channel := createChannel(t, true)
	now := time.Now().UTC()
	r := newReporter("test-"+uuid.NewString()[:8], "worker", "1.3.1", logger.GetLogger())
	require.NoError(t, r.start(now))
	t.Cleanup(func() { _ = r.stop() })
	GetService().checked = time.Time{}

	var response Response
	test_utils.MakeGetRequestAndUnmarshal(t, createTestRouter(), "/api/v1/system/site-health",
		"Bearer "+users_testing.CreateTestUser(users_enums.UserRoleAdmin).Token, http.StatusOK, &response)

	require.NotEmpty(t, response.Checks)
	var reported *Replica
	for i := range response.Replicas {
		if response.Replicas[i].Instance == r.replica.Instance {
			reported = &response.Replicas[i]
		}
	}
	require.NotNil(t, reported)
	assert.Positive(t, reported.Stats.DiskTotalBytes)
	assert.Positive(t, reported.Stats.MemoryUsedBytes)
	require.NotNil(t, response.Alerts)
	assert.Equal(t, AlertModeAll, response.Alerts.Mode)
	offered := map[uuid.UUID]bool{}
	for _, choice := range response.Alerts.Channels {
		offered[choice.ID] = true
	}
	assert.True(t, offered[channel])
}

// A replica from before v1.3.9 reports no readsCompressed; once its reports stop, it's gone.
func Test_EveryReplicaReadsCompressed_WhileAnOlderOneReports_IsFalse(t *testing.T) {
	now := time.Now().UTC()
	r := newReporter("test-"+uuid.NewString()[:8], "api", "1.3.9", logger.GetLogger())
	require.NoError(t, r.start(now))
	t.Cleanup(func() { _ = r.stop() })
	require.NoError(t, storage.GetDb().Exec(
		"DELETE FROM system_replicas WHERE NOT COALESCE((stats->>'readsCompressed')::boolean, FALSE)").Error)
	able := func() bool {
		all, err := EveryReplicaReadsCompressed(t.Context())
		require.NoError(t, err)
		return all
	}
	require.True(t, able())

	old := Replica{Instance: "test-" + uuid.NewString()[:8], ServiceMode: "api", Version: "1.3.8", StartedAt: now,
		ReportedAt: now}
	require.NoError(t, storage.GetDb().Create(&old).Error)
	t.Cleanup(func() { _ = storage.GetDb().Delete(&old).Error })
	require.False(t, able())

	require.NoError(t, storage.GetDb().Model(&old).
		Update("reported_at", now.Add(-replicaMissingAfter-time.Second)).Error)
	require.True(t, able())
}

func Test_SaveAlertSettings_EachMode_SetsTheRulesChannels(t *testing.T) {
	resetAlertSettings(t)
	first, second, private := createChannel(t, true), createChannel(t, true), createChannel(t, false)
	router := createTestRouter()
	admin := "Bearer " + users_testing.CreateTestUser(users_enums.UserRoleAdmin).Token
	save := func(status int, request AlertSettingsRequest) {
		t.Helper()
		test_utils.MakePutRequest(t, router, "/api/v1/system/site-health/alerts", admin, request, status)
	}
	channels := func() []uuid.UUID {
		t.Helper()
		rule, err := alerting.ManagedRuleByKey(alerting.ManagedBySiteHealth)
		require.NoError(t, err)
		require.NotNil(t, rule)
		return rule.ChannelIDs
	}

	// On by default, to every channel open to all projects.
	require.NoError(t, GetService().SyncRule())
	assert.Subset(t, channels(), []uuid.UUID{first, second})
	assert.NotContains(t, channels(), private)

	// A channel added later joins at the next sync.
	added := createChannel(t, true)
	require.NoError(t, GetService().SyncRule())
	assert.Contains(t, channels(), added)

	save(http.StatusOK, AlertSettingsRequest{Mode: AlertModeCustom, ChannelIDs: []uuid.UUID{second}})
	assert.Equal(t, []uuid.UUID{second}, channels())

	save(http.StatusOK, AlertSettingsRequest{Mode: AlertModeNone})
	assert.Empty(t, channels())

	save(http.StatusBadRequest, AlertSettingsRequest{Mode: "sometimes"})
	save(http.StatusBadRequest, AlertSettingsRequest{Mode: AlertModeCustom, ChannelIDs: []uuid.UUID{private}})
	save(http.StatusBadRequest, AlertSettingsRequest{Mode: AlertModeCustom})
}

func Test_SyncRule_WhenAChannelRefusesHealthAlerts_LeavesItOut(t *testing.T) {
	resetAlertSettings(t)
	first, second := createChannel(t, true), createChannel(t, true)
	router := createTestRouter()
	admin := "Bearer " + users_testing.CreateTestUser(users_enums.UserRoleAdmin).Token
	setHealthAlerts := func(id uuid.UUID, on bool) {
		t.Helper()
		require.NoError(t, storage.GetDb().Model(&alerting.NotificationChannel{}).Where("id = ?", id).
			Update("health_alerts", on).Error)
		require.NoError(t, GetService().SyncRule())
	}
	channels := func() []uuid.UUID {
		t.Helper()
		rule, err := alerting.ManagedRuleByKey(alerting.ManagedBySiteHealth)
		require.NoError(t, err)
		require.NotNil(t, rule)
		return rule.ChannelIDs
	}

	setHealthAlerts(first, false)
	assert.NotContains(t, channels(), first)
	assert.Contains(t, channels(), second)

	test_utils.MakePutRequest(t, router, "/api/v1/system/site-health/alerts", admin,
		AlertSettingsRequest{Mode: AlertModeCustom, ChannelIDs: []uuid.UUID{first}}, http.StatusBadRequest)

	// One chosen earlier stops too, and returns with the checkbox.
	test_utils.MakePutRequest(t, router, "/api/v1/system/site-health/alerts", admin,
		AlertSettingsRequest{Mode: AlertModeCustom, ChannelIDs: []uuid.UUID{second}}, http.StatusOK)
	setHealthAlerts(second, false)
	assert.Empty(t, channels())
	setHealthAlerts(second, true)
	assert.Equal(t, []uuid.UUID{second}, channels())
}

func Test_EvaluateRule_WhenACheckIsQuiet_StaysBelowTheThreshold(t *testing.T) {
	service := &Service{checked: time.Now().UTC(), checks: []Check{
		{Title: "Valkey", Status: StatusWarning, Quiet: true},
		{Title: "Ingest", Status: StatusCritical},
	}}

	samples, err := service.EvaluateRule(context.Background(), nil, service.checked)

	require.NoError(t, err)
	require.Len(t, samples, 2)
	assert.Zero(t, samples[0].Value)
	assert.InDelta(t, 2, samples[1].Value, 0)
}

func Test_EvaluateRule_GivesASeriesPerCheckWithItsSeverityAsANote(t *testing.T) {
	samples, err := GetService().EvaluateRule(context.Background(), nil, time.Now().UTC())
	require.NoError(t, err)
	require.NotEmpty(t, samples)
	for _, sample := range samples {
		assert.NotEmpty(t, sample.Labels["check"])
		assert.NotContains(t, sample.Labels, "severity", "a changed severity must not make a new alert")
		assert.NotEmpty(t, sample.Notes["severity"])
		assert.NotEmpty(t, sample.Notes["detail"])
	}
}

// A replica removes its report as it shuts down, so one still there was killed.
func Test_Reporter_AfterAnUncleanStop_CountsACrash(t *testing.T) {
	instance := "test-" + uuid.NewString()[:8]
	now := time.Now().UTC().Truncate(time.Microsecond)
	run := func(at time.Time) *Reporter {
		t.Helper()
		r := newReporter(instance, "worker", "1.3.1", logger.GetLogger())
		require.NoError(t, r.start(at))
		return r
	}

	assert.Empty(t, run(now).replica.Crashes)
	restarted := run(now.Add(time.Minute))
	require.Len(t, restarted.replica.Crashes, 1)
	assert.True(t, restarted.replica.Crashes[0].Equal(now))

	require.NoError(t, restarted.stop())
	require.NoError(t, restarted.report(now.Add(2*time.Minute)), "a report after the stop is dropped")
	clean := run(now.Add(3 * time.Minute))
	assert.Empty(t, clean.replica.Crashes)
	require.NoError(t, clean.stop())
}

func Test_Reporter_RecentCounters_CoverOnlyTheWindow(t *testing.T) {
	r := newReporter("unused", "worker", "1.3.1", logger.GetLogger())
	start := time.Now().UTC()
	r.replica.StartedAt = start.Add(-time.Hour)
	first := readCounters()
	r.readings = []reading{
		{at: start.Add(-2 * counterWindow), counters: first.minus(Counters{Queries: 100})},
		{at: start.Add(-counterWindow), counters: first.minus(Counters{Queries: 7})},
	}

	stats := r.measure(start)

	assert.InDelta(t, 7, stats.Recent.Queries, 0.001)
}

func Test_Reporter_FailedMinutes_KeepsEachFailingMinuteOfTheWindow(t *testing.T) {
	r := newReporter("unused", "worker", "1.3.3", logger.GetLogger())
	start := time.Date(2026, 12, 15, 10, 0, 0, 0, time.UTC)
	minute := start.Unix() / 60
	failed := Counters{ValkeyUnreachable: 1}

	assert.Equal(t, []int64{minute}, r.failedMinutes(start, failed)[failureValkey])
	assert.Equal(t, []int64{minute}, r.failedMinutes(start.Add(30*time.Second), failed)[failureValkey])
	assert.Equal(t, []int64{minute}, r.failedMinutes(start.Add(45*time.Second), Counters{})[failureValkey])
	assert.Equal(t, []int64{minute, minute + 4}, r.failedMinutes(start.Add(4*time.Minute), failed)[failureValkey])
	assert.Equal(t, []int64{minute + 4}, r.failedMinutes(start.Add(counterWindow), Counters{})[failureValkey])
	assert.Empty(t, r.failedMinutes(start.Add(time.Hour), Counters{}))
}

func Test_ClientIPWarning_WhenAReplicaSawAnUntrustedProxy_SaysWhatToSet(t *testing.T) {
	now := time.Now().UTC()
	replica := Replica{Instance: "test-" + uuid.NewString()[:8], ServiceMode: "api", StartedAt: now, ReportedAt: now}
	replica.Stats.Recent.UntrustedForwarded = 7
	require.NoError(t, storage.GetDb().Create(&replica).Error)
	remove := func() {
		require.NoError(t, storage.GetDb().Where("instance = ?", replica.Instance).Delete(&Replica{}).Error)
	}
	t.Cleanup(remove)

	warning, err := GetService().ClientIPWarning(t.Context())

	require.NoError(t, err)
	assert.Contains(t, warning, "TRUSTED_PROXIES")
	assert.Contains(t, warning, "in the last 10 minutes")

	remove()
	warning, err = GetService().ClientIPWarning(t.Context())
	require.NoError(t, err)
	assert.Empty(t, warning)
}
