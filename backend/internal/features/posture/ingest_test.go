package posture

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"obzly/internal/features/alerting"
	"obzly/internal/features/api_keys"
	"obzly/internal/storage"
	"obzly/internal/synthetics/spec"
	test_utils "obzly/internal/util/testing"
)

const (
	rootUser   = "arn:aws:iam::111122223333:root"
	hubAccount = "AWS::::Account:111122223333"
	bucketB    = "arn:aws:s3:::contoso-us-logs"
)

func Test_TurningOnSecurityHub_ResolvesFixedAccountWideFindings_AndKeepsTheRest(t *testing.T) {
	f := newFixture(t, "Posture switch to native")
	f.send(t, f.batch(testNow.Add(-100*time.Hour),
		[]spec.PostureRun{globalBaselineRun([]string{"IAM.4"}, []string{"IAM.9", "IAM.15", "S3.8", "S3.9"})},
		baselineFinding("IAM.9", rootUser), baselineFinding("IAM.15", rootUser), baselineFinding("S3.8", bucketA),
		baselineFinding("S3.8", bucketB), baselineFinding("S3.9", bucketB)))
	require.Equal(t, 5, f.summary(t).Open["high"])

	// Security Hub in eu-west-1: IAM.9 and bucketA's S3.8 are fixed; S3.9 is off there and
	// bucketB's region has no Security Hub, so the baseline reads those again.
	rest := globalBaselineRun(nil, []string{"S3.8", "S3.9"})
	rest.KnownOnly = true
	global := nativeRun(spec.GlobalRegion, []string{"IAM.9"}, []string{"IAM.15"})
	account := finding("IAM.15", hubAccount, spec.SeverityHigh)
	f.send(t, f.batch(testNow.Add(-2*time.Hour),
		[]spec.PostureRun{nativeRun("eu-west-1", []string{"IAM.9", "S3.8"}, []string{"IAM.15"}), global, rest},
		account, baselineFinding("S3.8", bucketB), baselineFinding("S3.9", bucketB),
		baselineFinding("S3.9", "arn:aws:s3:::contoso-never-checked")))

	open := f.open(t)
	assert.Equal(t, map[string]string{"IAM.15|" + rootUser: "native", "S3.8|" + bucketB: "baseline",
		"S3.9|" + bucketB: "baseline"}, open, "fixed ones resolved, none new from the baseline's second look")
	assert.Equal(t, []string{EventOpened}, kinds(f.detail(t, f.find(t, "IAM.15").ID).Events),
		"the account's finding keeps its row when Security Hub names the account differently")
	fsbp := score(f.summary(t), "aws-fsbp")
	assert.Equal(t, 4, fsbp.Evaluated)
	assert.Equal(t, 3, fsbp.Failed)

	fixed := globalBaselineRun([]string{"S3.8", "S3.9"}, nil)
	fixed.KnownOnly = true
	f.send(t, f.batch(testNow.Add(-time.Hour), []spec.PostureRun{
		nativeRun("eu-west-1", []string{"IAM.9", "IAM.15", "S3.8"}, nil),
		nativeRun(spec.GlobalRegion, []string{"IAM.9", "IAM.15"}, nil), fixed,
	}))
	assert.Empty(t, f.open(t))
	assert.Equal(t, 100.0, score(f.summary(t), "aws-fsbp").Percent)
}

func Test_ABaselineLookNextToSecurityHub_StoresNothingWhereNothingWasOpen(t *testing.T) {
	f := newFixture(t, "Posture known only")
	rest := globalBaselineRun([]string{"IAM.4"}, []string{"S3.9"})
	rest.KnownOnly = true

	f.send(t, f.batch(testNow, []spec.PostureRun{nativeRun("eu-west-1", []string{"S3.8"}, nil), rest},
		baselineFinding("S3.9", bucketB)))

	assert.Empty(t, f.open(t), "no flood of findings after the upgrade")
	assert.Equal(t, 1, score(f.summary(t), "aws-fsbp").Evaluated, "nor a different score")
}

