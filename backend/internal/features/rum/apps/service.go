package rum_apps

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"obzly/internal/config"
	"obzly/internal/features/audit_logs"
	rum_core "obzly/internal/features/rum/core"
	rum_usage "obzly/internal/features/rum/usage"
	system_health "obzly/internal/features/system/health"
	"obzly/internal/storage"
	"obzly/internal/util/logger"

	"github.com/google/uuid"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

type Service struct {
	audit  *audit_logs.AuditLogService
	health *system_health.Service
}

// GetApp is one web app of a project, enabled or not; ErrNotFound without one.
func GetApp(projectID, appID uuid.UUID) (*rum_core.App, error) {
	return findApp(storage.GetDb(), projectID, appID)
}

// ProjectsWithApps are the projects with a web app, disabled ones included:
// their earlier events still need summaries.
func ProjectsWithApps(ctx context.Context) ([]uuid.UUID, error) {
	var ids []uuid.UUID
	err := storage.GetDb().WithContext(ctx).Raw("SELECT DISTINCT project_id FROM rum_apps").Scan(&ids).Error
	return ids, err
}

func (s *Service) List(ctx context.Context, projectID uuid.UUID, canManage bool) (*RumAppsResponse, error) {
	var apps []*rum_core.App
	if err := storage.GetDb().WithContext(ctx).Where("project_id = ?", projectID).Order("lower(name)").
		Find(&apps).Error; err != nil {
		return nil, err
	}
	ids := make([]uuid.UUID, len(apps))
	for i, app := range apps {
		ids[i] = app.ID
	}
	usage := rum_usage.Read(ctx, ids)
	response := &RumAppsResponse{Apps: make([]RumApp, len(apps)), CanManage: canManage}
	for i, app := range apps {
		response.Apps[i] = toDTO(app, usage[app.ID])
	}
	if canManage {
		response.ClientIPWarning = s.clientIPWarning(ctx)
	}
	return response, nil
}

func (s *Service) Create(ctx context.Context, projectID, userID uuid.UUID, request AppRequest) (*RumApp, error) {
	app := defaultApp(projectID)
	if err := apply(app, request); err != nil {
		return nil, err
	}
	key, err := newKey()
	if err != nil {
		return nil, err
	}
	now := time.Now().UTC()
	app.ID, app.PublicKey, app.CreatedAt, app.UpdatedAt = uuid.New(), key, now, now

	err = storage.GetDb().WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		// Serializes creates in a project, so two at once can't pass the limit.
		if err := tx.Exec("SELECT 1 FROM projects WHERE id = ? FOR NO KEY UPDATE", projectID).Error; err != nil {
			return err
		}
		var count int64
		if err := tx.Model(&rum_core.App{}).Where("project_id = ?", projectID).Count(&count).Error; err != nil {
			return err
		}
		if count >= rum_core.MaxAppsPerProj {
			return ErrTooMany
		}
		return tx.Create(app).Error
	})
	if err != nil {
		return nil, nameTaken(err)
	}

	s.write(projectID, userID, createdMessage(app))
	if !app.RateLimitsEnabled {
		s.write(projectID, userID, rateLimitsMessage(app))
	}
	refreshLogged(ctx)
	created := toDTO(app, rum_usage.Usage{})
	return &created, nil
}

func (s *Service) Update(
	ctx context.Context, projectID, appID, userID uuid.UUID, request AppRequest,
) (*RumApp, error) {
	var before, after rum_core.App
	err := storage.GetDb().WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		app, err := findApp(tx.Clauses(clause.Locking{Strength: "UPDATE"}), projectID, appID)
		if err != nil {
			return err
		}
		before = *app
		if err := apply(app, request); err != nil {
			return err
		}
		app.UpdatedAt = time.Now().UTC()
		after = *app
		return tx.Save(app).Error
	})
	if err != nil {
		return nil, nameTaken(err)
	}

	if changed := changes(&before, &after); len(changed) > 0 {
		s.write(projectID, userID, fmt.Sprintf("RUM web app %q changed: %s", before.Name, strings.Join(changed, "; ")))
	}
	if before.RateLimitsEnabled != after.RateLimitsEnabled {
		s.write(projectID, userID, rateLimitsMessage(&after))
	}
	refreshLogged(ctx)
	updated := toDTO(&after, rum_usage.Read(ctx, []uuid.UUID{appID})[appID])
	return &updated, nil
}

