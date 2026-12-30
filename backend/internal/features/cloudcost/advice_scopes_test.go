package cloudcost

import (
	"context"
	"net/http"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"obzly/internal/features/alerting"
	"obzly/internal/storage"
	"obzly/internal/synthetics/spec"
	test_utils "obzly/internal/util/testing"
)

const (
	adviceAccount = "111122223333"
	otherAccount  = "444455556666"
)

func Test_Advice_OneUnreadAccount_KeepsItsOwnAndStoresTheOthers(t *testing.T) {
	f := newFixture(t, "Advice scopes")
	connection := uuid.New()
	elsewhere := inAccount(instanceRec(), otherAccount)
	f.sendAdvice(t, scoped(connection, testNow.AddDate(0, 0, -7), instanceRec(), elsewhere), http.StatusOK)

	// The role is missing in the other account now; the first one has a new recommendation and no
	// longer the old one.
	refused := scoped(connection, testNow, eipRec())
	refused.Sections[0] = spec.AdviceSection{Section: spec.AdviceRightsizing, State: spec.AdviceNeedsPermission,
		Reason: "couldn't use the role in account " + otherAccount}
	refused.Read = refused.Read[:2]
	f.sendAdvice(t, refused, http.StatusOK)

	listed := f.recommendations(t)
	assert.Equal(t, statusOpen, item(t, listed, elsewhere.Key).Status, "not read, so nothing says it's done")
	assert.Equal(t, statusDone, item(t, listed, instanceRec().Key).Status, "read, and no longer recommended")
	assert.Equal(t, statusOpen, item(t, listed, eipRec().Key).Status)
	for _, section := range listed.Sections {
		if section.Section == spec.AdviceRightsizing {
			assert.Equal(t, spec.AdviceNeedsPermission, section.State)
		}
	}

	// Only the other account is read again; the first one isn't in the batch and stays as it was.
	retry := scoped(connection, testNow.Add(time.Hour), elsewhere)
	retry.Sections, retry.Retried = nil, []spec.AdviceSection{{Section: spec.AdviceRightsizing, State: spec.AdviceOK}}
	retry.Read = []spec.AdviceRead{
		{Section: spec.AdviceRightsizing, Account: otherAccount, Regions: []string{"eu-west-1"}},
	}
	f.sendAdvice(t, retry, http.StatusOK)

	listed = f.recommendations(t)
	assert.Equal(t, statusOpen, item(t, listed, elsewhere.Key).Status)
	assert.Equal(t, statusOpen, item(t, listed, eipRec().Key).Status)
	require.Len(t, listed.Sections, 4)
	for _, section := range listed.Sections {
		assert.Equal(t, spec.AdviceOK, section.State, section.Section)
	}
}

func Test_Advice_FailedRightsizingSection_StillStoresWhatWasFound(t *testing.T) {
	f := newFixture(t, "Advice found")
	batch := scoped(uuid.New(), testNow, instanceRec())
	batch.Sections[0].State, batch.Sections[0].Reason = spec.AdviceNotEnabled, "not opted in for account "+otherAccount
	f.sendAdvice(t, batch, http.StatusOK)

	assert.Equal(t, statusOpen, item(t, f.recommendations(t), instanceRec().Key).Status)
}

func Test_Advice_AccountOrRegionGone_RemovesItsRecommendations_WithoutCallingThemDone(t *testing.T) {
	f := newFixture(t, "Advice gone")
	connection := uuid.New()
	closed, otherRegion := inAccount(instanceRec(), otherAccount), volumeRec()
	otherRegion.Region, otherRegion.Key = "us-east-1", otherRegion.Key+"-us"
	f.sendAdvice(t, scoped(connection, testNow.AddDate(0, 0, -7), instanceRec(), closed, otherRegion), http.StatusOK)

	// A refresh that couldn't list the accounts says nothing about which are gone.
	unlisted := scoped(connection, testNow.AddDate(0, 0, -1), instanceRec())
	unlisted.Read = unlisted.Read[:2]
	f.sendAdvice(t, unlisted, http.StatusOK)
	require.Len(t, f.recommendations(t).Items, 3)

	listed := scoped(connection, testNow, instanceRec())
	listed.Read = listed.Read[:2]
	listed.Accounts = []spec.CloudAccount{{ID: adviceAccount, Regions: []string{"eu-west-1"}}}
	f.sendAdvice(t, listed, http.StatusOK)

	items := f.recommendations(t).Items
	require.Len(t, items, 1, "neither open nor done")
	assert.Equal(t, instanceRec().Key, items[0].Key)
}