func Test_OldAccountWideBaselineRuns_AreDropped_OnceSecurityHubCoversTheAccount(t *testing.T) {
	f := newFixture(t, "Posture superseded runs")
	f.send(t, f.batch(testNow.Add(-100*time.Hour),
		[]spec.PostureRun{globalBaselineRun(nil, []string{"S3.9"})}, baselineFinding("S3.9", bucketA)))

	f.send(t, f.batch(testNow, []spec.PostureRun{nativeRun("eu-west-1", []string{"S3.8"}, nil)}))

	assert.Equal(t, StatusOpen, f.find(t, "S3.9").Status, "not read again: kept")
	assert.Equal(t, 1, score(f.summary(t), "aws-fsbp").Evaluated)
}

func Test_ControlsReadInPart_AndFailedScopes_ResolveNothing(t *testing.T) {
	f := newFixture(t, "Posture partial controls")
	f.send(t, f.batch(testNow.Add(-2*time.Hour),
		[]spec.PostureRun{globalBaselineRun(nil, []string{"IAM.9", "S3.8"})},
		baselineFinding("IAM.9", rootUser), baselineFinding("S3.8", bucketA)))

	denied := globalBaselineRun([]string{"IAM.9"}, nil)
	denied.Result, denied.Reason = spec.PostureRunNeedsPermission, "s3:ListAllMyBuckets denied"
	f.send(t, f.batch(testNow.Add(-90*time.Minute), []spec.PostureRun{denied}))
	assert.Len(t, f.open(t), 2)

	part := globalBaselineRun([]string{"IAM.9", "S3.8"}, nil)
	part.Partial = []string{"S3.8", "S3.9"}
	f.send(t, f.batch(testNow.Add(-time.Hour), []spec.PostureRun{part}))
	assert.Equal(t, map[string]string{"S3.8|" + bucketA: "baseline"}, f.open(t))
}

func Test_FindingsOfAccountsTheConnectionNeverReads_ResolveOnceTheProbeStopsSendingThem(t *testing.T) {
	f := newFixture(t, "Posture administrator account")
	member := finding("EC2.8", instance, spec.SeverityHigh)
	member.Account = "444455556666"
	runs := []spec.PostureRun{nativeRun("eu-west-1", nil, []string{"S3.8"}),
		nativeRun("eu-central-1", []string{"S3.8"}, nil)}
	elsewhere := finding("RDS.2", "arn:aws:rds:eu-central-1:111122223333:db:orders", spec.SeverityHigh)
	elsewhere.Region = "eu-central-1"
	f.send(t, f.batch(testNow.Add(-3*time.Hour), runs, finding("S3.8", bucketA, spec.SeverityHigh), member, elsewhere))
	f.send(t, f.batch(testNow.Add(-2*time.Hour), runs, finding("S3.8", bucketA, spec.SeverityHigh), member, elsewhere))
	require.Len(t, f.open(t), 3, "a probe of the previous version still sends the member's")

	denied := nativeRun("eu-west-1", nil, nil)
	denied.Result = spec.PostureRunNeedsPermission
	f.send(t, f.batch(testNow.Add(-90*time.Minute), []spec.PostureRun{denied}))
	require.Len(t, f.open(t), 3)

	f.send(t, f.batch(testNow.Add(-time.Hour), runs[:1], finding("S3.8", bucketA, spec.SeverityHigh)))

	assert.Equal(t, map[string]string{"S3.8|" + bucketA: "native",
		"RDS.2|arn:aws:rds:eu-central-1:111122223333:db:orders": "native"}, f.open(t),
		"a region read before but not now is no proof")
	events := f.detail(t, f.find(t, "EC2.8").ID).Events
	assert.Equal(t, []string{EventResolved, EventOpened}, kinds(events))
	assert.Contains(t, events[0].Note, "doesn't read that account")
}

