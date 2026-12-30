package alerting

import (
	"context"
	"errors"
	"time"

	"obzly/internal/storage"

	"github.com/google/uuid"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

type repository struct {
	// onlyProject, when set, limits claimOutbox and dueRules to one project's rows.
	// Tests set it: both are otherwise global, so tests sharing a database took or
	// crowded out each other's notifications, and evaluated each other's rules.
	onlyProject uuid.UUID
}

// Rules

func (r *repository) saveRule(rule *AlertRule) error {
	return storage.GetDb().Transaction(func(tx *gorm.DB) error { return saveRuleTx(tx, rule) })
}

// saveRuleTx saves rule and replaces its channels, inside tx.
func saveRuleTx(tx *gorm.DB, rule *AlertRule) error {
	if err := tx.Save(rule).Error; err != nil {
		return err
	}
	if err := tx.Where("rule_id = ?", rule.ID).Delete(&ruleChannel{}).Error; err != nil {
		return err
	}
	for _, channelID := range rule.ChannelIDs {
		if err := tx.Create(&ruleChannel{RuleID: rule.ID, ChannelID: channelID}).Error; err != nil {
			return err
		}
	}
	return nil
}

func (r *repository) rule(projectID, ruleID uuid.UUID) (*AlertRule, error) {
	var rule AlertRule
	if err := storage.GetDb().Where("project_id = ? AND id = ?", projectID, ruleID).First(&rule).Error; err != nil {
		return nil, err
	}
	return &rule, r.attachChannels([]*AlertRule{&rule})
}

func (r *repository) rules(projectID uuid.UUID) ([]*AlertRule, error) {
	var rules []*AlertRule
	if err := storage.GetDb().Where("project_id = ?", projectID).Order("name").Find(&rules).Error; err != nil {
		return nil, err
	}
	return rules, r.attachChannels(rules)
}

// dueRules are the enabled rules whose interval has passed at now.
func (r *repository) dueRules(now time.Time) ([]*AlertRule, error) {
	var rules []*AlertRule
	query := storage.GetDb().
		Where("enabled AND (last_eval_at IS NULL OR last_eval_at + interval_seconds * interval '1 second' <= ?)", now)
	if r.onlyProject != uuid.Nil {
		query = query.Where("project_id = ?", r.onlyProject)
	}
	if err := query.Find(&rules).Error; err != nil {
		return nil, err
	}
	return rules, r.attachChannels(rules)
}

// activeStates is rule's pending and firing alerts.
func (r *repository) activeStates(ruleID uuid.UUID) ([]*AlertState, error) {
	var states []*AlertState
	err := storage.GetDb().
		Where("rule_id = ? AND state <> ?", ruleID, StateResolved).
		Order("active_at").
		Find(&states).
		Error
	return states, err
}

// claimRule moves a rule's last_eval_at from previous to at, only if no
// other runner has moved it since; whether this caller got the rule.
func (r *repository) claimRule(ruleID uuid.UUID, previous *time.Time, at time.Time) (bool, error) {
	result := storage.GetDb().Exec(
		"UPDATE alert_rules SET last_eval_at = ? WHERE id = ? AND last_eval_at IS NOT DISTINCT FROM ?",
		at, ruleID, previous,
	)
	return result.RowsAffected == 1, result.Error
}

// postponeRule leaves rule due as it was when read, with reason as its error,
// unless another runner moved its last_eval_at on from evalAt meanwhile.
func (r *repository) postponeRule(rule *AlertRule, evalAt *time.Time, reason string) error {
	return storage.GetDb().Exec(
		"UPDATE alert_rules SET last_eval_at = ?, last_error = ? WHERE id = ? AND last_eval_at IS NOT DISTINCT FROM ?",
		rule.LastEvalAt, reason, rule.ID, evalAt,
	).Error
}

func (r *repository) deleteRule(projectID, ruleID uuid.UUID) (bool, error) {
	result := storage.GetDb().Where("project_id = ? AND id = ?", projectID, ruleID).Delete(&AlertRule{})
	return result.RowsAffected > 0, result.Error
}

type ruleChannel struct {
	RuleID    uuid.UUID `gorm:"column:rule_id;primaryKey"`
	ChannelID uuid.UUID `gorm:"column:channel_id;primaryKey"`
}

func (ruleChannel) TableName() string { return "alert_rule_channels" }

func (r *repository) attachChannels(rules []*AlertRule) error {
	if len(rules) == 0 {
		return nil
	}
	ids := make([]uuid.UUID, len(rules))
	byID := make(map[uuid.UUID]*AlertRule, len(rules))
	for i, rule := range rules {
		ids[i] = rule.ID
		byID[rule.ID] = rule
		rule.ChannelIDs = []uuid.UUID{}
	}
	var links []ruleChannel
	if err := storage.GetDb().Where("rule_id IN ?", ids).Find(&links).Error; err != nil {
		return err
	}
	for _, link := range links {
		byID[link.RuleID].ChannelIDs = append(byID[link.RuleID].ChannelIDs, link.ChannelID)
	}
	return nil
}

// Channels

func (r *repository) saveChannel(channel *NotificationChannel) error {
	return storage.GetDb().Save(channel).Error
}

// availableTo narrows a query to the channels projectID may use.
func availableTo(query *gorm.DB, projectID uuid.UUID) *gorm.DB {
	return query.Where("all_projects OR project_ids @> ?::jsonb", `["`+projectID.String()+`"]`)
}

func (r *repository) channel(projectID, channelID uuid.UUID) (*NotificationChannel, error) {
	var channel NotificationChannel
	err := availableTo(storage.GetDb().Where("id = ?", channelID), projectID).First(&channel).Error
	return &channel, err
}

func (r *repository) channels(projectID uuid.UUID) ([]*NotificationChannel, error) {
	var channels []*NotificationChannel
	err := availableTo(storage.GetDb(), projectID).Order("name").Find(&channels).Error
	return channels, err
}

func (r *repository) allChannels() ([]*NotificationChannel, error) {
	var channels []*NotificationChannel
	err := storage.GetDb().Order("lower(name)").Find(&channels).Error
	return channels, err
}

// ruleCounts is how many alert rules use each channel.
func (r *repository) ruleCounts() (map[uuid.UUID]int, error) {
	var rows []struct {
		ChannelID uuid.UUID
		Count     int
	}
	err := storage.GetDb().Table("alert_rule_channels").Select("channel_id, count(*) AS count").
		Group("channel_id").Scan(&rows).Error
	counts := make(map[uuid.UUID]int, len(rows))
	for _, row := range rows {
		counts[row.ChannelID] = row.Count
	}
	return counts, err
}

func (r *repository) channelByID(channelID uuid.UUID) (*NotificationChannel, error) {
	var channel NotificationChannel
	err := storage.GetDb().Where("id = ?", channelID).First(&channel).Error
	return &channel, err
}

func (r *repository) deleteChannel(channelID uuid.UUID) (bool, error) {
	result := storage.GetDb().Where("id = ?", channelID).Delete(&NotificationChannel{})
	return result.RowsAffected > 0, result.Error
}

// countChannels is how many of ids projectID may use.
func (r *repository) countChannels(projectID uuid.UUID, ids []uuid.UUID) (int64, error) {
	if len(ids) == 0 {
		return 0, nil
	}
	var count int64
	err := availableTo(storage.GetDb().Model(&NotificationChannel{}).Where("id IN ?", ids), projectID).
		Count(&count).Error
	return count, err
}

// States

func (r *repository) projectStates(projectID uuid.UUID) ([]*AlertState, error) {
	var states []*AlertState
	err := storage.GetDb().
		Where("rule_id IN (SELECT id FROM alert_rules WHERE project_id = ?)", projectID).
		Order("state, active_at DESC").Find(&states).Error
	return states, err
}

// Silences

func (r *repository) saveSilence(silence *Silence) error {
	return storage.GetDb().Create(silence).Error
}

func (r *repository) silences(projectID uuid.UUID) ([]*Silence, error) {
	var silences []*Silence
	err := storage.GetDb().Where("project_id = ? AND ends_at > ?", projectID, time.Now().UTC()).
		Order("ends_at").Find(&silences).Error
	return silences, err
}

func (r *repository) activeSilences(projectID uuid.UUID, at time.Time) ([]*Silence, error) {
	var silences []*Silence
	err := storage.GetDb().Where("project_id = ? AND starts_at <= ? AND ends_at > ?", projectID, at, at).
		Find(&silences).Error
	return silences, err
}

// silence is one of the project's silences, or nil.
func (r *repository) silence(projectID, silenceID uuid.UUID) (*Silence, error) {
	var silence Silence
	err := storage.GetDb().Where("project_id = ? AND id = ?", projectID, silenceID).First(&silence).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return nil, nil
	}
	return &silence, err
}

