package projects_services

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"obzly/internal/features/audit_logs"
	projects_models "obzly/internal/features/projects/models"
	projects_repositories "obzly/internal/features/projects/repositories"
	users_models "obzly/internal/features/users/models"

	"github.com/google/uuid"
	"golang.org/x/sync/singleflight"
)

var (
	ErrRetentionPolicyForbidden = errors.New("insufficient permissions to change retention policies")
	ErrRetentionPolicyNotFound  = errors.New("insufficient permissions to view project")
)

const (
	// logRulesTTL: how long ingest reuses a project's log sampling rules; a
	// change reaches every replica within it.
	logRulesTTL = 30 * time.Second
	// logRulesTimeout, logRulesRetry: a hung database held every log request
	// (each on its own pool connection) until it answered, warm replicas too
	// once the rules expired. A failed read now keeps the last rules (none:
	// keep everything) and is retried after logRulesRetry.
	logRulesTimeout = 3 * time.Second
	logRulesRetry   = 10 * time.Second
	// sampleStatsWindow: how far back sampling counts are summed.
	sampleStatsWindow = 24 * time.Hour
	// maxAuditedRules, maxAuditedPattern keep an audit entry readable.
	maxAuditedRules   = 20
	maxAuditedPattern = 120
)

// RetentionPolicyService manages per-signal retention and sampling.
type RetentionPolicyService struct {
	projectService  *ProjectService
	repository      *projects_repositories.RetentionPolicyRepository
	auditLogService *audit_logs.AuditLogService
	logger          *slog.Logger
	logRules        sync.Map // uuid.UUID -> cachedLogRules
	logRulesReads   singleflight.Group
}

type cachedLogRules struct {
	rules   projects_models.LogSampleRules
	fetched time.Time
}

// GetRetentionPolicies is a project's policy for every signal, defaults
// where none is set; any project member may read them.
func (s *RetentionPolicyService) GetRetentionPolicies(
	projectID uuid.UUID, user *users_models.User,
) ([]projects_models.RetentionPolicy, error) {
	canAccess, _, err := s.projectService.CanUserAccessProject(projectID, user)
	if err != nil {
		return nil, err
	}
	if !canAccess {
		return nil, ErrRetentionPolicyNotFound
	}
	bySignal, err := s.PoliciesFor(projectID)
	if err != nil {
		return nil, err
	}
	policies := make([]projects_models.RetentionPolicy, 0, len(projects_models.Signals))
	for _, signal := range projects_models.Signals {
		policy := bySignal[signal]
		if len(policy.SampleRules) > 0 {
			policy.SampleStats = s.sampleStats(projectID, policy.SampleRules)
		}
		policies = append(policies, policy)
	}
	return policies, nil
}

// sampleStats is what each of rules did in the last 24 hours, for those that
// matched any log; none when the counts can't be read, which must not keep
// anyone from the policies.
func (s *RetentionPolicyService) sampleStats(
	projectID uuid.UUID, rules projects_models.LogSampleRules,
) []projects_models.LogSampleStats {
	counts, err := s.repository.LogSampleCounts(projectID, time.Now().UTC().Add(-sampleStatsWindow).Truncate(time.Hour))
	if err != nil {
		s.logger.Warn("Failed to read log sampling counts",
			slog.String("projectId", projectID.String()), slog.String("error", err.Error()))
		return nil
	}
	byKey := make(map[string]projects_repositories.LogSampleCounts, len(counts))
	for _, count := range counts {
		byKey[count.RuleKey] = count
	}
	stats := []projects_models.LogSampleStats{}
	for _, rule := range rules {
		if count, ok := byKey[rule.Key()]; ok {
			delete(byKey, rule.Key()) // a second rule for the same logs never matches
			stats = append(stats, projects_models.LogSampleStats{
				Service: rule.Service, Level: rule.Level, Pattern: rule.Pattern, Matched: count.Matched,
				Removed: count.Removed, OlderPattern: count.OlderPattern, LastMatchedAt: count.LastAt.UTC(),
			})
		}
	}
	return stats
}