func Test_SuppressionsInSecurityHub_AreFollowed_AndUsersOwnAreNot(t *testing.T) {
	f := newFixture(t, "Posture native suppression")
	runs := []spec.PostureRun{nativeRun("eu-west-1", nil, []string{"S3.8"})}
	hidden := finding("EC2.8", instance, spec.SeverityHigh)
	hidden.Suppressed = true
	f.send(t, f.batch(testNow.Add(-time.Hour), runs, finding("S3.8", bucketA, spec.SeverityHigh), hidden))
	rule := &alerting.AlertRule{ProjectID: f.project, Source: alerting.SourceCloudPosture,
		Query: alerting.RuleQuery{MinSeverity: spec.SeverityLow}}
	samples, err := f.service.EvaluateRule(context.Background(), rule, testNow)
	require.NoError(t, err)
	require.Len(t, samples, 1, "one suppressed from the start never alerts")
	assert.Equal(t, "S3.8", samples[0].Labels["control"])
	assert.Equal(t, 1, f.summary(t).Suppressed)

	f.patch(t, "/api/v1/posture/findings/"+f.find(t, "S3.8").ID.String(), f.auth,
		FindingUpdate{Suppressed: true, Reason: "Public website"}, http.StatusOK)
	hidden.Suppressed = false
	f.send(t, f.batch(testNow.Add(-30*time.Minute), runs, finding("S3.8", bucketA, spec.SeverityHigh), hidden))
	assert.True(t, f.find(t, "S3.8").Suppressed, "the user's own stays")
	assert.False(t, f.find(t, "EC2.8").Suppressed, "lifted in Security Hub")

	hidden.Suppressed = true
	perStandard := hidden
	perStandard.Suppressed = false
	f.send(t, f.batch(testNow.Add(-20*time.Minute), runs, finding("S3.8", bucketA, spec.SeverityHigh), hidden,
		perStandard))
	assert.False(t, f.find(t, "EC2.8").Suppressed, "suppressed under one standard only")
	f.send(t, f.batch(testNow.Add(-10*time.Minute), runs, finding("S3.8", bucketA, spec.SeverityHigh), hidden))
	detail := f.detail(t, f.find(t, "EC2.8").ID)
	assert.True(t, detail.Suppressed)
	assert.Equal(t, "Suppressed in Security Hub", detail.SuppressReason)
	assert.Equal(t, []string{EventSuppressed, EventUnsuppressed, EventSuppressed, EventOpened}, kinds(detail.Events))
}

func Test_OneFindingWithoutAResource_IsLeftOut_AndTheRefreshStillApplies(t *testing.T) {
	f := newFixture(t, "Posture invalid finding")
	onPremises := finding("a1", "", spec.SeverityHigh)

	answer := f.post(t, f.apiKey, f.batch(testNow, []spec.PostureRun{nativeRun("eu-west-1", nil, []string{"S3.8"})},
		onPremises, finding("S3.8", bucketA, spec.SeverityHigh)), http.StatusOK)

	assert.Equal(t, true, answer["applied"])
	assert.EqualValues(t, 1, answer["skipped"])
	assert.Equal(t, map[string]string{"S3.8|" + bucketA: "native"}, f.open(t))
}