// Delete removes the web app. Its events stay stored until they expire, but
// nothing can read them without the app.
func (s *Service) Delete(ctx context.Context, projectID, appID, userID uuid.UUID) error {
	var deleted []rum_core.App
	err := storage.GetDb().WithContext(ctx).Clauses(clause.Returning{}).
		Where("id = ? AND project_id = ?", appID, projectID).Delete(&deleted).Error
	if err != nil {
		return err
	}
	if len(deleted) == 0 {
		return ErrNotFound
	}
	s.write(projectID, userID, fmt.Sprintf("RUM web app %q deleted", deleted[0].Name))
	refreshLogged(ctx)
	return nil
}

// clientIPWarning is Site health's Client IPs check. A Site enrolled in a
// control plane gets visitors' addresses from it, so its own proxies don't
// matter here.
func (s *Service) clientIPWarning(ctx context.Context) *string {
	if config.GetEnv().SiteExchangeEnabled() {
		return nil
	}
	warning, err := s.health.ClientIPWarning(ctx)
	if err != nil {
		logger.GetLogger().Warn("Failed to check client IPs for the RUM web apps", "error", err)
		return nil
	}
	if warning == "" {
		return nil
	}
	return &warning
}

func (s *Service) write(projectID, userID uuid.UUID, message string) {
	s.audit.WriteAuditLog(message, &userID, &projectID)
}

func findApp(db *gorm.DB, projectID, appID uuid.UUID) (*rum_core.App, error) {
	var app rum_core.App
	err := db.Where("id = ? AND project_id = ?", appID, projectID).First(&app).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, err
	}
	return &app, nil
}

// apply puts request's settings on app and checks the result.
func apply(app *rum_core.App, request AppRequest) error {
	if request.Name != nil {
		app.Name = strings.TrimSpace(*request.Name)
	}
	if app.Name == "" || utf8.RuneCountInString(app.Name) > maxNameLength || !utf8.ValidString(app.Name) ||
		strings.ContainsFunc(app.Name, unicode.IsControl) {
		return invalidf("the name is 1 to %d characters", maxNameLength)
	}
	if request.AllowedOrigins != nil {
		origins, err := normalizeOrigins(request.AllowedOrigins)
		if err != nil {
			return err
		}
		app.AllowedOriginsRaw = rum_core.JoinList(origins)
	}
	if app.AllowedOriginsRaw == "" {
		return invalidf("enter at least one allowed site")
	}
	if request.TraceOrigins != nil {
		origins, err := normalizeOrigins(request.TraceOrigins)
		if err != nil {
			return err
		}
		// The script compares these exactly.
		if slices.ContainsFunc(origins, func(origin string) bool { return strings.Contains(origin, "*") }) {
			return invalidf("addresses for trace links can't use *")
		}
		app.TraceOriginsRaw = rum_core.JoinList(origins)
	}
	set(&app.SampleRate, request.SampleRate)
	if app.SampleRate < 1 || app.SampleRate > 100 {
		return invalidf("sessions kept is 1 to 100 percent")
	}
	set(&app.DailyLimit, request.DailyLimit)
	if app.DailyLimit < rum_core.MinDailyLimit || app.DailyLimit > rum_core.MaxDailyLimit {
		return invalidf("the daily limit is %d to %d events", rum_core.MinDailyLimit,
			rum_core.MaxDailyLimit)
	}
	set(&app.RateLimitsEnabled, request.RateLimitsEnabled)
	set(&app.TraceEnabled, request.TraceEnabled)
	set(&app.WaitForConsent, request.WaitForConsent)
	set(&app.RememberSession, request.RememberSession)
	set(&app.CountryEnabled, request.CountryEnabled)
	set(&app.Enabled, request.Enabled)
	return nil
}

func set[T any](target, value *T) {
	if value != nil {
		*target = *value
	}
}

