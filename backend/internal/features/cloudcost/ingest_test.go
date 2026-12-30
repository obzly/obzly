package cloudcost

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	projects_models "obzly/internal/features/projects/models"
	projects_testing "obzly/internal/features/projects/testing"
	users_enums "obzly/internal/features/users/enums"
	users_models "obzly/internal/features/users/models"
	users_testing "obzly/internal/features/users/testing"
	"obzly/internal/storage"
	"obzly/internal/synthetics/spec"
)

func Test_ReceiveCost_AChunkSentAgainAfterItsBatch_IsKnown(t *testing.T) {
	f := newFixture(t, "Cost resend")
	connection := uuid.New()
	first := batch(connection, spec.CostSourceAPI, "2026-11-07", "2026-11-08",
		row("2026-11-07", "111111111111", "Amazon S3", "us-east-1", "USD", 1_000_000, 1_000_000))
	last := first
	first.Total, last.Total, last.Seq = 2, 2, 2
	last.Rows = []spec.CostRow{row("2026-11-08", "111111111111", "Amazon S3", "us-east-1", "USD", 2_000_000, 2_000_000)}

	assert.Equal(t, false, f.send(t, f.apiKey, first, http.StatusOK)["applied"])
	assert.Equal(t, true, f.send(t, f.apiKey, last, http.StatusOK)["applied"])
	assert.Equal(t, true, f.send(t, f.apiKey, last, http.StatusOK)["applied"], "the answer got lost on the way")

	assert.InDelta(t, 3.0, f.november(t), 1e-9)
	assert.Zero(t, f.count(t, "cloud_cost_batches"))
}

func Test_ReceiveCost_FinishesABatchAnOlderVersionStarted(t *testing.T) {
	f := newFixture(t, "Cost rollout")
	first := batch(uuid.New(), spec.CostSourceExport, "2026-11-01", "2026-11-08",
		row("2026-11-07", "111111111111", "Amazon S3", "us-east-1", "USD", 1_000_000, 1_000_000))
	last := first
	first.Total, last.Total, last.Seq = 2, 2, 2
	payload, err := json.Marshal(first)
	require.NoError(t, err)
	require.NoError(t, storage.GetDb().Exec(`INSERT INTO cloud_cost_batches (batch_id, seq, project_id, total, payload)
		VALUES (?, 1, ?, 2, ?)`, first.BatchID, f.project, string(payload)).Error)

	assert.Equal(t, true, f.send(t, f.apiKey, last, http.StatusOK)["applied"])
	assert.InDelta(t, 2.0, f.november(t), 1e-9)
}

func Test_ReceiveCost_LongNamesInAnyScript_AreCutBetweenCharacters(t *testing.T) {
	f := newFixture(t, "Cost long names")
	long := row("2026-11-07", "111111111111", "a"+strings.Repeat("é", 200), "us-east-1", "USD", 1_000_000, 1_000_000)
	long.SubAccountName = "ab" + strings.Repeat("漢", 100)
	long.Resource = "a" + strings.Repeat("é", 700)
	long.Tags = map[string]string{"team": "pay\x00ments"}

	answer := f.send(t, f.apiKey, batch(uuid.New(), spec.CostSourceExport, "2026-11-01", "2026-11-08", long),
		http.StatusOK)

	assert.Equal(t, true, answer["applied"])
	var stored costDaily
	require.NoError(t, storage.GetDb().Where("project_id = ?", f.project).First(&stored).Error)
	assert.Equal(t, "a"+strings.Repeat("é", 127), stored.Service)
	assert.Len(t, stored.SubAccountName, 254)
	assert.True(t, utf8.ValidString(stored.Resource))
	assert.Equal(t, "payments", stored.Tags["team"])
	assert.Equal(t, "é", clipAdvice("éé", 3))
}