// With several connections a control counts once in the score, so it must in its trend.
func Test_ScoreTrends_CountAControlOnce_LikeTheScore(t *testing.T) {
	f := newFixture(t, "Posture trend equals score")
	send := func(at time.Time, connection uuid.UUID, passed, failed []string) {
		batch := f.batch(at, []spec.PostureRun{nativeRun("eu-west-1", passed, failed)})
		for _, control := range failed {
			batch.Findings = append(batch.Findings, finding(control, bucketA, spec.SeverityHigh))
		}
		batch.ConnectionID = connection.String()
		f.send(t, batch)
	}
	first, second := uuid.New(), uuid.New()
	send(testNow.AddDate(0, 0, -3), first, []string{"S3.1", "S3.2", "S3.3"}, []string{"S3.8"})
	send(testNow.AddDate(0, 0, -2), second, []string{"S3.1", "S3.2", "S3.8"}, []string{"S3.3"})

	summary := score(f.summary(t), "aws-fsbp")
	assert.Equal(t, 50.0, summary.Percent)
	require.Len(t, summary.Trend, 3, "a point per day with a refresh, and today's")
	assert.Equal(t, []ScorePoint{{"2026-11-07", 75, 3, 4}, {"2026-11-08", 50, 2, 4}, {"2026-11-10", 50, 2, 4}},
		summary.Trend)

	var trends TrendsResponse
	test_utils.MakePostRequestAndUnmarshal(t, f.router, "/api/v1/posture/trends", f.auth,
		TrendsRequest{From: "2026-11-06", To: "2026-11-10", Granularity: "daily"}, http.StatusOK, &trends)
	var percents []float64
	for _, period := range trends.Periods {
		percents = append(percents, period.Scores["aws-fsbp"])
	}
	assert.Equal(t, []float64{0, 75, 50, 50, 50}, percents)
	assert.Equal(t, ScoreCount{2, 4}, trends.Periods[4].ScoreCounts["aws-fsbp"])

	// A pod of the previous version writes counts without the controls.
	require.NoError(t, storage.GetDb().Exec(`UPDATE posture_scores_daily SET passed = 2, failed = 2
		WHERE connection_id = ? AND day = '2026-11-08'`, second).Error)
	assert.Equal(t, ScorePoint{"2026-11-08", 62.5, 5, 8}, score(f.summary(t), "aws-fsbp").Trend[1], "added up")
}

func (f *fixture) open(t *testing.T) map[string]string {
	t.Helper()
	var listed FindingsResponse
	test_utils.MakePostRequestAndUnmarshal(t, f.router, "/api/v1/posture/findings", f.auth,
		FindingsRequest{Filters: Filters{Status: "open"}}, http.StatusOK, &listed)
	open := map[string]string{}
	for _, finding := range listed.Findings {
		open[finding.Control+"|"+finding.ResourceKey] = finding.Source
	}
	return open
}

func globalBaselineRun(passed, failed []string) spec.PostureRun {
	run := nativeRun(spec.GlobalRegion, passed, failed)
	run.Source = spec.PostureSourceBaseline
	return run
}

func baselineFinding(control, resource string) spec.PostureFinding {
	found := finding(control, resource, spec.SeverityHigh)
	found.Source, found.Region = spec.PostureSourceBaseline, spec.GlobalRegion
	return found
}

func Test_PostureBatch_AccountOrRegionTheConnectionLost_ClosesItsFindings_AndNothingElse(t *testing.T) {
	f := newFixture(t, "Posture lost region")
	elsewhere := finding("EC2.8", instance, spec.SeverityHigh)
	elsewhere.Region = "us-east-1"
	member := finding("IAM.4", "arn:aws:iam::210987654321:root", spec.SeverityCritical)
	member.Account = "210987654321"
	memberRun := nativeRun("eu-west-1", nil, []string{"IAM.4"})
	memberRun.Account = "210987654321"
	f.send(t, f.batch(testNow.Add(-24*time.Hour), []spec.PostureRun{
		nativeRun("eu-west-1", nil, []string{"S3.8"}), nativeRun("us-east-1", nil, []string{"EC2.8"}), memberRun,
	}, finding("S3.8", bucketA, spec.SeverityHigh), elsewhere, member))

	unread := f.batch(testNow.Add(-12*time.Hour), []spec.PostureRun{{Account: "111122223333", Region: "eu-west-1",
		Standard: "aws-fsbp", Source: spec.PostureSourceNative, Result: spec.PostureRunError, Reason: "timed out"}})
	f.send(t, unread)
	assert.Equal(t, map[string]int{"high": 2, "critical": 1}, f.summary(t).Open, "a failed read closes nothing")

	unread.BatchID, unread.ScannedAt = uuid.NewString(), testNow.Add(-time.Hour)
	unread.Accounts = []spec.CloudAccount{{ID: "111122223333", Regions: []string{"eu-west-1"}}}
	f.send(t, unread)

	assert.Equal(t, StatusOpen, f.find(t, "S3.8").Status, "still covered, only not read")
	for _, control := range []string{"EC2.8", "IAM.4"} {
		detail := f.detail(t, f.find(t, control).ID)
		assert.Equal(t, StatusResolved, detail.Status)
		assert.Equal(t, goneScopeNote, detail.Events[0].Note)
	}
	var coverage []CoverageRow
	test_utils.MakeGetRequestAndUnmarshal(t, f.router, "/api/v1/posture/coverage", f.auth, http.StatusOK, &coverage)
	assert.Len(t, coverage, 1)
}