func normalizeOrigins(raw []string) ([]string, error) {
	origins := make([]string, 0, min(len(raw), maxOrigins))
	for _, entry := range raw {
		origin, err := rum_core.NormalizeOrigin(entry)
		if err != nil {
			return nil, invalidf("%q %s", shorten(entry), err.Error())
		}
		if slices.Contains(origins, origin) {
			continue
		}
		if len(origins) == maxOrigins {
			return nil, invalidf("at most %d sites", maxOrigins)
		}
		origins = append(origins, origin)
	}
	return origins, nil
}

// createdMessage names the allowed sites and every setting that isn't the default.
func createdMessage(app *rum_core.App) string {
	usual := defaultApp(app.ProjectID)
	usual.Name, usual.AllowedOriginsRaw = app.Name, app.AllowedOriginsRaw
	settings := append([]string{"allowed sites " + strings.Join(app.AllowedOrigins(), ", ")}, changes(usual, app)...)
	return fmt.Sprintf("RUM web app %q created: %s", app.Name, strings.Join(settings, "; "))
}

// changes describes what an update changed, for the audit log. The rate limits
// get an entry of their own.
func changes(before, after *rum_core.App) []string {
	changed := []string{}
	note := func(name string, old, new any) {
		if old != new {
			changed = append(changed, fmt.Sprintf("%s %v -> %v", name, old, new))
		}
	}
	list := func(raw string) string {
		if raw == "" {
			return "none"
		}
		return strings.ReplaceAll(raw, ",", ", ")
	}
	if before.Name != after.Name {
		changed = append(changed, fmt.Sprintf("name -> %q", after.Name))
	}
	note("enabled", before.Enabled, after.Enabled)
	note("allowed sites", list(before.AllowedOriginsRaw), list(after.AllowedOriginsRaw))
	note("sessions kept (percent)", before.SampleRate, after.SampleRate)
	note("daily limit", before.DailyLimit, after.DailyLimit)
	note("trace links", before.TraceEnabled, after.TraceEnabled)
	note("trace link addresses", list(before.TraceOriginsRaw), list(after.TraceOriginsRaw))
	note("wait for consent", before.WaitForConsent, after.WaitForConsent)
	note("remember session", before.RememberSession, after.RememberSession)
	note("country", before.CountryEnabled, after.CountryEnabled)
	return changed
}

func rateLimitsMessage(app *rum_core.App) string {
	if app.RateLimitsEnabled {
		return fmt.Sprintf("RUM rate limits turned on for web app %q", app.Name)
	}
	return fmt.Sprintf("RUM rate limits turned off for web app %q: no events per second, daily or address limit",
		app.Name)
}

func invalidf(format string, args ...any) error {
	return &InvalidError{fmt.Sprintf(format, args...)}
}

func newKey() (string, error) {
	random := make([]byte, 16)
	if _, err := rand.Read(random); err != nil {
		return "", fmt.Errorf("failed to create a web app key: %w", err)
	}
	return rum_core.KeyPrefix + hex.EncodeToString(random), nil
}

func nameTaken(err error) error {
	if strings.Contains(err.Error(), "idx_rum_apps_project_name") {
		return ErrNameTaken
	}
	return err
}

func shorten(text string) string {
	const limit = 100
	if utf8.RuneCountInString(text) <= limit {
		return text
	}
	return string([]rune(text)[:limit]) + "..."
}

func toDTO(app *rum_core.App, usage rum_usage.Usage) RumApp {
	return RumApp{
		ID: app.ID, Name: app.Name, PublicKey: app.PublicKey, AllowedOrigins: app.AllowedOrigins(),
		SampleRate: app.SampleRate, RateLimitsEnabled: app.RateLimitsEnabled, DailyLimit: app.DailyLimit,
		TraceEnabled: app.TraceEnabled, TraceOrigins: app.TraceOrigins(), WaitForConsent: app.WaitForConsent,
		RememberSession: app.RememberSession, CountryEnabled: app.CountryEnabled, Enabled: app.Enabled,
		CreatedAt: app.CreatedAt.UTC(), UpdatedAt: app.UpdatedAt.UTC(), LastEventAt: usage.LastEventAt,
		EventsToday: usage.EventsToday, BytesToday: usage.BytesToday, RefusedToday: usage.RefusedToday,
	}
}