func Test_ExploreCost_AGapBetweenDeliveries_IsNotFullyCovered(t *testing.T) {
	f := newFixture(t, "Cost gap")
	connection := uuid.New()
	send := func(from, to string) {
		f.send(t, f.apiKey, batch(connection, spec.CostSourceAPI, from, to,
			row(from, "111111111111", "Amazon S3", "us-east-1", "USD", 1_000_000, 1_000_000)), http.StatusOK)
	}
	coverage := func(from, to string) string {
		return f.explore(t, ExploreRequest{From: from, To: to, Granularity: GranularityYearly, GroupBy: DimService}).
			Periods[0].Coverage
	}
	send("2026-10-01", "2026-10-10")
	send("2026-10-31", "2026-11-04")
	assert.Equal(t, CoverageNone, coverage("2026-10-11", "2026-10-30"))
	assert.Equal(t, CoveragePartial, coverage("2026-10-01", "2026-10-31"))
	assert.Equal(t, CoverageFull, coverage("2026-10-31", "2026-11-04"))
	missing := func() []dayRange {
		sources, err := newService(slog.Default(), func() time.Time { return testNow }).Sources(t.Context(), []uuid.UUID{f.project})
		require.NoError(t, err)
		return sources[0].Missing
	}
	assert.Equal(t, []dayRange{{"2026-10-11", "2026-10-30"}}, missing())

	// v1.3.10, still running during an upgrade, only moves the last day.
	require.NoError(t, storage.GetDb().Exec(`UPDATE cloud_cost_sources SET covered_to = '2026-11-08'
		WHERE project_id = ?`, f.project).Error)
	assert.Equal(t, CoverageFull, coverage("2026-10-31", "2026-11-08"))

	// The missing days arrive.
	send("2026-10-11", "2026-10-30")
	assert.Equal(t, CoverageFull, coverage("2026-10-01", "2026-11-08"))
	assert.Empty(t, missing())
}

func Test_DayRanges_JoinWhenTheyTouch(t *testing.T) {
	ranges := dayRanges{}.with("2026-10-05", "2026-10-06").with("2026-10-01", "2026-10-02")
	assert.Equal(t, dayRanges{{"2026-10-01", "2026-10-02"}, {"2026-10-05", "2026-10-06"}}, ranges)
	assert.Equal(t, dayRanges{{"2026-10-01", "2026-10-31"}, {"2026-11-05", "2026-11-05"}},
		ranges.with("2026-11-05", "2026-11-05").with("2026-10-03", "2026-10-31"))
	assert.Equal(t, dayRanges{{"2026-10-01", "2026-10-02"}, {"2026-10-05", "2026-10-06"}}, ranges)
}

func Test_ReceiveCost_NextToAnExport_APIDaysUseTheExportsNames(t *testing.T) {
	f := newFixture(t, "Cost names")
	connection := uuid.New()
	apiRows := func(day string) []spec.CostRow {
		return []spec.CostRow{
			row(day, "111111111111", "Amazon Elastic Compute Cloud - Compute", "us-east-1", "USD", 3_000_000, 3_000_000),
			row(day, "111111111111", "EC2 - Other", "us-east-1", "USD", 1_000_000, 1_000_000)}
	}
	f.send(t, f.apiKey, batch(connection, spec.CostSourceAPI, "2026-11-01", "2026-11-05", apiRows("2026-11-05")...),
		http.StatusOK)
	services := func() map[string]float64 {
		totals := map[string]float64{}
		for _, block := range f.explore(t, ExploreRequest{From: "2026-11-01", To: "2026-11-08",
			Granularity: GranularityMonthly, GroupBy: DimService}).Currencies {
			for _, each := range block.Rows {
				totals[each.Key] = each.Total
			}
		}
		return totals
	}
	assert.Equal(t, map[string]float64{"Amazon Elastic Compute Cloud - Compute": 3, "EC2 - Other": 1}, services(),
		"without an export the billing API's names stay")

	f.send(t, f.apiKey, batch(connection, spec.CostSourceExport, "2026-11-06", "2026-11-07",
		row("2026-11-06", "111111111111", "Amazon Elastic Compute Cloud", "us-east-1", "USD", 5_000_000, 5_000_000)),
		http.StatusOK)
	f.send(t, f.apiKey, batch(connection, spec.CostSourceAPI, "2026-11-08", "2026-11-08", apiRows("2026-11-08")...),
		http.StatusOK)

	assert.Equal(t, map[string]float64{"Amazon Elastic Compute Cloud": 13}, services())
	// A budget or saved view that still names the old service keeps finding it.
	assert.InDelta(t, 13.0, total(f.explore(t, ExploreRequest{From: "2026-11-01", To: "2026-11-08",
		Granularity: GranularityMonthly, GroupBy: DimService,
		Filters: Filters{Service: []string{"Amazon Elastic Compute Cloud - Compute"}}}), "USD"), 1e-9)
}