func Test_Advice_ProviderTakesOverAnObzlyCheck_KeepsWhatPeopleDecided(t *testing.T) {
	for _, isScoped := range []bool{true, false} {
		f := newFixture(t, "Advice takeover")
		connection := uuid.New()
		send := func(at time.Time, state string, recs ...spec.CostRecommendation) {
			batch := scoped(connection, at, recs...)
			batch.Sections[0].State = state
			if !isScoped { // a probe before v1.3.11
				batch.Scoped, batch.Read = false, nil
			}
			f.sendAdvice(t, batch, http.StatusOK)
		}
		other := volumeRec()
		other.ResourceKey += "-b"
		other.Key += "-b"
		send(testNow.AddDate(0, 0, -7), spec.AdviceOK, volumeRec(), other)
		f.update(t, RecommendationUpdate{ProjectID: f.project, Key: volumeRec().Key, Status: statusPlanned,
			Owner: "pat@example.com", DueDate: "2026-11-30"}, http.StatusOK)
		f.update(t, RecommendationUpdate{ProjectID: f.project, Key: other.Key, Status: statusDismissed,
			Reason: "Kept for the audit"}, http.StatusOK)

		takeover, takeoverOther := byOptimizer(volumeRec()), byOptimizer(other)
		if !isScoped {
			// Compute Optimizer failed somewhere, so an older probe's rightsizing isn't stored.
			send(testNow.AddDate(0, 0, -1), spec.AdviceError, takeover, takeoverOther)
			listed := f.recommendations(t)
			require.Len(t, listed.Items, 2)
			assert.Equal(t, statusPlanned, item(t, listed, volumeRec().Key).Status, "still recommended, not done")
		}
		send(testNow, spec.AdviceOK, takeover, takeoverOther)

		listed := f.recommendations(t)
		require.Len(t, listed.Items, 2, "one per volume")
		planned := item(t, listed, takeover.Key)
		assert.Equal(t, statusPlanned, planned.Status)
		assert.Equal(t, "pat@example.com", planned.Owner)
		assert.Equal(t, "2026-11-30", planned.DueDate)
		dismissed := item(t, listed, takeoverOther.Key)
		assert.Equal(t, statusDismissed, dismissed.Status)
		assert.Equal(t, "Kept for the audit", dismissed.Reason)
	}
}

func Test_Advice_ObzlyCheckOfAChangeTheProviderStillHas_IsntListedTwice(t *testing.T) {
	f := newFixture(t, "Advice once")
	connection := uuid.New()
	f.sendAdvice(t, scoped(connection, testNow.AddDate(0, 0, -7), byOptimizer(volumeRec())), http.StatusOK)

	// Compute Optimizer can't be read this time; Obzly's own check finds the volume again.
	batch := scoped(connection, testNow, volumeRec())
	batch.Sections[0].State = spec.AdviceError
	batch.Read = []spec.AdviceRead{{Section: spec.AdviceChecks, Account: adviceAccount, Regions: []string{"eu-west-1"}}}
	f.sendAdvice(t, batch, http.StatusOK)

	items := f.recommendations(t).Items
	require.Len(t, items, 1)
	assert.Equal(t, byOptimizer(volumeRec()).Key, items[0].Key)
	assert.Equal(t, statusOpen, items[0].Status)
}

