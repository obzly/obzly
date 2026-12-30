package posture

import (
	"context"
	"fmt"
	"slices"
	"time"

	"github.com/google/uuid"

	"obzly/internal/features/alerting"
	"obzly/internal/storage"
	"obzly/internal/synthetics/spec"
)

const (
	coverageRulePrefix = alerting.ManagedByCloudPosturePrefix + "coverage:"
	// forgottenAfter: a connection not read for this long was turned off, not broken.
	forgottenAfter = 14 * 24 * time.Hour
	// A worker of the previous version takes this rule for a findings rule, whose series are 1:
	// they stay under this one's threshold.
	coverageThreshold = 1
	coverageValue     = 2
)

// saveCoverageRule keeps the alert on connections whose posture is stale or needs a permission,
// on the channels of the finding alerts.
func saveCoverageRule(projectID uuid.UUID, channels []uuid.UUID) error {
	key := coverageRulePrefix + projectID.String()
	if len(channels) == 0 {
		return alerting.DeleteManagedRule(key)
	}
	return alerting.SaveManagedRule(&alerting.ManagedRule{
		Key: key, ProjectID: projectID, Name: "Cloud posture not read", Source: alerting.SourceCloudPosture,
		Comparison: ">", Threshold: coverageThreshold, IntervalSeconds: alertInterval,
		Labels:     alerting.Labels{"source": "posture"},
		Severity:   alerting.SeverityMedium,
		Summary:    "Cloud posture of {{ $labels.connection }}: {{ $labels.problem }}",
		ChannelIDs: channels,
	})
}

// addCoverageRules gives projects that had finding alerts before this rule existed theirs.
func addCoverageRules(ctx context.Context) error {
	var settings []alertSettings
	if err := storage.GetDb().WithContext(ctx).Find(&settings).Error; err != nil {
		return err
	}
	if len(settings) == 0 {
		return nil
	}
	keys, err := alerting.ManagedRuleKeys(coverageRulePrefix)
	if err != nil {
		return err
	}
	for _, row := range settings {
		if len(row.ChannelIDs) == 0 || keys[coverageRulePrefix+row.ProjectID.String()] {
			continue
		}
		if err := saveCoverageRule(row.ProjectID, row.ChannelIDs); err != nil {
			return err
		}
	}
	return nil
}

// coverageSamples is a series per connection that needs a permission, as of its latest refresh,
// or has not been refreshed for staleAfter. A native service that is off is a choice, and a scope
// the baseline covers instead is covered: neither alerts.
func coverageSamples(ctx context.Context, projectID uuid.UUID, now time.Time) ([]alerting.SourceSample, error) {
	var runs []scopeRun
	if err := storage.GetDb().WithContext(ctx).Omit("passed", "failed").Where("project_id = ?", projectID).
		Order("connection_id, account, region, standard, source").Find(&runs).Error; err != nil {
		return nil, err
	}
	latest := map[uuid.UUID]scopeRun{}
	for _, run := range runs {
		if run.ScannedAt.After(latest[run.ConnectionID].ScannedAt) {
			latest[run.ConnectionID] = run
		}
	}
	covered := map[string]bool{}
	for _, run := range runs {
		if run.Result == spec.PostureRunOK && run.ScannedAt.Equal(latest[run.ConnectionID].ScannedAt) {
			covered[run.ConnectionID.String()+"|"+scopeKey(run.Account, run.Region)] = true
		}
	}
	denied := map[uuid.UUID][]string{}
	reasons := map[uuid.UUID]string{}
	var order []uuid.UUID
	for _, run := range runs {
		if !slices.Contains(order, run.ConnectionID) {
			order = append(order, run.ConnectionID)
		}
		scope := scopeKey(run.Account, run.Region)
		if run.Result != spec.PostureRunNeedsPermission || !run.ScannedAt.Equal(latest[run.ConnectionID].ScannedAt) ||
			covered[run.ConnectionID.String()+"|"+scope] || slices.Contains(denied[run.ConnectionID], scope) {
			continue
		}
		denied[run.ConnectionID] = append(denied[run.ConnectionID], scope)
		if reasons[run.ConnectionID] == "" {
			reasons[run.ConnectionID] = run.Reason
		}
	}
	var samples []alerting.SourceSample
	for _, id := range order {
		last := latest[id]
		state, problem := "", ""
		switch age := now.Sub(last.ScannedAt); {
		case age > forgottenAfter:
			continue
		case age > staleAfter:
			state = "stale"
			problem = fmt.Sprintf("last read %s, its findings may be out of date", readAt(last.ScannedAt))
		case len(denied[id]) > 0:
			state = "needs_permission"
			problem = fmt.Sprintf("needs a permission (%s), regions or subscriptions not read: %d",
				reasons[id], len(denied[id]))
		default:
			continue
		}
		samples = append(samples, alerting.SourceSample{Value: coverageValue,
			Labels: alerting.Labels{"severity": alerting.SeverityMedium, "connection_id": id.String(), "state": state},
			Notes:  alerting.Labels{"connection": last.ConnectionName, "problem": problem}})
	}
	return samples, nil
}
