package posture

import (
	"context"
	"fmt"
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

func Test_CoverageAlert_FiresForConnectionsThatNeedAPermissionOrWentStale(t *testing.T) {
	f := newFixture(t, "Posture coverage alert")
	rule := f.coverageRule(t)
	samples := func(at time.Time) []alerting.SourceSample {
		t.Helper()
		found, err := f.service.EvaluateRule(context.Background(), rule, at)
		require.NoError(t, err)
		return found
	}
	run := func(region, source, result, reason string) spec.PostureRun {
		return spec.PostureRun{Account: "111122223333", Region: region, Standard: "aws-fsbp", Source: source,
			Result: result, Reason: reason}
	}
	f.send(t, f.batch(testNow.Add(-2*time.Hour), []spec.PostureRun{
		run("eu-west-1", spec.PostureSourceNative, spec.PostureRunNotEnabled, "Security Hub not enabled"),
		run("eu-west-1", spec.PostureSourceBaseline, spec.PostureRunOK, ""),
		run("us-east-1", spec.PostureSourceNative, spec.PostureRunNeedsPermission, "securityhub:DescribeHub denied"),
		run("us-east-1", spec.PostureSourceBaseline, spec.PostureRunOK, ""),
	}))
	assert.Empty(t, samples(testNow), "a native service that is off is a choice, and the baseline covers us-east-1")

	f.send(t, f.batch(testNow.Add(-90*time.Minute), []spec.PostureRun{
		run("sa-east-1", spec.PostureSourceNative, spec.PostureRunNotEnabled, spec.PostureBlockedReason),
		run("sa-east-1", spec.PostureSourceBaseline, spec.PostureRunNotEnabled, spec.PostureBlockedReason),
	}))
	assert.Empty(t, samples(testNow), "no permission opens a region the Organization blocks")
	for _, action := range f.actions(t).Actions {
		assert.NotContains(t, action.Scopes, "111122223333/sa-east-1", "nothing to do there")
	}

	f.send(t, f.batch(testNow.Add(-time.Hour), []spec.PostureRun{
		run("eu-west-1", spec.PostureSourceBaseline, spec.PostureRunNeedsPermission, "ec2:DescribeInstances denied"),
		run("us-east-1", spec.PostureSourceBaseline, spec.PostureRunNeedsPermission, "ec2:DescribeInstances denied"),
	}))
	found := samples(testNow)
	require.Len(t, found, 1, "one per connection, however many scopes")
	assert.Equal(t, "needs_permission", found[0].Labels["state"])
	assert.Equal(t, "Contoso-Prod", found[0].Notes["connection"])
	assert.Equal(
		t,
		"needs a permission (ec2:DescribeInstances denied), regions or subscriptions not read: 2",
		found[0].Notes["problem"],
	)
	assert.Greater(t, found[0].Value, rule.Threshold)
	assert.LessOrEqual(t, 1.0, rule.Threshold, "a v1.3.10 worker's findings series are 1: they never fire this rule")

	found = samples(testNow.Add(73 * time.Hour))
	require.Len(t, found, 1)
	assert.Equal(t, "stale", found[0].Labels["state"])
	assert.Empty(t, samples(testNow.Add(15*24*time.Hour)), "a deleted connection doesn't alert forever")
}

func Test_CoverageAlert_IsKeptWithTheFindingAlerts_AndAddedToProjectsThatHadThem(t *testing.T) {
	f := newFixture(t, "Posture coverage rule")
	key := coverageRulePrefix + f.project.String()
	rule := f.coverageRule(t)
	require.Len(t, rule.ChannelIDs, 1)

	// As v1.3.10 left it: settings and the finding rule only.
	require.NoError(t, alerting.DeleteManagedRule(key))
	require.NoError(t, f.service.maintain(context.Background()))
	added, err := alerting.ManagedRuleByKey(key)
	require.NoError(t, err)
	require.NotNil(t, added)
	assert.Equal(t, rule.ChannelIDs, added.ChannelIDs)

	f.setAlerts(t, []uuid.UUID{})
	gone, err := alerting.ManagedRuleByKey(key)
	require.NoError(t, err)
	assert.Nil(t, gone, "no channels, no alerts")
	require.NoError(t, f.service.maintain(context.Background()))
	gone, err = alerting.ManagedRuleByKey(key)
	require.NoError(t, err)
	assert.Nil(t, gone)
}

// coverageRule turns the project's posture alerts on and returns the coverage rule.
func (f *fixture) coverageRule(t *testing.T) *alerting.AlertRule {
	t.Helper()
	channel := &alerting.NotificationChannel{ID: uuid.New(), Name: "posture-" + uuid.NewString()[:8],
		Kind: alerting.ChannelWebhook, Source: "local", AllProjects: true, CreatedAt: testNow, UpdatedAt: testNow}
	require.NoError(t, storage.GetDb().Create(channel).Error)
	t.Cleanup(func() { storage.GetDb().Delete(&alerting.NotificationChannel{}, "id = ?", channel.ID) })
	f.setAlerts(t, []uuid.UUID{channel.ID})
	rule, err := alerting.ManagedRuleByKey(coverageRulePrefix + f.project.String())
	require.NoError(t, err)
	require.NotNil(t, rule)
	return rule
}

func (f *fixture) setAlerts(t *testing.T, channels []uuid.UUID) {
	t.Helper()
	test_utils.MakePutRequest(t, f.router, fmt.Sprintf("/api/v1/projects/%s/posture-alerts", f.project), f.auth,
		AlertSettingsDTO{ChannelIDs: channels, MinSeverity: spec.SeverityHigh}, http.StatusOK)
}