func Test_PostureBatch_RetiredConnection_ClosesItsFindingsOnce_AndLeavesTheScores(t *testing.T) {
	f := newFixture(t, "Posture retired")
	f.send(t, f.batch(testNow.Add(-24*time.Hour),
		[]spec.PostureRun{nativeRun("eu-west-1", []string{"S3.9"}, []string{"S3.8"})},
		finding("S3.8", bucketA, spec.SeverityHigh)))
	kept := *f
	kept.connection = uuid.New()
	kept.send(
		t,
		kept.batch(testNow.Add(-24*time.Hour), []spec.PostureRun{nativeRun("eu-west-1", nil, []string{"IAM.9"})},
			finding("IAM.9", "arn:aws:iam::111122223333:root", spec.SeverityCritical)),
	)

	for range 2 {
		retired := f.batch(testNow, nil)
		retired.Retired = true
		f.send(t, retired)
	}

	detail := f.detail(t, f.find(t, "S3.8").ID)
	assert.Equal(t, StatusResolved, detail.Status)
	assert.Equal(t, []string{EventResolved, EventOpened}, kinds(detail.Events), "told twice, closed once")
	assert.Equal(t, goneConnection, detail.Events[0].Note)
	summary := f.summary(t)
	assert.Equal(t, map[string]int{"critical": 1}, summary.Open)
	assert.Equal(t, 1, score(summary, "aws-fsbp").Evaluated, "only the other connection's control")
	assert.Equal(t, map[string]float64{"aws-fsbp": 0}, f.trends(t).Periods[1].Scores,
		"Trends stops carrying the control the retired one passed")
	f.service.now = func() time.Time { return testNow.Add(48 * time.Hour) }
	assert.Equal(t, map[string]float64{"aws-fsbp": 0}, f.trends(t).Periods[1].Scores, "also once that day is history")
}

func Test_PostureScores_LeaveOutAConnectionNotReadFor30Days_ButKeepItsFindings(t *testing.T) {
	f := newFixture(t, "Posture forgotten")
	f.send(t, f.batch(testNow.Add(-31*24*time.Hour), []spec.PostureRun{nativeRun("eu-west-1", nil, []string{"S3.8"})},
		finding("S3.8", bucketA, spec.SeverityHigh)))

	summary := f.summary(t)
	assert.Empty(t, summary.Standards)
	assert.Empty(t, summary.Open)
	assert.Equal(t, 1, summary.NotRead)
	assert.Equal(t, StatusOpen, f.find(t, "S3.8").Status, "not read isn't fixed")
	assert.Empty(t, f.trends(t).Periods[1].Scores)

	f.send(t, f.batch(testNow, []spec.PostureRun{nativeRun("eu-west-1", nil, []string{"S3.8"})},
		finding("S3.8", bucketA, spec.SeverityHigh)))
	summary = f.summary(t)
	assert.Equal(t, map[string]int{"high": 1}, summary.Open)
	assert.Zero(t, summary.NotRead)
	assert.Equal(t, 1, score(summary, "aws-fsbp").Evaluated)
}

