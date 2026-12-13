package alerting

import (
	"context"
	"fmt"
	"testing"
	"time"

	"obzly/internal/storage"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// slackFixture is a fixture whose channel is Slack, and a rule that groups.
func slackFixture(t *testing.T) (*fixture, *receiver, *AlertRule) {
	rec := newReceiver(t)
	f := newFixture(t, rec.server.URL, loopbackSender(t))
	f.channel.Kind = ChannelSlack
	require.NoError(t, storage.GetDb().Save(f.channel).Error)
	rule := f.rule(t, "vector(1)", 0, 0)
	rule.GroupAlerts = true
	require.NoError(t, storage.GetDb().Save(rule).Error)
	return f, rec, rule
}

func (f *fixture) dispatch(t *testing.T) {
	t.Helper()
	_, err := f.dispatcher.dispatchOnce(context.Background())
	require.NoError(t, err)
}

func seriesOf(name string) sample {
	return sample{labels: Labels{"service_name": name, "env": "production"}, value: 1}
}

func Test_Grouping_AlertsOfOneEvaluation_SendOneMessage(t *testing.T) {
	f, rec, rule := slackFixture(t)
	var samples []sample
	for i := range 25 {
		samples = append(samples, seriesOf(fmt.Sprintf("svc-%02d", i)))
	}

	f.advanceWith(t, rule, samples...)
	f.dispatch(t)

	payloads := rec.payloads()
	require.Len(t, payloads, 1)
	text := slackText(t, payloads[0])
	assert.Contains(t, text, "(25 alerts)")
	assert.Contains(t, text, "`service_name=svc-")
	assert.Contains(t, text, "and 5 more")
	assert.Contains(t, text, "`env=production`", "shared labels are shown once")
}

func Test_Grouping_AlertsJoiningSoonAfter_WaitAndGoOutTogether(t *testing.T) {
	f, rec, rule := slackFixture(t)
	f.advanceWith(t, rule, seriesOf("a"))
	f.dispatch(t)
	require.Len(t, rec.payloads(), 1, "the first alert isn't held")

	f.clock = f.clock.Add(30 * time.Second)
	f.advanceWith(t, rule, seriesOf("a"), seriesOf("b"))
	f.clock = f.clock.Add(30 * time.Second)
	f.advanceWith(t, rule, seriesOf("a"), seriesOf("b"), seriesOf("c"))
	f.dispatch(t)
	require.Len(t, rec.payloads(), 1, "held: the group was just notified")

	f.clock = f.clock.Add(groupInterval)
	f.dispatch(t)
	payloads := rec.payloads()
	require.Len(t, payloads, 2)
	text := slackText(t, payloads[1])
	assert.Contains(t, text, "(2 alerts)")
	assert.Contains(t, text, "service_name=b")
	assert.Contains(t, text, "service_name=c")
}

func Test_Grouping_LastAlertResolving_SendsHeldResolvesAtOnce(t *testing.T) {
	f, rec, rule := slackFixture(t)
	f.advanceWith(t, rule, seriesOf("a"), seriesOf("b"))
	f.dispatch(t)

	f.clock = f.clock.Add(10 * time.Second)
	f.advanceWith(t, rule, seriesOf("b"))
	f.dispatch(t)
	require.Len(t, rec.payloads(), 1, "one of two resolved: held")

	f.clock = f.clock.Add(10 * time.Second)
	f.advanceWith(t, rule)
	f.dispatch(t)
	payloads := rec.payloads()
	require.Len(t, payloads, 2)
	text := slackText(t, payloads[1])
	assert.Contains(t, text, "[RESOLVED]")
	assert.Contains(t, text, "(2 alerts)")
}

func Test_Grouping_HeldAlertThatResolves_LeavesTheFiringMessage(t *testing.T) {
	f, rec, rule := slackFixture(t)
	f.advanceWith(t, rule, seriesOf("a"))
	f.dispatch(t)
	f.clock = f.clock.Add(10 * time.Second)
	f.advanceWith(t, rule, seriesOf("a"), seriesOf("b"))
	f.clock = f.clock.Add(10 * time.Second)
	f.advanceWith(t, rule, seriesOf("a"))

	f.clock = f.clock.Add(2 * groupInterval)
	f.dispatch(t)
	payloads := rec.payloads()
	require.Len(t, payloads, 2, "only that b fired and recovered")
	assert.Contains(t, slackText(t, payloads[1]), "[RESOLVED]")
}

func Test_Grouping_SilencedAlerts_AreLeftOutOfTheMessage(t *testing.T) {
	f, rec, rule := slackFixture(t)
	f.advanceWith(t, rule, seriesOf("a"), seriesOf("b"), seriesOf("c"))
	require.NoError(t, f.repo.saveSilence(&Silence{
		ID: rule.ID, ProjectID: f.projectID, Matchers: Matchers{{Name: "service_name", Value: "b|c", Regex: true}},
		StartsAt: f.clock.Add(-time.Minute), EndsAt: f.clock.Add(time.Hour), CreatedAt: f.clock,
	}))
	f.dispatch(t)

	payloads := rec.payloads()
	require.Len(t, payloads, 1)
	text := slackText(t, payloads[0])
	assert.Contains(t, text, "service_name=a")
	assert.NotContains(t, text, "service_name=b")
	assert.NotContains(t, text, "alerts)", "one alert left reads as a single alert")
}

func Test_Grouping_WebhookAndPagerDuty_KeepOneMessagePerAlert(t *testing.T) {
	for _, kind := range []string{ChannelWebhook, ChannelPagerDuty} {
		f, _, rule := slackFixture(t)
		f.channel.Kind = kind
		require.NoError(t, storage.GetDb().Save(f.channel).Error)
		f.advanceWith(t, rule, seriesOf("a"), seriesOf("b"))

		var items []*OutboxItem
		require.NoError(t, storage.GetDb().Where("rule_id = ?", rule.ID).Find(&items).Error)
		assert.Len(t, items, 2, kind)
		for _, item := range items {
			assert.NotEmpty(t, item.Fingerprint)
			assert.Empty(t, item.Payload.Alerts)
		}
	}
}

func Test_Grouping_TemplateWithoutAlerts_KeepsOneMessagePerAlert(t *testing.T) {
	f, rec, rule := slackFixture(t)
	f.channel.TemplateOverride, f.channel.TemplateBody = true, `{{.Rule.Name}} {{label .Labels "service_name"}}`
	require.NoError(t, storage.GetDb().Save(f.channel).Error)
	f.advanceWith(t, rule, seriesOf("a"), seriesOf("b"))
	f.dispatch(t)
	assert.Len(t, rec.payloads(), 2)
}

func Test_Advance_NoteChanges_KeepTheAlertAndWorseSeverityNotifiesAgain(t *testing.T) {
	f, rec, rule := slackFixture(t)
	check := func(severity, detail string) sample {
		return sample{
			labels: Labels{"check": "uploads"},
			value:  1,
			notes:  Labels{"severity": severity, "detail": detail},
		}
	}
	f.advanceWith(t, rule, check("warning", "waiting 16 min"))
	f.dispatch(t)
	f.clock = f.clock.Add(5 * time.Minute)
	f.advanceWith(t, rule, check("warning", "waiting 21 min"))
	f.dispatch(t)
	require.Len(t, rec.payloads(), 1, "a changed detail is the same alert")

	f.clock = f.clock.Add(5 * time.Minute)
	f.advanceWith(t, rule, check("critical", "waiting 61 min"))
	f.dispatch(t)
	payloads := rec.payloads()
	require.Len(t, payloads, 2)
	assert.Contains(t, slackText(t, payloads[1]), "[FIRING]")

	var states []*AlertState
	require.NoError(t, storage.GetDb().Where("rule_id = ?", rule.ID).Find(&states).Error)
	require.Len(t, states, 1)
	assert.Equal(t, "waiting 61 min", states[0].Labels["detail"])
}
