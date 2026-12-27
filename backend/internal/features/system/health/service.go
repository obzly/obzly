package system_health

import (
	"context"
	"errors"
	"slices"
	"sync"
	"time"

	"obzly/internal/cache"
	"obzly/internal/config"
	"obzly/internal/features/alerting"
	audit_logs "obzly/internal/features/audit_logs"
	metrics_ingester "obzly/internal/features/metrics/ingester"
	projects_services "obzly/internal/features/projects/services"
	system_integrity "obzly/internal/features/system/integrity"
	users_models "obzly/internal/features/users/models"
	"obzly/internal/storage"
	"obzly/internal/util/leaderlock"
	"obzly/internal/util/logger"

	"github.com/google/uuid"
	"gorm.io/gorm/clause"
)

const (
	cacheFor = 15 * time.Second
	// labelIndexCacheFor: counting a large index reads all of it.
	labelIndexCacheFor = 30 * time.Minute
	ruleSyncInterval   = 5 * time.Minute

	ruleName    = "Site health"
	ruleSummary = "Obzly's own health check on this Site needs attention. See Settings → Health."
	ruleEvery   = 60
	ruleFor     = 300
	ruleRepeat  = 12 * 3600
)

var (
	ErrInvalidAlertMode = errors.New("mode must be all, custom or none")
	ErrUnusableChannel  = errors.New("a chosen channel doesn't exist, isn't available to all projects or is set " +
		"not to get Obzly health alerts")
	ErrNoAlerts = errors.New("a control plane evaluates no alert rules; set this on each Site")
)

type Service struct {
	projectService  *projects_services.ProjectService
	auditLogService *audit_logs.AuditLogService

	mu       sync.Mutex
	checks   []Check
	replicas []Replica
	checked  time.Time

	indexMu      sync.Mutex
	indexShare   float64
	indexFull    int
	indexChecked time.Time
}

// Health is this deployment's checks, at most cacheFor old.
func (s *Service) Health() (*Response, error) {
	checks, replicas, checked, err := s.run(time.Now().UTC())
	if err != nil {
		return nil, err
	}
	env := config.GetEnv()
	response := &Response{
		Status: worst(checks), ServiceMode: string(env.ServiceMode), Version: env.AppVersion,
		CheckedAt: checked, Checks: checks, Replicas: replicas,
	}
	if !env.ServiceMode.IsControlPlane() {
		if response.Alerts, err = s.alertSettings(); err != nil {
			return nil, err
		}
	}
	return response, nil
}

// ClientIPWarning is what the Client IPs check found and what to do about it,
// "" when it is ok. It reads the replicas' reports only, not every check.
func (s *Service) ClientIPWarning(ctx context.Context) (string, error) {
	f := &facts{now: time.Now().UTC()}
	if err := storage.GetDb().WithContext(ctx).Where("reported_at >= ?", f.now.Add(-replicaForgottenAfter)).
		Find(&f.replicas).Error; err != nil {
		return "", err
	}
	check := proxiesCheck(f)
	if check.Status == StatusOK {
		return "", nil
	}
	return check.Detail + ". " + check.Hint, nil
}

// SaveAlertSettings chooses the channels the Site health alert goes to.
func (s *Service) SaveAlertSettings(user *users_models.User, request AlertSettingsRequest) (*AlertSettings, error) {
	if config.GetEnv().ServiceMode.IsControlPlane() {
		return nil, ErrNoAlerts
	}
	switch request.Mode {
	case AlertModeAll, AlertModeNone:
		request.ChannelIDs = nil
	case AlertModeCustom:
		project, err := s.projectService.EnsureSystemProject()
		if err != nil {
			return nil, err
		}
		usable, err := healthChannels(project.ID, request.ChannelIDs)
		if err != nil {
			return nil, err
		}
		if len(usable) == 0 || slices.ContainsFunc(request.ChannelIDs, func(id uuid.UUID) bool {
			return !slices.Contains(usable, id)
		}) {
			return nil, ErrUnusableChannel
		}
		request.ChannelIDs = usable
	default:
		return nil, ErrInvalidAlertMode
	}
	saved := settings{
		ID:         1,
		AlertMode:  request.Mode,
		ChannelIDs: request.ChannelIDs,
		UpdatedBy:  &user.ID,
		UpdatedAt:  time.Now().UTC(),
	}
	if err := storage.GetDb().Clauses(clause.OnConflict{UpdateAll: true}).Create(&saved).Error; err != nil {
		return nil, err
	}
	if err := s.SyncRule(); err != nil {
		return nil, err
	}
	s.auditLogService.WriteAuditLog("Site health alerts changed: "+request.Mode+" channels", &user.ID, nil)
	return s.alertSettings()
}

