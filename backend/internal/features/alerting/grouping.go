package alerting

import (
	"errors"
	"regexp"
	"slices"
	"time"

	"github.com/google/uuid"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

const (
	// groupInterval: alerts joining or leaving a group that was just notified wait up to
	// this long, so a spreading problem sends one message every two minutes at most.
	groupInterval = 2 * time.Minute
	// maxListedAlerts: how many alerts a template sees; .MoreAlerts counts the rest.
	maxListedAlerts = 20
)

// groupFields are the template fields that show a group; a template without them would
// hide every alert but the first, so its channel gets one message per alert.
var groupFields = regexp.MustCompile(`\.(Alerts|AlertCount)\b`)

// GroupedAlert is one alert of a grouped notification.
type GroupedAlert struct {
	Labels      Labels     `json:"labels"`
	Value       float64    `json:"value"`
	Severity    string     `json:"severity,omitempty"`
	Fingerprint string     `json:"fingerprint"`
	StartsAt    time.Time  `json:"startsAt"`
	EndsAt      *time.Time `json:"endsAt,omitempty"`
}

// enqueueAll queues the notifications of one evaluation: firing and resolved are the
// alerts that need one, lastNotified when the rule last notified of a still firing alert,
// othersFiring whether any alert is still firing.
func (e *Evaluator) enqueueAll(
	tx *gorm.DB, rule *AlertRule, firing, resolved []*AlertState, lastNotified time.Time, othersFiring bool,
	now time.Time,
) error {
	if len(firing)+len(resolved) == 0 || len(rule.ChannelIDs) == 0 {
		return nil
	}
	grouping, err := groupingChannels(tx, rule)
	if err != nil {
		return err
	}
	firingDue, resolvedDue := now, now
	if held := lastNotified.Add(groupInterval); !lastNotified.IsZero() && held.After(now) {
		firingDue = held
	}
	if othersFiring {
		resolvedDue = now.Add(groupInterval)
	}
	for _, channelID := range rule.ChannelIDs {
		if !grouping[channelID] {
			if err := enqueueEach(tx, rule, channelID, StatusFiring, firing, now); err != nil {
				return err
			}
			if err := enqueueEach(tx, rule, channelID, StatusResolved, resolved, now); err != nil {
				return err
			}
			continue
		}
		if err := enqueueGroup(tx, rule, channelID, StatusFiring, firing, firingDue, now); err != nil {
			return err
		}
		if err := enqueueGroup(tx, rule, channelID, StatusResolved, resolved, resolvedDue, now); err != nil {
			return err
		}
	}
	return nil
}

func enqueueEach(
	tx *gorm.DB, rule *AlertRule, channelID uuid.UUID, status string, states []*AlertState, now time.Time,
) error {
	for _, state := range states {
		if err := createOutboxItem(tx, rule, channelID, notificationOf(rule, state, status), now); err != nil {
			return err
		}
	}
	return nil
}

// groupingChannels are the rule's channels that get one message per group. PagerDuty
// keeps one incident per alert (an alert joining an open incident wouldn't page), and a
// webhook without a template its one-alert JSON body.
func groupingChannels(tx *gorm.DB, rule *AlertRule) (map[uuid.UUID]bool, error) {
	grouping := map[uuid.UUID]bool{}
	if !rule.GroupAlerts {
		return grouping, nil
	}
	var channels []*NotificationChannel
	if err := tx.Where("id IN ?", rule.ChannelIDs).Find(&channels).Error; err != nil {
		return nil, err
	}
	for _, channel := range channels {
		if channel.Kind == ChannelPagerDuty {
			continue
		}
		// An unreadable template falls back to the built-in one, as delivery does.
		tpl, _, _ := effectiveTemplate(channel.Kind, channel.TemplateOverride, channel.TemplateSubject,
			channel.TemplateBody)
		grouping[channel.ID] = groupFields.MatchString(tpl.Body)
	}
	return grouping, nil
}

// enqueueGroup adds states to the channel's open message of this status, or starts one
// due at due. An alert leaves the open message of the other status: what it did since
// replaces what was never sent.
func enqueueGroup(
	tx *gorm.DB, rule *AlertRule, channelID uuid.UUID, status string, states []*AlertState, due, now time.Time,
) error {
	if len(states) == 0 {
		return nil
	}
	alerts := make([]GroupedAlert, len(states))
	changed := make(map[string]bool, len(states))
	for i, state := range states {
		alerts[i] = groupedAlert(rule, state)
		changed[state.Fingerprint] = true
	}
	opposite := StatusResolved
	if status == StatusResolved {
		opposite = StatusFiring
	}
	stale, err := openGroup(tx, rule.ID, channelID, opposite)
	if err != nil {
		return err
	}
	if stale != nil {
		kept := withoutAlerts(stale.Payload.Alerts, changed)
		switch {
		case len(kept) == 0:
			err = tx.Delete(stale).Error
		case len(kept) < len(stale.Payload.Alerts):
			err = tx.Model(stale).Update("payload", groupNotification(rule, opposite, kept)).Error
		}
		if err != nil {
			return err
		}
	}

	open, err := openGroup(tx, rule.ID, channelID, status)
	if err != nil {
		return err
	}
	if open == nil {
		item := newOutboxItem(rule, channelID, groupNotification(rule, status, alerts), now)
		item.NextAttemptAt, item.GroupOpen = due, due.After(now)
		return tx.Create(item).Error
	}
	alerts = append(withoutAlerts(open.Payload.Alerts, changed), alerts...)
	if due.After(open.NextAttemptAt) {
		due = open.NextAttemptAt
	}
	return tx.Model(open).Updates(map[string]any{
		"payload": groupNotification(rule, status, alerts), "next_attempt_at": due,
	}).Error
}

// openGroup locks the channel's message still collecting alerts of status, or is nil. The
// dispatcher closes a message as it claims it.
func openGroup(tx *gorm.DB, ruleID, channelID uuid.UUID, status string) (*OutboxItem, error) {
	var item OutboxItem
	err := tx.Clauses(clause.Locking{Strength: "UPDATE"}).
		Where("rule_id = ? AND channel_id = ? AND status = ? AND group_open", ruleID, channelID, status).
		Order("created_at").First(&item).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return nil, nil
	}
	return &item, err
}