func Test_Planner_RightsizeFirst_ScalesPlansButNeverReservations_AndCountsAResourceOnce(t *testing.T) {
	f := newFixture(t, "Planner reservations")
	idle := instanceRec()
	idle.Key, idle.Kind, idle.MonthlySavingsMicros = "co:idle:"+instanceARN, spec.RecommendIdle, 280_320_000
	advice := scoped(uuid.New(), testNow, instanceRec(), idle)
	reservation := option(spec.Term1Year, spec.PayNoUpfront, 400, 0)
	reservation.Type, reservation.Commitment, reservation.HourlyCommitmentMicros = spec.CommitEC2RI,
		"10 × m5.large in eu-west-1", 0
	reservation.Lines = []spec.PurchaseLine{{Description: "10 × m5.large", Quantity: "10",
		MonthlySavingsMicros: 400_000_000}}
	advice.Options = []spec.PurchaseOption{option(spec.Term1Year, spec.PayNoUpfront, 500, 0), reservation}
	f.sendAdvice(t, advice, http.StatusOK)

	plans := map[string]PlanDTO{}
	for _, plan := range f.planner(t, "").Plans {
		plans[plan.Type] = plan
	}
	compute, reserved := plans[spec.CommitComputeSP], plans[spec.CommitEC2RI]
	assert.InDelta(t, 280.32, compute.RightsizingMonthly, 0.001, "stopping it or a smaller size, not both")
	assert.InDelta(t, 1-280.32/2000, compute.Factor, 0.0001)
	assert.Equal(t, 1, compute.OpenChanges)
	assert.Equal(t, 1.0, reserved.Factor)
	assert.Equal(t, 1, reserved.OpenChanges, "so the page can say to rightsize first")
	assert.Equal(t, 400.0, reserved.Options[0].MonthlySavings, "the saving of the count it says to buy")
	assert.Equal(t, 400.0, reserved.Options[0].Lines[0].MonthlySavings)
	assert.Equal(t, "10 × m5.large in eu-west-1", reserved.Options[0].Commitment)
}

func Test_Advice_NotReadFor30Days_CountsInNoPlanOrAlert(t *testing.T) {
	f := newFixture(t, "Advice stale")
	ends := testNow.AddDate(0, 0, 20)
	unused := 0.0
	connection := uuid.New()
	advice := scoped(connection, testNow.AddDate(0, 0, -31), instanceRec())
	advice.Commitments = []spec.Commitment{{ID: "sp-1", Type: spec.CommitComputeSP, Description: "Compute Savings Plan",
		End: &ends, UtilizationPercent: &unused}}
	advice.Coverage = []spec.CommitmentCoverage{{Type: spec.CommitComputeSP, CoveredPercent: 25}}
	advice.Options = []spec.PurchaseOption{option(spec.Term1Year, spec.PayNoUpfront, 500, 0)}
	f.sendAdvice(t, advice, http.StatusOK)

	assert.True(t, item(t, f.recommendations(t), instanceRec().Key).Stale)
	assert.Empty(t, f.planner(t, "").Plans)
	var commitments CommitmentsDTO
	test_utils.MakeGetRequestAndUnmarshal(t, f.router, "/api/v1/cloud-cost/commitments", f.auth, http.StatusOK,
		&commitments)
	require.Len(t, commitments.Commitments, 1)
	assert.True(t, commitments.Commitments[0].Stale)
	assert.False(t, commitments.Commitments[0].EndingSoon || commitments.Commitments[0].Unused)
	assert.Empty(t, commitments.Coverage)
	samples, err := f.service.EvaluateRule(context.Background(),
		&alerting.AlertRule{ProjectID: f.project, Query: alerting.RuleQuery{CostCommitments: true}}, testNow)
	require.NoError(t, err)
	assert.Empty(t, samples)

	purchases := scoped(connection, testNow.AddDate(0, 0, -1))
	purchases.Read, purchases.Options = nil, advice.Options
	f.sendAdvice(t, purchases, http.StatusOK)
	plans := f.planner(t, "").Plans
	require.Len(t, plans, 1)
	assert.Zero(t, plans[0].OpenChanges, "the plan is fresh, the recommendation still isn't")
}

func Test_RealizeSavings_ResourceDeletedTheDayItWasMarkedDone_IsMeasured(t *testing.T) {
	f := newFixture(t, "Realized deleted")
	done := utcDay(testNow.AddDate(0, 0, -20))
	f.costUntil(t, done, 1_000_000)
	f.sendAdvice(t, scoped(uuid.New(), done.AddDate(0, 0, -1), volumeRec()), http.StatusOK)
	f.update(t, RecommendationUpdate{ProjectID: f.project, Key: volumeRec().Key, Status: statusDone}, http.StatusOK)
	f.setState(t, volumeRec().Key, map[string]any{"done_at": done.Add(12 * time.Hour)})

	require.NoError(t, f.service.realizeSavings(context.Background(), testNow))

	saved := item(t, f.recommendations(t), volumeRec().Key)
	require.NotNil(t, saved.RealizedMonthly, "a day with some cost left isn't too little data")
	assert.InDelta(t, 30.44, *saved.RealizedMonthly, 0.01)
}