// StartRuleSync keeps the Site health rule and its channels current: a channel added
// later joins by itself.
func (s *Service) StartRuleSync(ctx context.Context) {
	go func() {
		ticker := time.NewTicker(ruleSyncInterval)
		defer ticker.Stop()
		for {
			_, err := leaderlock.RunExclusive(ctx, cache.GetCache(), "site-health-rule-sync", time.Minute,
				func(context.Context) error { return s.SyncRule() })
			if err != nil {
				logger.GetLogger().Error("Site health rule sync failed", "error", err)
			}
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
			}
		}
	}()
}

// SyncRule creates the Site health rule, or updates it when its channels changed.
func (s *Service) SyncRule() error {
	project, err := s.projectService.EnsureSystemProject()
	if err != nil {
		return err
	}
	current, err := readSettings()
	if err != nil {
		return err
	}
	var channels []uuid.UUID
	switch current.AlertMode {
	case AlertModeAll:
		choices, err := alerting.ChannelChoices(project.ID)
		if err != nil {
			return err
		}
		for _, choice := range choices {
			if choice.HealthAlerts {
				channels = append(channels, choice.ID)
			}
		}
	case AlertModeCustom:
		if channels, err = healthChannels(project.ID, current.ChannelIDs); err != nil {
			return err
		}
	}
	existing, err := alerting.ManagedRuleByKey(alerting.ManagedBySiteHealth)
	if err != nil {
		return err
	}
	if existing != nil && existing.ProjectID == project.ID && existing.Summary == ruleSummary &&
		sameIDs(existing.ChannelIDs, channels) {
		return nil
	}
	return alerting.SaveManagedRule(&alerting.ManagedRule{
		Key: alerting.ManagedBySiteHealth, ProjectID: project.ID, Name: ruleName, Summary: ruleSummary,
		Source: alerting.SourceSiteHealth, Comparison: ">=", Threshold: 1, Severity: alerting.SeverityMedium,
		IntervalSeconds: ruleEvery, ForSeconds: ruleFor, RepeatSeconds: ruleRepeat, ChannelIDs: channels,
	})
}

// EvaluateRule is the site_health alert source: a series per check, 0 ok, 1 warning,
// 2 critical; 0 for a quiet one too.
func (s *Service) EvaluateRule(
	_ context.Context, _ *alerting.AlertRule, now time.Time,
) ([]alerting.SourceSample, error) {
	checks, _, _, err := s.run(now)
	if err != nil {
		return nil, err
	}
	samples := make([]alerting.SourceSample, 0, len(checks))
	for _, check := range checks {
		severity := alerting.SeverityMedium
		if check.Status == StatusCritical {
			severity = alerting.SeverityCritical
		}
		value := float64(statusRank(check.Status))
		if check.Quiet {
			value = 0
		}
		samples = append(samples, alerting.SourceSample{
			Labels: alerting.Labels{"check": check.Title}, Value: value,
			Notes: alerting.Labels{"severity": severity, "detail": check.Detail},
		})
	}
	return samples, nil
}

func (s *Service) run(now time.Time) ([]Check, []Replica, time.Time, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if age := now.Sub(s.checked); s.checks != nil && age >= 0 && age < cacheFor {
		return s.checks, s.replicas, s.checked, nil
	}
	f, err := s.gather(now)
	if err != nil {
		return nil, nil, time.Time{}, err
	}
	s.checks, s.replicas, s.checked = evaluate(f), f.replicas, now
	return s.checks, s.replicas, s.checked, nil
}