func Test_ReceiveCost_AzureRegionsAndSubscriptions_AreWrittenOneWay(t *testing.T) {
	f := newFixture(t, "Cost Azure names")
	const subscription = "00000000-0000-0000-0000-00000000000a"
	azure := batch(uuid.New(), spec.CostSourceAPI, "2026-11-01", "2026-11-08",
		row("2026-11-07", "/subscriptions/"+subscription, "Storage", "West Europe", "EUR", 1_000_000, 1_000_000),
		row("2026-11-08", subscription, "Storage", "westeurope", "EUR", 1_000_000, 1_000_000))
	azure.Provider = spec.ProviderAzure
	f.send(t, f.apiKey, azure, http.StatusOK)
	for _, dimension := range []string{DimRegion, DimAccount} {
		rows := f.explore(t, ExploreRequest{From: "2026-11-01", To: "2026-11-08", Granularity: GranularityMonthly,
			GroupBy: dimension}).Currencies[0].Rows
		require.Len(t, rows, 1, dimension)
		assert.Contains(t, []string{"westeurope", subscription}, rows[0].Key)
	}
}

func Test_CostProgress_IsKeptPerProject_AndNeedsTheCloudScope(t *testing.T) {
	f, other := newFixture(t, "Cost progress"), newFixture(t, "Cost progress other")
	connection := uuid.NewString()

	assert.JSONEq(t, `{"connectionId":"`+connection+`","state":null}`,
		f.progress(t, http.MethodGet, "?connection="+connection, f.apiKey, nil, http.StatusOK))
	saved := spec.CostProgress{ConnectionID: connection, State: json.RawMessage(`{"apiThrough":"2026-11-08"}`)}
	f.progress(t, http.MethodPut, "", f.apiKey, saved, http.StatusOK)
	saved.State = json.RawMessage(`{"apiThrough":"2026-11-09"}`)
	f.progress(t, http.MethodPut, "", f.apiKey, saved, http.StatusOK)

	assert.JSONEq(t, `{"connectionId":"`+connection+`","state":{"apiThrough":"2026-11-09"}}`,
		f.progress(t, http.MethodGet, "?connection="+connection, f.apiKey, nil, http.StatusOK))
	assert.Contains(t, f.progress(t, http.MethodGet, "?connection="+connection, other.apiKey, nil, http.StatusOK),
		`"state":null`)
	f.progress(t, http.MethodGet, "?connection="+connection, "not-a-key", nil, http.StatusUnauthorized)
	f.progress(t, http.MethodGet, "?connection=x", f.apiKey, nil, http.StatusBadRequest)
	saved.State = json.RawMessage(`[]`)
	f.progress(t, http.MethodPut, "", f.apiKey, saved, http.StatusBadRequest)
}