// SetRetentionPolicies replaces the given signals' policies; project
// owners and admins only.
func (s *RetentionPolicyService) SetRetentionPolicies(
	projectID uuid.UUID, policies []projects_models.RetentionPolicy, user *users_models.User,
) ([]projects_models.RetentionPolicy, error) {
	canManage, err := s.projectService.CanUserManageProject(projectID, user)
	if err != nil {
		return nil, err
	}
	if !canManage {
		return nil, ErrRetentionPolicyForbidden
	}
	seen := map[string]bool{}
	signals := make([]string, 0, len(policies))
	for i := range policies {
		policies[i].ProjectID = projectID
		if policies[i].SampleRules == nil {
			policies[i].SampleRules = projects_models.LogSampleRules{}
		}
		if err := policies[i].Validate(); err != nil {
			return nil, err
		}
		if seen[policies[i].Signal] {
			return nil, fmt.Errorf("signal %q given twice", policies[i].Signal)
		}
		seen[policies[i].Signal] = true
		signals = append(signals, policies[i].Signal)
	}
	before, err := s.PoliciesFor(projectID)
	if err != nil {
		return nil, err
	}
	if err := s.repository.Upsert(policies); err != nil {
		return nil, fmt.Errorf("failed to save retention policies: %w", err)
	}
	s.logRules.Delete(projectID)
	message := "Retention policies updated: " + strings.Join(signals, ", ")
	for _, policy := range policies {
		if policy.Signal == projects_models.SignalLogs {
			message += describeRuleChanges(before[policy.Signal].SampleRules, policy.SampleRules)
		}
	}
	s.auditLogService.WriteAuditLog(message, &user.ID, &projectID)
	return s.GetRetentionPolicies(projectID, user)
}

// LogSampleRules is projectID's log sampling rules for ingest, cached for
// logRulesTTL; the last rules read (none: keep everything) when they can't
// be read.
func (s *RetentionPolicyService) LogSampleRules(projectID uuid.UUID) projects_models.LogSampleRules {
	var cached cachedLogRules
	if value, ok := s.logRules.Load(projectID); ok {
		cached, _ = value.(cachedLogRules)
		if time.Since(cached.fetched) < logRulesTTL {
			return cached.rules
		}
	}
	rules, _, _ := s.logRulesReads.Do(projectID.String(), func() (any, error) {
		ctx, cancel := context.WithTimeout(context.Background(), logRulesTimeout)
		defer cancel()
		stored, err := s.repository.ListByProjectContext(ctx, projectID)
		if err != nil {
			retryAt := time.Now().UTC().Add(logRulesRetry - logRulesTTL)
			s.logRules.Store(projectID, cachedLogRules{rules: cached.rules, fetched: retryAt})
			return cached.rules, nil
		}
		rules := withDefaults(projectID, stored)[projects_models.SignalLogs].SampleRules
		s.logRules.Store(projectID, cachedLogRules{rules: rules, fetched: time.Now().UTC()})
		return rules, nil
	})
	result, _ := rules.(projects_models.LogSampleRules)
	return result
}

// PoliciesFor is projectID's policy per signal, defaults filled in, for
// background work (no permission check).
func (s *RetentionPolicyService) PoliciesFor(projectID uuid.UUID) (map[string]projects_models.RetentionPolicy, error) {
	stored, err := s.repository.ListByProject(projectID)
	if err != nil {
		return nil, fmt.Errorf("failed to read retention policies: %w", err)
	}
	return withDefaults(projectID, stored), nil
}

// AllPolicies is every project's policies by project id, defaults filled
// in for the projects that have any; a project without one gets
// DefaultRetentionPolicy from PolicyOf.
func (s *RetentionPolicyService) AllPolicies() (map[uuid.UUID]map[string]projects_models.RetentionPolicy, error) {
	stored, err := s.repository.ListAll()
	if err != nil {
		return nil, fmt.Errorf("failed to read retention policies: %w", err)
	}
	byProject := map[uuid.UUID][]projects_models.RetentionPolicy{}
	for _, policy := range stored {
		byProject[policy.ProjectID] = append(byProject[policy.ProjectID], policy)
	}
	result := make(map[uuid.UUID]map[string]projects_models.RetentionPolicy, len(byProject))
	for projectID, policies := range byProject {
		result[projectID] = withDefaults(projectID, policies)
	}
	return result, nil
}