func (f *fixture) trends(t *testing.T) TrendsResponse {
	t.Helper()
	var trends TrendsResponse
	test_utils.MakePostRequestAndUnmarshal(t, f.router, "/api/v1/posture/trends", f.auth,
		TrendsRequest{From: "2026-11-09", To: "2026-11-10", Granularity: "daily"}, http.StatusOK, &trends)
	require.Len(t, trends.Periods, 2)
	return trends
}

func Test_BaselineRecheck_AsTheProbeSendsIt_IsUnknownToOlderSites(t *testing.T) {
	f := newFixture(t, "Posture recheck wire")
	f.send(t, f.batch(testNow.Add(-2*time.Hour), []spec.PostureRun{globalBaselineRun(nil, []string{"S3.8", "S3.9"})},
		baselineFinding("S3.8", bucketA), baselineFinding("S3.9", bucketB)))
	rest := globalBaselineRun([]string{"S3.8"}, []string{"S3.9"})
	rest.KnownOnly = true
	batch := f.batch(testNow.Add(-time.Hour), []spec.PostureRun{nativeRun("eu-west-1", nil, []string{"EC2.8"}), rest},
		finding("EC2.8", instance, spec.SeverityHigh), baselineFinding("S3.9", bucketB)).ForWire()

	require.Len(t, batch.Runs, 1, "a Site before v1.3.11 would open every finding of the other")
	require.Len(t, batch.Findings, 1)
	require.Len(t, batch.Recheck.Runs, 1)
	batch.Recheck.Findings = append(batch.Recheck.Findings, spec.PostureFinding{Control: "S3.9"})
	answer := f.post(t, f.apiKey, batch, http.StatusOK)

	assert.EqualValues(t, 1, answer["skipped"])
	assert.Equal(t, map[string]string{"EC2.8|" + instance: "native", "S3.9|" + bucketB: "baseline"}, f.open(t))

	batch.BatchID, batch.Recheck = uuid.NewString(), &spec.PostureRecheck{Runs: []spec.PostureRun{{Account: "1"}}}
	f.post(t, f.apiKey, batch, http.StatusBadRequest)
}

func Test_BaselineRecheck_CountsInTheChunkLimit_AndInTheStagedSize(t *testing.T) {
	f := newFixture(t, "Posture recheck size")
	batch := f.batch(testNow.Add(-time.Hour), []spec.PostureRun{nativeRun("eu-west-1", nil, nil)})
	batch.Total = 2
	batch.Recheck = &spec.PostureRecheck{Findings: make([]spec.PostureFinding, maxChunkFindings+1)}
	for i := range batch.Recheck.Findings {
		batch.Recheck.Findings[i] = baselineFinding("S3.8", bucketA)
	}
	f.post(t, f.apiKey, batch, http.StatusBadRequest)

	batch.Recheck.Findings = batch.Recheck.Findings[:100]
	f.post(t, f.apiKey, batch, http.StatusOK)
	var size int
	require.NoError(t, storage.GetDb().Raw(`SELECT raw_bytes FROM posture_batches WHERE batch_id = ?`, batch.BatchID).
		Scan(&size).Error)
	require.GreaterOrEqual(t, size, 101*512)
}