// expireSilence writes only the window, so a concurrent edit of anything
// else is kept.
func (r *repository) expireSilence(silence *Silence) error {
	return storage.GetDb().Model(&Silence{}).Where("project_id = ? AND id = ?", silence.ProjectID, silence.ID).
		Updates(map[string]any{"starts_at": silence.StartsAt, "ends_at": silence.EndsAt}).Error
}

func (r *repository) deleteSilence(projectID, silenceID uuid.UUID) (bool, error) {
	result := storage.GetDb().Where("project_id = ? AND id = ?", projectID, silenceID).Delete(&Silence{})
	return result.RowsAffected > 0, result.Error
}

// Outbox

// claimOutbox takes up to limit notifications due now, oldest first, and
// leases them until leaseUntil: no other dispatcher sees them before then,
// and the claim is committed before anything is sent.
//
// An incident's notifications go to a channel one after another: the next one
// waits until the one before was sent or given up. A pass that reads an outage
// already over queues its opening and its ending together, and a pager told of
// the end first would keep the incident open.
func (r *repository) claimOutbox(limit int, now, leaseUntil time.Time) ([]*OutboxItem, error) {
	var items []*OutboxItem
	err := storage.GetDb().Transaction(func(tx *gorm.DB) error {
		query := tx.Clauses(clause.Locking{Strength: "UPDATE", Options: "SKIP LOCKED"}).
			Where("sent_at IS NULL AND failed_at IS NULL AND next_attempt_at <= ?", now)
		query = query.Where(`(fingerprint NOT LIKE ? OR NOT EXISTS (
			SELECT 1 FROM notification_outbox earlier
			WHERE earlier.channel_id = notification_outbox.channel_id
				AND earlier.fingerprint = notification_outbox.fingerprint
				AND earlier.created_at < notification_outbox.created_at
				AND earlier.sent_at IS NULL AND earlier.failed_at IS NULL))`, incidentFingerprint+"%")
		if r.onlyProject != uuid.Nil {
			query = query.Where("project_id = ?", r.onlyProject)
		}
		err := query.Order("next_attempt_at").Limit(limit).Find(&items).Error
		if err != nil || len(items) == 0 {
			return err
		}
		ids := make([]uuid.UUID, len(items))
		for i, item := range items {
			ids[i] = item.ID
		}
		return tx.Model(&OutboxItem{}).Where("id IN ?", ids).
			Updates(map[string]any{"next_attempt_at": leaseUntil, "group_open": false}).Error
	})
	return items, err
}

func (r *repository) updateOutbox(id uuid.UUID, updates map[string]any) error {
	return storage.GetDb().Model(&OutboxItem{}).Where("id = ?", id).Updates(updates).Error
}

// pruneOutbox deletes up to limit notifications sent or given up before
// before; how many it deleted.
func (r *repository) pruneOutbox(ctx context.Context, before time.Time, limit int) (int64, error) {
	result := storage.GetDb().WithContext(ctx).Exec(`DELETE FROM notification_outbox WHERE id IN (
		SELECT id FROM notification_outbox WHERE sent_at < ? OR failed_at < ? LIMIT ?)`, before, before, limit)
	return result.RowsAffected, result.Error
}