func Test_RetiredConnection_LosesOnlyTheDaysAnotherConnectionHas(t *testing.T) {
	f := newFixture(t, "Cost retired")
	old, replacement := uuid.New(), uuid.New()
	usd := func(day, account string) spec.CostRow {
		return row(day, account, "Amazon S3", "us-east-1", "USD", 10_000_000, 10_000_000)
	}
	f.send(t, f.apiKey, batch(old, spec.CostSourceAPI, "2026-11-01", "2026-11-08", usd("2026-11-01", "111111111111"),
		usd("2026-11-05", "111111111111"), usd("2026-11-05", "222222222222")), http.StatusOK)
	f.send(t, f.apiKey, batch(replacement, spec.CostSourceAPI, "2026-11-04", "2026-11-08",
		usd("2026-11-05", "111111111111")), http.StatusOK)

	// Two live connections that overlap are the admin's to sort out.
	require.NoError(t, f.service.cleanRetired(context.Background()))
	assert.InDelta(t, 40.0, f.november(t), 1e-9)

	f.retire(t, old)
	require.NoError(t, f.service.cleanRetired(context.Background()))
	// Gone: 5 November of account 1111, which the replacement has. Kept: what only the old one has.
	assert.InDelta(t, 30.0, f.november(t), 1e-9)
	sources, err := f.service.Sources(context.Background(), []uuid.UUID{f.project})
	require.NoError(t, err)
	require.Len(t, sources, 2)
	for _, source := range sources {
		assert.Equal(t, source.ConnectionID == old, source.Retired)
	}

	// The replacement's later deliveries take over more days, until nothing of the old one is left.
	f.send(t, f.apiKey, batch(replacement, spec.CostSourceAPI, "2026-11-01", "2026-11-08",
		usd("2026-11-01", "111111111111"), usd("2026-11-05", "111111111111"), usd("2026-11-05", "222222222222")),
		http.StatusOK)
	require.NoError(t, f.service.cleanRetired(context.Background()))
	assert.InDelta(t, 30.0, f.november(t), 1e-9)
	sources, err = f.service.Sources(context.Background(), []uuid.UUID{f.project})
	require.NoError(t, err)
	require.Len(t, sources, 1)
	assert.Equal(t, replacement, sources[0].ConnectionID)
	f.retire(t, old)
	assert.Zero(t, f.count(t, "cloud_cost_retired"), "said again, there is nothing left to do")
}

func Test_RetiredConnection_ThatDeliversAgain_KeepsItsData(t *testing.T) {
	f := newFixture(t, "Cost unretired")
	first, second := uuid.New(), uuid.New()
	day := row("2026-11-05", "111111111111", "Amazon S3", "us-east-1", "USD", 10_000_000, 10_000_000)
	f.send(t, f.apiKey, batch(first, spec.CostSourceAPI, "2026-11-05", "2026-11-05", day), http.StatusOK)
	f.send(t, f.apiKey, batch(second, spec.CostSourceAPI, "2026-11-05", "2026-11-05", day), http.StatusOK)
	f.retire(t, first)
	f.send(t, f.apiKey, batch(first, spec.CostSourceAPI, "2026-11-05", "2026-11-05", day), http.StatusOK)

	require.NoError(t, f.service.cleanRetired(context.Background()))

	assert.InDelta(t, 20.0, f.november(t), 1e-9)
	assert.Zero(t, f.count(t, "cloud_cost_retired"))
}

func Test_RetiredConnection_MovedToAnotherProject_IsCountedThereOnly(t *testing.T) {
	before, after := newFixture(t, "Cost moved from"), newFixture(t, "Cost moved to")
	connection := uuid.New()
	usd := func(day string) spec.CostRow {
		return row(day, "111111111111", "Amazon S3", "us-east-1", "USD", 10_000_000, 10_000_000)
	}
	before.send(t, before.apiKey, batch(connection, spec.CostSourceAPI, "2026-11-01", "2026-11-05", usd("2026-11-01"),
		usd("2026-11-05")), http.StatusOK)
	before.retire(t, connection)
	after.send(t, after.apiKey, batch(connection, spec.CostSourceAPI, "2026-11-04", "2026-11-05", usd("2026-11-05")),
		http.StatusOK)

	require.NoError(t, before.service.cleanRetired(context.Background()))

	assert.InDelta(t, 10.0, before.november(t), 1e-9)
	assert.InDelta(t, 10.0, after.november(t), 1e-9)
}