// "{}" and "" are 3 bytes of JSON and take many times that in memory.
func Test_PostureChunk_EmptyControlsAndStandards_CountInTheStagedSize(t *testing.T) {
	f := newFixture(t, "Posture tiny entries")
	many := finding("S3.8", bucketA, spec.SeverityHigh)
	many.Standards = make([]spec.StandardRef, 100_000)
	batch := f.batch(testNow.Add(-time.Hour), []spec.PostureRun{nativeRun("eu-west-1", make([]string, 100_000), nil)}, many)
	batch.Total = 2
	f.post(t, f.apiKey, batch, http.StatusOK)

	var size int
	require.NoError(t, storage.GetDb().Raw(`SELECT raw_bytes FROM posture_batches WHERE batch_id = ?`, batch.BatchID).
		Scan(&size).Error)
	require.GreaterOrEqual(t, size, 200_000*64)
}

func Test_LastPostureRead_IsTheNewestRefreshOfTheConnection_UntilItStopsReadingPosture(t *testing.T) {
	f, other := newFixture(t, "Posture last read"), newFixture(t, "Posture last read other")
	lastRead := func(f *fixture, connection, apiKey string, status int) string {
		t.Helper()
		request := httptest.NewRequest(http.MethodGet, "/v1/cloud/posture?connection="+connection, nil)
		request.Header.Set("X-API-Key", apiKey)
		recorder := httptest.NewRecorder()
		f.router.ServeHTTP(recorder, request)
		require.Equal(t, status, recorder.Code, recorder.Body.String())
		return recorder.Body.String()
	}
	connection := f.connection.String()
	never := `{"connectionId":"` + connection + `"}`
	assert.JSONEq(t, never, lastRead(f, connection, f.apiKey, http.StatusOK))

	f.send(t, f.batch(testNow.Add(-5*time.Hour), []spec.PostureRun{nativeRun("eu-west-1", nil, nil)}))
	f.send(t, f.batch(testNow.Add(-2*time.Hour), []spec.PostureRun{nativeRun("us-east-1", nil, nil)}))

	assert.JSONEq(t, `{"connectionId":"`+connection+`","scannedAt":"2026-11-10T10:00:00Z"}`,
		lastRead(f, connection, f.apiKey, http.StatusOK))
	assert.JSONEq(t, never, lastRead(f, connection, other.apiKey, http.StatusOK), "of another project")
	lastRead(f, connection, "not-a-key", http.StatusUnauthorized)
	ingestOnly := api_keys.CreateTestApiKey("collector", f.project, f.user.Token, f.router)
	lastRead(f, connection, ingestOnly.Token, http.StatusForbidden)
	lastRead(f, "x", f.apiKey, http.StatusBadRequest)

	retired := f.batch(testNow, nil)
	retired.Retired = true
	f.send(t, retired)
	assert.JSONEq(t, never, lastRead(f, connection, f.apiKey, http.StatusOK))
}

func Test_BaselineRecheck_LeavesSecurityHubsOwnFindingsToSecurityHub(t *testing.T) {
	f := newFixture(t, "Posture recheck native")
	runs := []spec.PostureRun{nativeRun("eu-west-1", nil, []string{"S3.8", "S3.9"})}
	hidden := finding("S3.8", bucketA, spec.SeverityHigh)
	hidden.Suppressed = true
	f.send(t, f.batch(testNow.Add(-3*time.Hour), runs, hidden, finding("S3.9", bucketA, spec.SeverityHigh)))

	// S3.9 is turned off in Security Hub, and the baseline finds the same for both.
	rest := globalBaselineRun(nil, []string{"S3.8", "S3.9"})
	rest.KnownOnly = true
	f.send(t, f.batch(testNow.Add(-2*time.Hour), []spec.PostureRun{nativeRun("eu-west-1", nil, []string{"S3.8"}), rest},
		hidden, baselineFinding("S3.8", bucketA), baselineFinding("S3.9", bucketA)))

	assert.True(t, f.find(t, "S3.8").Suppressed, "suppressed in Security Hub, whatever the baseline finds")
	assert.Equal(t, StatusResolved, f.find(t, "S3.9").Status, "its control is off")
}