func Test_RealizeSavings_CountsOnlyCompleteDays_SinceTheResourceExists(t *testing.T) {
	f := newFixture(t, "Realized young")
	done := utcDay(testNow.AddDate(0, 0, -20))
	connection := uuid.New()
	export := func(until time.Time) {
		var rows []spec.CostRow
		for day := done.AddDate(0, 0, -30); !day.After(until); day = day.AddDate(0, 0, 1) {
			rows = append(rows, resourceRow(day, "i-0other", 9_000_000))
			if age := done.Sub(day); age > 0 && age <= minRealizeDays*24*time.Hour {
				rows = append(rows, resourceRow(day, "vol-0a1", 1_000_000))
			}
		}
		f.send(t, f.apiKey, batch(connection, spec.CostSourceExport, rows[0].Day, rows[len(rows)-1].Day, rows...),
			http.StatusOK)
	}
	export(done.AddDate(0, 0, minRealizeDays))
	f.sendAdvice(t, scoped(connection, done.AddDate(0, 0, -1), volumeRec()), http.StatusOK)
	f.update(t, RecommendationUpdate{ProjectID: f.project, Key: volumeRec().Key, Status: statusDone}, http.StatusOK)
	f.setState(t, volumeRec().Key, map[string]any{"done_at": done.Add(12 * time.Hour)})

	require.NoError(t, f.service.realizeSavings(context.Background(), testNow))
	assert.Nil(t, item(t, f.recommendations(t), volumeRec().Key).RealizedMonthly, "the last day is still added to")

	export(done.AddDate(0, 0, minRealizeDays+1))
	require.NoError(t, f.service.realizeSavings(context.Background(), testNow.Add(25*time.Hour)))
	saved := item(t, f.recommendations(t), volumeRec().Key)
	require.NotNil(t, saved.RealizedMonthly)
	assert.InDelta(t, 30.44, *saved.RealizedMonthly, 0.01, "the days before it existed aren't days it cost nothing")
}

func Test_RealizeSavings_ChangeNoticedLate_ComparesWithTheDaysBeforeItWasLastSeen(t *testing.T) {
	f := newFixture(t, "Realized late")
	connection := uuid.New()
	noticed := utcDay(testNow.AddDate(0, 0, -18))
	lastSeen := noticed.AddDate(0, 0, -14)
	f.costUntil(t, lastSeen.AddDate(0, 0, 1), 1_000_000)
	f.sendAdvice(t, scoped(connection, lastSeen, volumeRec()), http.StatusOK)
	f.sendAdvice(t, scoped(connection, noticed), http.StatusOK)

	require.NoError(t, f.service.realizeSavings(context.Background(), testNow))

	saved := item(t, f.recommendations(t), volumeRec().Key)
	assert.Equal(t, doneByDetected, saved.DoneBy)
	require.NotNil(t, saved.RealizedMonthly)
	assert.InDelta(t, 30.44, *saved.RealizedMonthly, 0.01, "gone for 13 days before it was noticed")
}

func Test_RealizeSavings_WithoutEnoughCost_TriesAgainUntilTheWaitRunsOut(t *testing.T) {
	f := newFixture(t, "Realized waits")
	done := utcDay(testNow.AddDate(0, 0, -20))
	f.sendAdvice(t, scoped(uuid.New(), done.AddDate(0, 0, -1), volumeRec()), http.StatusOK)
	f.update(t, RecommendationUpdate{ProjectID: f.project, Key: volumeRec().Key, Status: statusDone}, http.StatusOK)
	// What v1.3.10 left behind: measured once, n/a.
	f.setState(
		t,
		volumeRec().Key,
		map[string]any{"done_at": done, "currency": "USD", "measured_at": testNow.AddDate(0, 0, -2)},
	)

	require.NoError(t, f.service.realizeSavings(context.Background(), testNow))
	waiting := item(t, f.recommendations(t), volumeRec().Key)
	assert.Nil(t, waiting.RealizedMonthly)
	assert.Nil(t, waiting.MeasuredAt, "not given up yet")

	f.costUntil(t, done, 1_000_000)
	require.NoError(t, f.service.realizeSavings(context.Background(), testNow.Add(time.Hour)))
	assert.Nil(t, item(t, f.recommendations(t), volumeRec().Key).RealizedMonthly, "tried once a day")
	require.NoError(t, f.service.realizeSavings(context.Background(), testNow.Add(25*time.Hour)))
	require.NotNil(t, item(t, f.recommendations(t), volumeRec().Key).RealizedMonthly)

	f.setState(t, volumeRec().Key, map[string]any{"done_at": done, "currency": "EUR", "realized_monthly": nil,
		"measured_at": nil, "measure_after": nil})
	require.NoError(t, f.service.realizeSavings(context.Background(), done.Add(46*24*time.Hour)))
	given := item(t, f.recommendations(t), volumeRec().Key)
	assert.Nil(t, given.RealizedMonthly)
	assert.NotNil(t, given.MeasuredAt, "n/a for good")
}