func Test_RemoveConnection_RemovesAllItsCost_ForProjectManagersOnly(t *testing.T) {
	f := newFixture(t, "Cost removal")
	gone, kept := uuid.New(), uuid.New()
	day := row("2026-11-05", "111111111111", "Amazon S3", "us-east-1", "USD", 10_000_000, 10_000_000)
	f.send(t, f.apiKey, batch(gone, spec.CostSourceAPI, "2026-11-05", "2026-11-05", day), http.StatusOK)
	f.send(t, f.apiKey, batch(kept, spec.CostSourceAPI, "2026-11-05", "2026-11-05", day), http.StatusOK)
	remove := func(auth string, connection uuid.UUID) int {
		request := httptest.NewRequest(http.MethodDelete,
			"/api/v1/cloud-cost/connections/"+connection.String()+"?projectId="+f.project.String(), nil)
		request.Header.Set("Authorization", auth)
		recorder := httptest.NewRecorder()
		f.router.ServeHTTP(recorder, request)
		return recorder.Code
	}
	stranger := users_testing.CreateTestUser(users_enums.UserRoleMember)

	assert.Equal(t, http.StatusForbidden, remove("Bearer "+stranger.Token, gone))
	for _, role := range []users_enums.ProjectRole{users_enums.ProjectRoleMember, users_enums.ProjectRoleViewer} {
		member := users_testing.CreateTestUser(users_enums.UserRoleMember)
		projects_testing.AddMemberToProject(&projects_models.Project{ID: f.project}, member, role,
			f.user.Token, f.router)
		assert.Equal(t, http.StatusForbidden, remove("Bearer "+member.Token, gone), role)
	}
	other := newFixture(t, "Cost removal other")
	assert.Equal(t, http.StatusForbidden, remove(other.auth, gone), "another project's owner")
	assert.Equal(t, http.StatusNotFound, remove(f.auth, uuid.New()))
	assert.Equal(t, http.StatusOK, remove(f.auth, gone))
	require.NoError(t, f.service.cleanRetired(context.Background()))

	assert.InDelta(t, 10.0, f.november(t), 1e-9)
	sources, err := f.service.Sources(context.Background(), []uuid.UUID{f.project})
	require.NoError(t, err)
	require.Len(t, sources, 1)
	assert.Equal(t, kept, sources[0].ConnectionID)
}

func (f *fixture) november(t *testing.T) float64 {
	t.Helper()
	return total(f.explore(t, ExploreRequest{From: "2026-11-01", To: "2026-11-30", Granularity: GranularityMonthly,
		GroupBy: DimService}), "USD")
}

func (f *fixture) count(t *testing.T, table string) int64 {
	t.Helper()
	var count int64
	require.NoError(t, storage.GetDb().Table(table).Where("project_id = ?", f.project).Count(&count).Error)
	return count
}

func (f *fixture) progress(t *testing.T, method, query, apiKey string, body any, status int) string {
	t.Helper()
	payload, err := json.Marshal(body)
	require.NoError(t, err)
	request := httptest.NewRequest(method, "/v1/cloud/cost"+query, bytes.NewReader(payload))
	request.Header.Set("X-API-Key", apiKey)
	recorder := httptest.NewRecorder()
	f.router.ServeHTTP(recorder, request)
	require.Equal(t, status, recorder.Code, recorder.Body.String())
	return recorder.Body.String()
}

func (f *fixture) retire(t *testing.T, connection uuid.UUID) {
	t.Helper()
	f.progress(t, http.MethodPut, "", f.apiKey, spec.CostProgress{ConnectionID: connection.String(), Retired: true},
		http.StatusOK)
}