func Test_OldBaselineRuns_OfARegionOrSubscription_AreDropped_OnceTheNativeServiceCoversIt(t *testing.T) {
	for _, region := range []string{"eu-west-1", spec.GlobalRegion} {
		f := newFixture(t, "Posture superseded region")
		send := func(at time.Time, provider string, run spec.PostureRun) {
			batch := f.batch(at, []spec.PostureRun{run})
			batch.Provider = provider
			f.send(t, batch)
		}
		provider := spec.ProviderAWS
		if region == spec.GlobalRegion {
			provider = spec.ProviderAzure
		}
		old, elsewhere := nativeRun(region, []string{"EC2.13"}, nil), nativeRun("us-east-1", []string{"EC2.14"}, nil)
		old.Source, elsewhere.Source = spec.PostureSourceBaseline, spec.PostureSourceBaseline
		send(testNow.Add(-100*time.Hour), provider, old)
		send(testNow.Add(-100*time.Hour), provider, elsewhere)

		send(testNow, provider, nativeRun(region, []string{"EC2.8"}, nil))

		assert.Equal(t, 2, score(f.summary(t), "aws-fsbp").Evaluated, "%s: EC2.8, and EC2.14 elsewhere", region)
	}
}

func Test_PostureScores_LeaveOutAnAccountNotReadFor30Days_OfAConnectionThatIs(t *testing.T) {
	f := newFixture(t, "Posture account left")
	left := nativeRun("eu-west-1", nil, []string{"RDS.2"})
	left.Account = "444455556666"
	gone := finding("RDS.2", database, spec.SeverityCritical)
	gone.Account = left.Account
	f.send(t, f.batch(testNow.AddDate(0, 0, -31),
		[]spec.PostureRun{nativeRun("eu-west-1", nil, []string{"S3.8"}), left},
		finding("S3.8", bucketA, spec.SeverityHigh), gone))
	// A member account's finding, as a probe before v1.3.11 sends it for an administrator account.
	member := finding("S3.9", bucketB, spec.SeverityHigh)
	member.Account = "777788889999"

	f.send(t, f.batch(testNow, []spec.PostureRun{nativeRun("eu-west-1", []string{"RDS.2", "IAM.4"},
		[]string{"S3.8", "S3.9"})}, finding("S3.8", bucketA, spec.SeverityHigh), member))

	summary := f.summary(t)
	assert.Equal(t, map[string]int{"high": 2}, summary.Open)
	assert.Equal(t, 1, summary.NotRead)
	assert.Equal(t, StatusOpen, f.find(t, "RDS.2").Status, "not read isn't fixed")
	assert.Equal(t, 50.0, score(summary, "aws-fsbp").Percent, "RDS.2 passes where it is read")
	assert.Equal(t, 50.0, simulated(f.actions(t), "aws-fsbp").Current, "the Actions tab says the same")
}

func Test_PostureTrends_AConnectionMovedBetweenProjects_CountsWhereItIs(t *testing.T) {
	f := newFixture(t, "Posture moved from")
	to := newFixture(t, "Posture moved to")
	to.connection = f.connection
	runs := []spec.PostureRun{nativeRun("eu-west-1", []string{"S3.8"}, nil)}
	f.send(t, f.batch(testNow.AddDate(0, 0, -3), runs))
	to.send(t, to.batch(testNow.AddDate(0, 0, -2), runs))
	f.service.now = func() time.Time { return testNow.AddDate(0, 0, -1) }
	retired := f.batch(testNow.AddDate(0, 0, -1), nil)
	retired.Retired = true
	f.send(t, retired)

	trends, err := to.service.Trends(context.Background(), []uuid.UUID{f.project, to.project},
		TrendsRequest{From: "2026-11-07", To: "2026-11-10", Granularity: "daily"})

	require.NoError(t, err)
	for _, period := range trends.Periods {
		assert.Equal(t, map[string]float64{"aws-fsbp": 100}, period.Scores, period.Key)
	}
}
