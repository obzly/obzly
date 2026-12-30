package alerting

import (
	"context"
	"fmt"
	"testing"
	"time"

	logs_core "obzly/internal/features/logs/core"
	"obzly/internal/storage"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
)

// patternRule is a log patterns rule with a 5 minute window and a day's baseline.
func (f *fixture) patternRule(t *testing.T) *AlertRule {
	t.Helper()
	rule := f.rule(t, "", 0, 0)
	rule.Source, rule.WindowSeconds = SourceLogPatterns, 300
	rule.Query = RuleQuery{BaselineSeconds: 86400, MinCount: 5}
	rule.Comparison, rule.Threshold = ">=", 3
	require.NoError(t, f.repo.saveRule(rule))
	return rule
}

// storePatterns stores n lines of message, every apart from from on.
func (f *fixture) storePatterns(t *testing.T, from time.Time, n int, every time.Duration, message string) {
	t.Helper()
	logs := make([]*logs_core.LogItem, n)
	for i := range logs {
		logs[i] = &logs_core.LogItem{
			ID: uuid.New(), ProjectID: f.projectID, Timestamp: from.Add(time.Duration(i) * every),
			Level: logs_core.LogLevelError, Message: message,
		}
	}
	repository := logs_core.GetLogCoreRepository()
	require.NoError(t, repository.StoreLogsBatch(map[uuid.UUID][]*logs_core.LogItem{f.projectID: logs}))
	require.NoError(t, repository.ForceFlush())
}

func (f *fixture) evaluateAt(t *testing.T, rule *AlertRule, at time.Time) []*AlertState {
	t.Helper()
	f.clock = at
	require.NoError(t, f.evaluator.Evaluate(context.Background(), rule))
	states, err := f.repo.states(rule.ID)
	require.NoError(t, err)
	return states
}

// A new error that goes on is one alert, though it is a spike and no longer
// new once the window has moved past its first lines.
func Test_LogPatternsRule_ErrorThatGoesOn_StaysOneAlert(t *testing.T) {
	f := newFixture(t, "https://example.com/hook", newSender())
	started := time.Now().UTC().Truncate(time.Minute).Add(-20 * time.Minute)
	f.storePatterns(t, started.Add(-25*time.Hour), 1, time.Second, "service started")
	f.storePatterns(t, started, 15*6, 10*time.Second, "payment failed: card declined")
	rule := f.patternRule(t)

	for minute := 1; minute <= 12; minute++ {
		states := f.evaluateAt(t, rule, started.Add(time.Duration(minute)*time.Minute))
		require.Len(t, states, 1, "minute %d", minute)
		require.Equal(t, StateFiring, states[0].State, "minute %d", minute)
		require.Equal(t, logs_core.PatternChangeNew, states[0].Labels["change"], "a silence on it keeps matching")
	}
	require.Len(t, f.outbox(t), 1, "fired once, never resolved")

	states := f.evaluateAt(t, rule, started.Add(25*time.Minute))
	require.Equal(t, StateResolved, states[0].State)
}

// An alert that fires while the Site is upgraded keeps its identity, also
// when its pattern has another hash since.
func Test_LogPatternsRule_AlertOfAnEarlierPatternVersion_IsKept(t *testing.T) {
	const message = "level=info cache warmed"
	hashes := logs_core.PatternHashes(message)
	require.Greater(t, len(hashes), 1, "versions differ on it")
	f := newFixture(t, "https://example.com/hook", newSender())
	now := time.Now().UTC().Truncate(time.Minute)
	f.storePatterns(t, now.Add(-25*time.Hour), 1, time.Second, "service started")
	f.storePatterns(t, now.Add(-4*time.Minute), 20, time.Second, message)
	rule := f.patternRule(t)
	labels := alertLabels(rule, Labels{
		"pattern_hash": hashes[1], "change": logs_core.PatternChangeSpike, "pattern": message,
	})
	require.NoError(t, storage.GetDb().Create(&AlertState{
		RuleID: rule.ID, Fingerprint: fingerprint(labels), State: StateFiring, Labels: labels,
		ActiveAt: now.Add(-time.Hour), FiredAt: new(now.Add(-time.Hour)), LastNotifiedAt: new(now.Add(-time.Hour)),
		UpdatedAt: now,
	}).Error)

	states := f.evaluateAt(t, rule, now)

	require.Len(t, states, 1)
	require.Equal(t, fingerprint(labels), states[0].Fingerprint)
	require.Equal(t, StateFiring, states[0].State)
	require.Empty(t, f.outbox(t))
}