// costUntil delivers an export where the volume costs daily for 30 days, the last on day until, and
// another resource every day.
func (f *fixture) costUntil(t *testing.T, until time.Time, daily int64) {
	t.Helper()
	var rows []spec.CostRow
	for day := until.AddDate(0, 0, -29); day.Before(testNow); day = day.AddDate(0, 0, 1) {
		rows = append(rows, resourceRow(day, "i-0other", 9_000_000))
		if !day.After(until) {
			amount := daily
			if day.Equal(until) {
				amount /= 2
			}
			rows = append(rows, resourceRow(day, "vol-0a1", amount))
		}
	}
	f.send(
		t,
		f.apiKey,
		batch(uuid.New(), spec.CostSourceExport, rows[0].Day, rows[len(rows)-1].Day, rows...),
		http.StatusOK,
	)
}

func (f *fixture) setState(t *testing.T, key string, values map[string]any) {
	t.Helper()
	require.NoError(t, storage.GetDb().Model(&recommendationState{}).
		Where("project_id = ? AND key = ?", f.project, key).Updates(values).Error)
}

// scoped is a batch of a probe that says what it read: both accounts in eu-west-1.
func scoped(connection uuid.UUID, at time.Time, recs ...spec.CostRecommendation) spec.AdviceBatch {
	batch := adviceBatch(connection, at, allOK(), recs...)
	batch.Scoped = true
	for _, account := range []string{adviceAccount, otherAccount} {
		for _, section := range []string{spec.AdviceRightsizing, spec.AdviceChecks} {
			batch.Read = append(batch.Read, spec.AdviceRead{Section: section, Account: account,
				Regions: []string{"eu-west-1"}})
		}
	}
	return batch
}

func inAccount(rec spec.CostRecommendation, account string) spec.CostRecommendation {
	rec.Account = account
	rec.ResourceKey = "arn:aws:ec2:eu-west-1:" + account + ":instance/i-0a1b2c3d4e5f60009"
	rec.Key = "co:ec2:" + rec.ResourceKey
	return rec
}

// byOptimizer is the same change, recommended by Compute Optimizer.
func byOptimizer(rec spec.CostRecommendation) spec.CostRecommendation {
	rec.Key, rec.Source = "co:idle:"+rec.ResourceKey, spec.RecommendFromComputeOptimizer
	rec.Currency, rec.MonthlySavingsMicros, rec.SavingsShare = "USD", 10_000_000, 0
	return rec
}

func Test_Advice_ProviderNotReadForLong_LeavesTheChangeToObzlysOwnCheck(t *testing.T) {
	f := newFixture(t, "Advice stale provider")
	connection := uuid.New()
	f.sendAdvice(t, scoped(connection, testNow.AddDate(0, 0, -31), byOptimizer(volumeRec())), http.StatusOK)
	f.update(t, RecommendationUpdate{ProjectID: f.project, Key: byOptimizer(volumeRec()).Key, Status: statusPlanned,
		Owner: "pat@example.com"}, http.StatusOK)

	batch := scoped(connection, testNow, volumeRec())
	batch.Read = []spec.AdviceRead{{Section: spec.AdviceChecks, Account: adviceAccount, Regions: []string{"eu-west-1"}}}
	f.sendAdvice(t, batch, http.StatusOK)

	items := f.recommendations(t).Items
	require.Len(t, items, 1)
	assert.Equal(t, volumeRec().Key, items[0].Key)
	assert.False(t, items[0].Stale)
	assert.Equal(t, "pat@example.com", items[0].Owner, "what people decided stays")
}