// PolicyOf is signal's policy for projectID from an AllPolicies result.
func PolicyOf(
	all map[uuid.UUID]map[string]projects_models.RetentionPolicy, projectID uuid.UUID, signal string,
) projects_models.RetentionPolicy {
	if policy, ok := all[projectID][signal]; ok {
		return policy
	}
	return projects_models.DefaultRetentionPolicy(projectID, signal)
}

func withDefaults(
	projectID uuid.UUID, stored []projects_models.RetentionPolicy,
) map[string]projects_models.RetentionPolicy {
	bySignal := make(map[string]projects_models.RetentionPolicy, len(projects_models.Signals))
	for _, signal := range projects_models.Signals {
		bySignal[signal] = projects_models.DefaultRetentionPolicy(projectID, signal)
	}
	for _, policy := range stored {
		bySignal[policy.Signal] = policy
	}
	return bySignal
}

// describeRuleChanges says which log sampling rules a save added, removed or
// changed ("" for none): what a rule dropped can't be brought back, so the
// audit log must tell who set it.
func describeRuleChanges(before, after projects_models.LogSampleRules) string {
	first := func(rules projects_models.LogSampleRules) map[string]projects_models.LogSampleRule {
		byKey := make(map[string]projects_models.LogSampleRule, len(rules))
		for _, rule := range rules {
			if _, ok := byKey[rule.Key()]; !ok {
				byKey[rule.Key()] = rule
			}
		}
		return byKey
	}
	old, current := first(before), first(after)
	var changes []string
	var keptBefore, keptAfter []string
	for _, rule := range after {
		key := rule.Key()
		if _, ok := current[key]; !ok {
			continue
		}
		delete(current, key)
		previous, existed := old[key]
		switch {
		case !existed:
			changes = append(changes, "added rule "+describeRule(rule)+" (keep "+percent(rule.Rate)+")")
		case previous.Rate != rule.Rate:
			changes = append(changes, "changed rule "+describeRule(rule)+" (keep "+percent(previous.Rate)+
				" to "+percent(rule.Rate)+")")
		}
		if existed {
			keptAfter = append(keptAfter, key)
		}
	}
	remaining := first(after)
	for _, rule := range before {
		key := rule.Key()
		if _, ok := old[key]; !ok {
			continue
		}
		delete(old, key)
		if _, ok := remaining[key]; ok {
			keptBefore = append(keptBefore, key)
			continue
		}
		changes = append(changes, "removed rule "+describeRule(rule)+" (kept "+percent(rule.Rate)+")")
	}
	if !slices.Equal(keptBefore, keptAfter) {
		changes = append(changes, "changed the order of the rules")
	}
	if len(changes) == 0 {
		return ""
	}
	if more := len(changes) - maxAuditedRules; more > 0 {
		changes = append(changes[:maxAuditedRules], fmt.Sprintf("and %d more", more))
	}
	return "; " + strings.Join(changes, "; ")
}

func describeRule(rule projects_models.LogSampleRule) string {
	parts := []string{"any service", "any level"}
	if rule.Service != "" {
		parts[0] = "service " + strconv.Quote(rule.Service)
	}
	if rule.Level != "" {
		parts[1] = "level " + rule.Level
	}
	if rule.Pattern != "" {
		text := []rune(rule.PatternText)
		if len(text) > maxAuditedPattern {
			text = append(text[:maxAuditedPattern], '…')
		}
		parts = append(parts, "pattern "+rule.Pattern+" "+strconv.Quote(string(text)))
	}
	return strings.Join(parts, ", ")
}

func percent(rate float64) string {
	return strconv.FormatFloat(rate*100, 'g', 6, 64) + "%"
}
