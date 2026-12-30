package projects_repositories

import (
	"context"
	"time"

	projects_models "obzly/internal/features/projects/models"
	"obzly/internal/storage"

	"github.com/google/uuid"
	"gorm.io/gorm/clause"
)

type RetentionPolicyRepository struct{}

func (r *RetentionPolicyRepository) ListByProject(projectID uuid.UUID) ([]projects_models.RetentionPolicy, error) {
	return r.ListByProjectContext(context.Background(), projectID)
}

func (r *RetentionPolicyRepository) ListByProjectContext(
	ctx context.Context,
	projectID uuid.UUID,
) ([]projects_models.RetentionPolicy, error) {
	var policies []projects_models.RetentionPolicy
	err := storage.GetDb().WithContext(ctx).Where("project_id = ?", projectID).Find(&policies).Error
	return policies, err
}

func (r *RetentionPolicyRepository) ListAll() ([]projects_models.RetentionPolicy, error) {
	var policies []projects_models.RetentionPolicy
	err := storage.GetDb().Find(&policies).Error
	return policies, err
}

// Upsert writes policies, replacing each project's existing row per signal.
func (r *RetentionPolicyRepository) Upsert(policies []projects_models.RetentionPolicy) error {
	if len(policies) == 0 {
		return nil
	}
	now := time.Now().UTC()
	for i := range policies {
		policies[i].UpdatedAt = now
	}
	return storage.GetDb().Clauses(clause.OnConflict{
		Columns: []clause.Column{{Name: "project_id"}, {Name: "signal"}},
		DoUpdates: clause.AssignmentColumns([]string{
			"retention_days", "rollup_days", "sample_rate", "slow_ms", "sample_rules", "updated_at",
		}),
	}).Create(&policies).Error
}

// LogSampleCounts is what a rule did, by LogSampleRule.Key.
type LogSampleCounts struct {
	RuleKey          string
	Matched, Removed int64
	OlderPattern     bool
	LastAt           time.Time
}

// LogSampleCounts sums what projectID's log sampling rules did since since
// (ingestion.Tracker writes them, per hour).
func (r *RetentionPolicyRepository) LogSampleCounts(projectID uuid.UUID, since time.Time) ([]LogSampleCounts, error) {
	var counts []LogSampleCounts
	err := storage.GetDb().Raw(`
		SELECT rule_key, sum(matched)::bigint AS matched, sum(removed)::bigint AS removed,
			bool_or(older_pattern) AS older_pattern, max(last_at) AS last_at
		FROM log_sampling_counts
		WHERE project_id = ? AND hour >= ?
		GROUP BY rule_key`, projectID, since).Scan(&counts).Error
	return counts, err
}