func Test_RetiredConnection_IsOnlyDoneOnceItsRowsAreGone(t *testing.T) {
	f := newFixture(t, "Cost retired halfway")
	old, replacement := uuid.New(), uuid.New()
	usd := func(day string) spec.CostRow {
		return row(day, "111111111111", "Amazon S3", "us-east-1", "USD", 10_000_000, 10_000_000)
	}
	f.send(t, f.apiKey, batch(old, spec.CostSourceAPI, "2026-11-01", "2026-11-05", usd("2026-11-01"),
		usd("2026-11-05")), http.StatusOK)
	f.send(t, f.apiKey, batch(replacement, spec.CostSourceAPI, "2026-11-05", "2026-11-05", usd("2026-11-05")),
		http.StatusOK)
	f.retire(t, old)
	waiting := func() int64 {
		var count int64
		require.NoError(t, storage.GetDb().Raw(`SELECT count(*) FROM cloud_cost_retired
			WHERE project_id = ? AND cleaned_at IS NULL`, f.project).Scan(&count).Error)
		return count
	}
	// Holds the pass up in the middle, where a killed pod would leave it.
	holder := storage.GetDb().Begin()
	defer holder.Rollback()
	require.NoError(t, holder.Exec(`SELECT 1 FROM cloud_cost_daily WHERE project_id = ? FOR UPDATE`, f.project).Error)
	done := make(chan error, 1)
	go func() { done <- f.service.cleanRetired(context.Background()) }()
	require.Eventually(t, func() bool {
		var blocked int64
		require.NoError(t, storage.GetDb().Raw(`SELECT count(*) FROM pg_stat_activity WHERE datname = current_database()
			AND wait_event_type = 'Lock' AND query LIKE 'DELETE FROM cloud_cost_daily%'`).Scan(&blocked).Error)
		return blocked > 0
	}, 10*time.Second, 10*time.Millisecond)
	assert.EqualValues(t, 1, waiting(), "another pod has to be able to finish it")

	// A delivery meanwhile may hold more of its days.
	require.NoError(t, recheckRetired(storage.GetDb(), f.project, replacement, "2026-11-01", "2026-11-05"))
	require.NoError(t, holder.Rollback().Error)
	require.NoError(t, <-done)
	assert.EqualValues(t, 1, waiting())
	assert.InDelta(t, 20.0, f.november(t), 1e-9)

	require.NoError(t, f.service.cleanRetired(context.Background()))
	assert.Zero(t, waiting())

	// A delivery of days it has nothing on doesn't have it compared again.
	f.send(t, f.apiKey, batch(replacement, spec.CostSourceAPI, "2026-11-05", "2026-11-08", usd("2026-11-05")),
		http.StatusOK)
	assert.Zero(t, waiting())
	f.send(t, f.apiKey, batch(replacement, spec.CostSourceAPI, "2026-11-01", "2026-11-08", usd("2026-11-05")),
		http.StatusOK)
	assert.EqualValues(t, 1, waiting())
}

func Test_RetiredConnection_ThatCantBeCleaned_DoesntHoldUpTheOthers(t *testing.T) {
	f := newFixture(t, "Cost retired failing")
	stuck, next := uuid.New(), uuid.New()
	day := row("2026-11-05", "111111111111", "Amazon S3", "us-east-1", "USD", 10_000_000, 10_000_000)
	for _, connection := range []uuid.UUID{stuck, next} {
		f.send(t, f.apiKey, batch(connection, spec.CostSourceAPI, "2026-11-05", "2026-11-05", day), http.StatusOK)
		require.NoError(t, f.service.RemoveConnection(context.Background(), &users_models.User{ID: f.user.UserID}, f.project, connection))
	}
	name := "refuse_" + strings.ReplaceAll(stuck.String(), "-", "")
	require.NoError(t, storage.GetDb().Exec(fmt.Sprintf(`CREATE FUNCTION %s() RETURNS trigger LANGUAGE plpgsql AS
		$$ BEGIN RAISE EXCEPTION 'refused'; END $$`, name)).Error)
	defer func() { storage.GetDb().Exec(fmt.Sprintf(`DROP FUNCTION %s() CASCADE`, name)) }()
	require.NoError(t, storage.GetDb().Exec(fmt.Sprintf(`CREATE TRIGGER %s BEFORE DELETE ON cloud_cost_daily
		FOR EACH ROW WHEN (OLD.connection_id = '%s') EXECUTE FUNCTION %s()`, name, stuck, name)).Error)

	require.ErrorContains(t, f.service.cleanRetired(context.Background()), stuck.String())

	assert.InDelta(t, 10.0, f.november(t), 1e-9)
	assert.EqualValues(t, 1, f.count(t, "cloud_cost_retired"), "tried again later")
}