func withoutAlerts(alerts []GroupedAlert, fingerprints map[string]bool) []GroupedAlert {
	return slices.DeleteFunc(slices.Clone(alerts), func(alert GroupedAlert) bool {
		return fingerprints[alert.Fingerprint]
	})
}

func groupedAlert(rule *AlertRule, state *AlertState) GroupedAlert {
	return GroupedAlert{
		Labels: state.Labels, Value: state.Value, Severity: notificationSeverity(rule, state.Labels),
		Fingerprint: state.Fingerprint, StartsAt: state.ActiveAt, EndsAt: state.ResolvedAt,
	}
}

func groupNotification(rule *AlertRule, status string, alerts []GroupedAlert) Notification {
	ruleID := rule.ID
	return regroup(Notification{
		Status: status, ProjectID: rule.ProjectID, RuleID: &ruleID, RuleName: rule.Name, Source: rule.Source,
		Summary: rule.Summary, Comparison: rule.Comparison, Threshold: rule.Threshold, Kind: KindAlert,
		RuleDescription: rule.Description,
	}, alerts)
}

// regroup is n about alerts: its own labels are the ones they share, its severity the
// highest, its start the earliest. About one alert it reads as that alert's notification.
func regroup(n Notification, alerts []GroupedAlert) Notification {
	first := alerts[0]
	n.Alerts, n.Severity, n.Measured = alerts, first.Severity, first.Value
	n.StartsAt, n.EndsAt, n.Fingerprint = first.StartsAt, first.EndsAt, ""
	n.Labels = Labels{}
	for name, value := range first.Labels {
		if !slices.ContainsFunc(alerts, func(other GroupedAlert) bool { return other.Labels[name] != value }) {
			n.Labels[name] = value
		}
	}
	for _, alert := range alerts[1:] {
		if severityRank(alert.Severity) > severityRank(n.Severity) {
			n.Severity = alert.Severity
		}
		if alert.StartsAt.Before(n.StartsAt) {
			n.StartsAt = alert.StartsAt
		}
		if alert.EndsAt != nil && (n.EndsAt == nil || alert.EndsAt.After(*n.EndsAt)) {
			n.EndsAt = alert.EndsAt
		}
	}
	if len(alerts) == 1 {
		n.Fingerprint = first.Fingerprint
	}
	return n
}

// unsilenced is n without its silenced alerts; false when none is left.
func unsilenced(silences []*Silence, n Notification) (Notification, bool) {
	if len(n.Alerts) == 0 {
		return n, !silenced(silences, n.Labels)
	}
	kept := slices.DeleteFunc(slices.Clone(n.Alerts), func(alert GroupedAlert) bool {
		return silenced(silences, alert.Labels)
	})
	switch len(kept) {
	case 0:
		return n, false
	case len(n.Alerts):
		return n, true
	}
	return regroup(n, kept), true
}

func notificationOf(rule *AlertRule, state *AlertState, status string) Notification {
	n := groupNotification(rule, status, []GroupedAlert{groupedAlert(rule, state)})
	n.Alerts = nil
	return n
}

func createOutboxItem(tx *gorm.DB, rule *AlertRule, channelID uuid.UUID, n Notification, now time.Time) error {
	return tx.Create(newOutboxItem(rule, channelID, n, now)).Error
}

func newOutboxItem(rule *AlertRule, channelID uuid.UUID, n Notification, now time.Time) *OutboxItem {
	return &OutboxItem{
		ID: uuid.New(), ProjectID: rule.ProjectID, ChannelID: channelID, RuleID: n.RuleID,
		Fingerprint: n.Fingerprint, Status: n.Status, Payload: n, NextAttemptAt: now, CreatedAt: now,
	}
}