// A job that logs the same at this time on other days doesn't alert each
// time; ten times as many lines, or a second time ever, does.
func Test_LogPatternsRule_NightlyJob_OnlyAlertsWhenItIsUnusual(t *testing.T) {
	now := time.Now().UTC().Truncate(time.Minute)
	started := now.Add(-4 * time.Minute)
	const message = "backup: file skipped"
	for name, test := range map[string]struct {
		nights []int // days ago it ran, 20 lines each
		lines  int
		fires  bool
	}{
		"every night":             {[]int{1, 2, 3, 4}, 20, false},
		"every week":              {[]int{7}, 20, false},
		"ten times the lines":     {[]int{1, 2, 3, 4}, 200, true},
		"yesterday's error again": {[]int{1}, 20, true},
	} {
		t.Run(name, func(t *testing.T) {
			f := newFixture(t, "https://example.com/hook", newSender())
			f.storePatterns(t, now.Add(-8*24*time.Hour), 1, time.Second, "service started")
			for _, days := range test.nights {
				// Not to the minute at the same time.
				f.storePatterns(t, started.Add(-time.Duration(days)*24*time.Hour+3*time.Minute), 20, time.Second, message)
			}
			f.storePatterns(t, started, test.lines, time.Second, message)
			rule := f.patternRule(t)
			rule.Query.BaselineSeconds = 3600
			require.NoError(t, f.repo.saveRule(rule))

			states := f.evaluateAt(t, rule, now)

			if test.fires {
				require.Len(t, states, 1)
				require.Equal(t, StateFiring, states[0].State)
			} else {
				require.Empty(t, states)
			}
		})
	}
}

// In a project's first hours every pattern would be new: the rule waits and
// says so, and an alert it has stays.
func Test_LogPatternsRule_WithoutEnoughHistory_WaitsAndSaysSo(t *testing.T) {
	f := newFixture(t, "https://example.com/hook", newSender())
	now := time.Now().UTC().Truncate(time.Minute)
	for _, message := range []string{"request served", "cache warmed", "order placed"} {
		f.storePatterns(t, now.Add(-10*time.Minute), 60, 10*time.Second, message)
	}
	rule := f.patternRule(t)

	require.Empty(t, f.evaluateAt(t, rule, now))
	stored, err := f.repo.rule(f.projectID, rule.ID)
	require.NoError(t, err)
	require.Contains(t, stored.LastError, "waiting for more log history")

	// Steady ones don't spike once there are a few hours of them.
	f.storePatterns(t, now.Add(-6*time.Hour), 6*360, 10*time.Second, "request served")
	require.Empty(t, f.evaluateAt(t, rule, now.Add(-10*time.Minute)))
	stored, err = f.repo.rule(f.projectID, rule.ID)
	require.NoError(t, err)
	require.Empty(t, stored.LastError)
}

// An upgrade that gives patterns other hashes: steady ones don't alert though
// their new hash has hardly any earlier lines, an alert that fires goes on
// firing until its error stops, and a real rise still alerts.
func Test_LogPatternsRule_AcrossAPatternVersion_OnlyAlertsOnRealChanges(t *testing.T) {
	f := newFixture(t, "https://example.com/hook", newSender())
	now := time.Now().UTC().Truncate(time.Minute)
	upgrade := now.Add(-4 * time.Hour)
	logs_core.SetPatternVersionSinceForTest(upgrade)
	t.Cleanup(func() { logs_core.SetPatternVersionSinceForTest(time.Time{}) })
	const steady, broken = "level=error lease lost", "level=error disk full"
	logs_core.StoreUnderPatternVersionForTest(3, func() {
		// More retired patterns than are looked up: the small steady one stays unknown.
		for i := range 110 {
			f.storePatterns(t, upgrade.Add(-20*time.Hour), 4000, 15*time.Second,
				fmt.Sprintf("level=error retired %c%c", 'a'+i/26, 'a'+i%26))
		}
		f.storePatterns(t, upgrade.Add(-24*time.Hour), 2*24*60, 30*time.Second, steady)
		f.storePatterns(t, upgrade.Add(-30*time.Minute), 30*60, time.Second, broken)
	})
	f.storePatterns(t, upgrade, 2*3*60, 30*time.Second, steady)
	f.storePatterns(t, upgrade.Add(3*time.Hour), 600, 500*time.Millisecond, steady)
	f.storePatterns(t, upgrade, 90*60, time.Second, broken)
	rule := f.patternRule(t)

	states := f.evaluateAt(t, rule, upgrade.Add(-20*time.Minute))
	require.Len(t, states, 1)
	fingerprint := states[0].Fingerprint
	for _, minutes := range []int{-1, 1, 3, 6, 12, 25, 34, 45, 60, 85} {
		states = f.evaluateAt(t, rule, upgrade.Add(time.Duration(minutes)*time.Minute))
		require.Len(t, states, 1, "minute %d", minutes)
		require.Equal(t, fingerprint, states[0].Fingerprint, "minute %d", minutes)
		require.Equal(t, StateFiring, states[0].State, "minute %d", minutes)
	}
	require.Len(t, f.outbox(t), 1)

	states = f.evaluateAt(t, rule, upgrade.Add(100*time.Minute))
	require.Equal(t, StateResolved, states[0].State)

	firing := 0
	for _, state := range f.evaluateAt(t, rule, upgrade.Add(3*time.Hour+4*time.Minute)) {
		if state.State == StateFiring {
			firing++
			require.Contains(t, state.Labels["pattern"], "lease lost")
		}
	}
	require.Equal(t, 1, firing)
}