func (s *Service) gather(now time.Time) (*facts, error) {
	env := config.GetEnv()
	f := &facts{
		now: now, controlPlane: env.ServiceMode.IsControlPlane(),
		objectStorage: env.ObjectStorageURL != "", jetStream: env.UsesJetStream(), replicas: []Replica{},
		bufferMaxAge: env.IngestL0MaxAge,
	}
	db := storage.GetDb()
	// A replica gone this long has been replaced, or was scaled away with its node.
	if err := db.Delete(&Replica{}, "reported_at < ?", now.Add(-replicaForgottenAfter)).Error; err != nil {
		return nil, err
	}
	if err := db.Order("service_mode, instance").Find(&f.replicas).Error; err != nil {
		return nil, err
	}
	if f.controlPlane {
		return f, nil
	}
	if f.objectStorage {
		var pending struct {
			Count  int64
			Oldest *time.Time
		}
		err := db.Raw(`SELECT count(*) AS count, min(created_at) AS oldest FROM stream_segments
			WHERE uploaded_at IS NULL`).Scan(&pending).Error
		if err != nil {
			return nil, err
		}
		f.pendingUploads, f.oldestPendingUpload = pending.Count, pending.Oldest
		audit, err := system_integrity.Latest()
		if err != nil {
			return nil, err
		}
		if audit != nil {
			f.auditFinished, f.auditSampled, f.auditMissing = &audit.FinishedAt, audit.Sampled, audit.Failed
		}
	}
	if err := db.Raw(`SELECT count(*) FROM notification_outbox WHERE failed_at > ?`, now.Add(-time.Hour)).
		Scan(&f.failedNotifications).Error; err != nil {
		return nil, err
	}
	var err error
	f.labelIndexShare, f.labelIndexFull, err = s.labelIndex(now)
	return f, err
}

func (s *Service) labelIndex(now time.Time) (float64, int, error) {
	s.indexMu.Lock()
	defer s.indexMu.Unlock()
	if !s.indexChecked.IsZero() && now.Sub(s.indexChecked) < labelIndexCacheFor {
		return s.indexShare, s.indexFull, nil
	}
	share, full, err := metrics_ingester.LabelIndexUsage()
	if err != nil {
		return 0, 0, err
	}
	s.indexShare, s.indexFull, s.indexChecked = share, full, now
	return share, full, nil
}

func (s *Service) alertSettings() (*AlertSettings, error) {
	project, err := s.projectService.EnsureSystemProject()
	if err != nil {
		return nil, err
	}
	current, err := readSettings()
	if err != nil {
		return nil, err
	}
	choices, err := alerting.ChannelChoices(project.ID)
	if err != nil {
		return nil, err
	}
	chosen := []uuid.UUID(current.ChannelIDs)
	if chosen == nil {
		chosen = []uuid.UUID{}
	}
	return &AlertSettings{Mode: current.AlertMode, ChannelIDs: chosen, Channels: choices}, nil
}

// healthChannels are those of ids the Site health alert may go to: usable by the system
// project and not set against health alerts.
func healthChannels(projectID uuid.UUID, ids []uuid.UUID) ([]uuid.UUID, error) {
	choices, err := alerting.ChannelChoices(projectID)
	if err != nil {
		return nil, err
	}
	allowed := []uuid.UUID{}
	for _, choice := range choices {
		if choice.HealthAlerts && slices.Contains(ids, choice.ID) {
			allowed = append(allowed, choice.ID)
		}
	}
	return allowed, nil
}

func readSettings() (settings, error) {
	var rows []settings
	if err := storage.GetDb().Limit(1).Find(&rows).Error; err != nil {
		return settings{}, err
	}
	if len(rows) == 0 {
		return settings{AlertMode: AlertModeAll}, nil
	}
	return rows[0], nil
}

func sameIDs(a, b []uuid.UUID) bool {
	return len(a) == len(b) && !slices.ContainsFunc(a, func(id uuid.UUID) bool { return !slices.Contains(b, id) })
}
