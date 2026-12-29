package alerting

import (
	"database/sql/driver"
	"errors"
	"fmt"
	"maps"
	"slices"
	"sort"
	"strings"
	"time"

	"obzly/internal/storage"
	"obzly/internal/util/logger"

	"github.com/google/uuid"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

const (
	// IncidentQuietPeriod: an incident ends when it got no signal for this
	// long, and signals within it are the same incident. The correlation
	// worker uses it too, longer for monitors that run rarely
	// (ObservedSession.Quiet).
	IncidentQuietPeriod = 15 * time.Minute
	// keepEndedIncidents: how long ended incidents' notification rows are kept.
	keepEndedIncidents = 30 * 24 * time.Hour
	endIncidentsBatch  = 500

	defaultIncidentMinSignals  = 3
	defaultIncidentMinServices = 2

	// incidentAlertName is incident notifications' alertname label, which a
	// silence can match.
	incidentAlertName = "Incident"
	// incidentFingerprint starts every incident's fingerprint (claimOutbox).
	incidentFingerprint = "incident:"
)

// IncidentNotificationSettings is a project's "Notify when an incident
// opens/ends": an incident is notified once it holds MinSignals error
// signals or MinServices services.
type IncidentNotificationSettings struct {
	ProjectID   uuid.UUID  `json:"projectId"   gorm:"column:project_id;primaryKey"`
	NotifyOpen  bool       `json:"notifyOpen"  gorm:"column:notify_open"`
	NotifyEnd   bool       `json:"notifyEnd"   gorm:"column:notify_end"`
	MinSignals  int        `json:"minSignals"  gorm:"column:min_signals"`
	MinServices int        `json:"minServices" gorm:"column:min_services"`
	Severity    string     `json:"severity"    gorm:"column:severity"`
	ChannelIDs  UUIDList   `json:"channelIds"  gorm:"column:channel_ids"`
	UpdatedBy   *uuid.UUID `json:"-"           gorm:"column:updated_by"`
	UpdatedAt   *time.Time `json:"updatedAt"   gorm:"column:updated_at"`
}

func (IncidentNotificationSettings) TableName() string { return "incident_notification_settings" }

// IncidentNotificationRequest replaces a project's settings.
type IncidentNotificationRequest struct {
	NotifyOpen  bool        `json:"notifyOpen"`
	NotifyEnd   bool        `json:"notifyEnd"`
	MinSignals  int         `json:"minSignals"`
	MinServices int         `json:"minServices"`
	Severity    string      `json:"severity"`
	ChannelIDs  []uuid.UUID `json:"channelIds"`
}

// UUIDList is a JSON array of ids.
type UUIDList []uuid.UUID

func (l UUIDList) Value() (driver.Value, error) {
	if l == nil {
		l = UUIDList{}
	}
	return jsonValue(l)
}
func (l *UUIDList) Scan(value any) error { return scanJSON(value, l) }

// ObservedSession is what one scan added to a correlation session: a new
// one, or one it extended. The counts and the window are those of the added
// signals alone, so none is counted twice.
type ObservedSession struct {
	ID uuid.UUID
	// Services is every service of the session, or the monitor's name.
	Services []string
	// MonitorID is set when the session is a synthetic monitor's.
	MonitorID   string
	ErrorLogs   int
	ErrorSpans  int
	WindowStart time.Time
	WindowEnd   time.Time
	// Quiet: the session stays open this long without a signal (0:
	// IncidentQuietPeriod).
	Quiet time.Duration
}

// IncidentScope is the projects whose incidents EndQuietIncidents may end,
// and as of when.
type IncidentScope struct {
	// Behind is the projects scanned only up to an earlier time, which their
	// incidents end as of: signals after it exist that nobody has read yet, and
	// an incident going on would end and open again on every pass. Those of a
	// project with the zero time (its scan failed) are left alone.
	Behind map[uuid.UUID]time.Time
	// Only, when set, leaves out every other project: tests of several packages
	// share a database.
	Only []uuid.UUID
}

// IncidentImpactSource ranks a session's services by error signals (the
// Incidents page's impact query).
type IncidentImpactSource func(projectID, sessionID uuid.UUID) ([]ImpactedService, error)

var incidentImpact IncidentImpactSource

// SetIncidentImpactSource wires the impact query (main.go; avoids an import cycle).
func SetIncidentImpactSource(source IncidentImpactSource) { incidentImpact = source }

// incidentRecord is one notified incident: what the scanner adds to its
// session, and to other sessions that share a service while it lasts, is
// folded into one row, so it opens and ends once. QualifiedAt is when it
// crossed the thresholds.
type incidentRecord struct {
	ID          uuid.UUID  `gorm:"column:id;primaryKey"`
	ProjectID   uuid.UUID  `gorm:"column:project_id"`
	SessionID   uuid.UUID  `gorm:"column:session_id"`
	Services    ProjectIDs `gorm:"column:services"`
	SignalCount int        `gorm:"column:signal_count"`
	ErrorLogs   int        `gorm:"column:error_logs"`
	ErrorSpans  int        `gorm:"column:error_spans"`
	TopServices impactList `gorm:"column:top_services"`
	Severity    string     `gorm:"column:severity"`
	OpenedAt    time.Time  `gorm:"column:opened_at"`
	LastSeenAt  time.Time  `gorm:"column:last_seen_at"`
	EndedAt     *time.Time `gorm:"column:ended_at"`
	QualifiedAt *time.Time `gorm:"column:notified_open_at"`
	NotifiedEnd *time.Time `gorm:"column:notified_end_at"`
	CreatedAt   time.Time  `gorm:"column:created_at"`
	// MonitorID is set when the incident is a synthetic monitor's.
	MonitorID string `gorm:"column:monitor_id"`
	// QuietSeconds: it ends after this long without a signal, the longest its
	// sessions asked for.
	QuietSeconds int `gorm:"column:quiet_seconds"`
}

func (incidentRecord) TableName() string { return "incident_notifications" }

type impactList []ImpactedService

func (l impactList) Value() (driver.Value, error) {
	if l == nil {
		l = impactList{}
	}
	return jsonValue(l)
}
func (l *impactList) Scan(value any) error { return scanJSON(value, l) }

// GetIncidentNotifications is a project's settings, or the defaults (off).
func (s *Service) GetIncidentNotifications(projectID uuid.UUID) (*IncidentNotificationSettings, error) {
	settings, err := incidentSettings(storage.GetDb(), projectID)
	if err != nil {
		return nil, err
	}
	if settings == nil {
		settings = &IncidentNotificationSettings{
			ProjectID: projectID, MinSignals: defaultIncidentMinSignals, MinServices: defaultIncidentMinServices,
			Severity: SeverityHigh, ChannelIDs: UUIDList{},
		}
	}
	return settings, nil
}

// SaveIncidentNotifications replaces a project's settings (owners and admins).
func (s *Service) SaveIncidentNotifications(
	projectID uuid.UUID, request IncidentNotificationRequest, userID uuid.UUID,
) (*IncidentNotificationSettings, error) {
	request.Severity = strings.ToLower(strings.TrimSpace(request.Severity))
	if request.Severity == "" {
		request.Severity = SeverityHigh
	}
	switch {
	case !ValidSeverity(request.Severity):
		return nil, errors.New("severity must be critical, high, medium or low")
	case request.MinSignals < 1 || request.MinSignals > 100000:
		return nil, errors.New("the minimum signals must be between 1 and 100000")
	case request.MinServices < 1 || request.MinServices > 1000:
		return nil, errors.New("the minimum services must be between 1 and 1000")
	case len(request.ChannelIDs) > 20:
		return nil, errors.New("at most 20 channels")
	}
	channels, err := usableChannelIDs(storage.GetDb(), projectID, request.ChannelIDs)
	if err != nil {
		return nil, err
	}
	if len(channels) != len(uniqueIDs(request.ChannelIDs)) {
		return nil, errors.New("every channel must be available to this project")
	}
	if (request.NotifyOpen || request.NotifyEnd) && len(channels) == 0 {
		return nil, errors.New("choose at least one channel to notify")
	}
	now := time.Now().UTC()
	settings := &IncidentNotificationSettings{
		ProjectID: projectID, NotifyOpen: request.NotifyOpen, NotifyEnd: request.NotifyEnd,
		MinSignals: request.MinSignals, MinServices: request.MinServices, Severity: request.Severity,
		ChannelIDs: channels, UpdatedBy: &userID, UpdatedAt: &now,
	}
	if err := storage.GetDb().Save(settings).Error; err != nil {
		return nil, err
	}
	state := "off"
	if request.NotifyOpen || request.NotifyEnd {
		state = fmt.Sprintf("on (open %t, end %t, %d signals or %d services, %s, %d channels)", request.NotifyOpen,
			request.NotifyEnd, request.MinSignals, request.MinServices, request.Severity, len(channels))
	}
	s.audit.WriteAuditLog("Incident notifications "+state, &userID, &projectID)
	return settings, nil
}

// ObserveIncidentSessions folds what the correlation scanner just stored for
// projectID into the project's incidents and queues the opening notification
// of each that crosses its thresholds, once. A project without incident
// notifications is skipped.
//
// Signals can arrive after their incident ended here. It then goes on: with
// no second opening when nobody was told that it ended, else counted from
// zero, so that it is announced again only if it really continues.
//
// counted, when set, runs in the transaction that counts them, or alone when
// the project wants no notifications.
func ObserveIncidentSessions(
	projectID uuid.UUID, sessions []ObservedSession, now time.Time, counted func(tx *gorm.DB) error,
) error {
	if len(sessions) == 0 {
		return nil
	}
	settings, err := incidentSettings(storage.GetDb(), projectID)
	if err != nil {
		return err
	}
	if counted == nil {
		counted = func(*gorm.DB) error { return nil }
	}
	if settings == nil || (!settings.NotifyOpen && !settings.NotifyEnd) {
		return counted(storage.GetDb())
	}
	sorted := append([]ObservedSession(nil), sessions...)
	sort.Slice(sorted, func(i, j int) bool { return sorted[i].WindowStart.Before(sorted[j].WindowStart) })
	return storage.GetDb().Transaction(func(tx *gorm.DB) error {
		ids := make([]uuid.UUID, 0, len(sorted))
		var longest time.Duration
		for _, session := range sorted {
			ids = append(ids, session.ID)
			longest = max(longest, session.Quiet, IncidentQuietPeriod)
		}
		var open []*incidentRecord
		since := sorted[0].WindowStart.Add(-longest)
		if err := continuableIncidents(tx, projectID, ids, since).Find(&open).Error; err != nil {
			return err
		}
		for _, session := range sorted {
			record := matchingIncident(open, session)
			if record == nil {
				record = &incidentRecord{
					ID: uuid.New(), ProjectID: projectID, SessionID: session.ID, Services: ProjectIDs{},
					TopServices: impactList{}, Severity: settings.Severity, OpenedAt: session.WindowStart,
					LastSeenAt: session.WindowEnd, CreatedAt: now, MonitorID: session.MonitorID,
				}
				open = append(open, record)
			}
			if record.EndedAt != nil {
				record.EndedAt = nil
				if record.NotifiedEnd != nil {
					record.NotifiedEnd, record.QualifiedAt = nil, nil
					record.ErrorLogs, record.ErrorSpans, record.Services = 0, 0, ProjectIDs{}
				}
			}
			for _, service := range session.Services {
				// A renamed monitor keeps the name its incident began with.
				if !slices.Contains(record.Services, service) &&
					(session.MonitorID == "" || len(record.Services) == 0) {
					record.Services = append(record.Services, service)
				}
			}
			sort.Strings(record.Services)
			record.QuietSeconds = max(record.QuietSeconds, int(session.quiet()/time.Second))
			record.ErrorLogs += session.ErrorLogs
			record.ErrorSpans += session.ErrorSpans
			record.SignalCount = record.ErrorLogs + record.ErrorSpans
			if session.WindowEnd.After(record.LastSeenAt) {
				record.LastSeenAt = session.WindowEnd
			}
			if session.WindowStart.Before(record.OpenedAt) {
				record.OpenedAt = session.WindowStart
			}
			if record.QualifiedAt == nil && crossesThresholds(settings, record) {
				record.QualifiedAt = &now
				record.TopServices = topServices(projectID, session.ID)
				if settings.NotifyOpen {
					if err := enqueueIncident(tx, settings, record, StatusFiring, now); err != nil {
						return err
					}
				}
			}
			if err := tx.Save(record).Error; err != nil {
				return err
			}
		}
		return counted(tx)
	})
}

// EndQuietIncidents ends the incidents within scope that got no signal for
// their quiet period before asOf, queues the ending notification of those that
// were notified (when their project asks for it), and prunes old ended ones.
// now is the time it happens, later than asOf after a long pass.
func EndQuietIncidents(asOf, now time.Time, scope IncidentScope) error {
	query := quietIncidents(asOf)
	if len(scope.Behind) > 0 {
		query = query.Where("project_id NOT IN ?", slices.Collect(maps.Keys(scope.Behind)))
	}
	if len(scope.Only) > 0 {
		query = query.Where("project_id IN ?", scope.Only)
	}
	if err := endIncidents(query, now); err != nil {
		return err
	}
	for projectID, scannedTo := range scope.Behind {
		if scannedTo.IsZero() {
			continue
		}
		if err := endIncidents(quietIncidents(scannedTo).Where("project_id = ?", projectID), now); err != nil {
			return err
		}
	}
	return storage.GetDb().Exec(
		`DELETE FROM incident_notifications WHERE id IN (
			SELECT id FROM incident_notifications WHERE ended_at < ? LIMIT 1000)`,
		now.Add(-keepEndedIncidents)).Error
}

// quietIncidents also asks the stored session: when ObserveIncidentSessions
// failed, its signals are stored but last_seen_at doesn't know them, and no
// later scan reads them again.
func quietIncidents(asOf time.Time) *gorm.DB {
	return storage.GetDb().
		Where("ended_at IS NULL AND last_seen_at < ?::timestamptz - make_interval(secs => quiet_seconds)", asOf).
		Where(`NOT EXISTS (SELECT 1 FROM incident_sessions s WHERE s.id = incident_notifications.session_id
			AND s.window_end >= ?::timestamptz - make_interval(secs => incident_notifications.quiet_seconds))`, asOf)
}

func endIncidents(query *gorm.DB, now time.Time) error {
	var quiet []*incidentRecord
	if err := query.Order("last_seen_at").Limit(endIncidentsBatch).Find(&quiet).Error; err != nil {
		return err
	}
	for _, record := range quiet {
		err := storage.GetDb().Transaction(func(tx *gorm.DB) error {
			// Ended once, whichever replica gets here first.
			result := tx.Model(&incidentRecord{}).Where("id = ? AND ended_at IS NULL", record.ID).
				Update("ended_at", now)
			if result.Error != nil || result.RowsAffected == 0 {
				return result.Error
			}
			record.EndedAt = &now
			if record.QualifiedAt == nil {
				return nil
			}
			settings, err := incidentSettings(tx, record.ProjectID)
			if err != nil || settings == nil || !settings.NotifyEnd {
				return err
			}
			if err := enqueueIncident(tx, settings, record, StatusResolved, now); err != nil {
				return err
			}
			return tx.Model(&incidentRecord{}).Where("id = ?", record.ID).Update("notified_end_at", now).Error
		})
		if err != nil {
			return err
		}
	}
	return nil
}

// continuableIncidents locks and lists the project's incidents that sessions
// ids, or sessions with signals from since on, can continue. The open ones come
// first: an ended one is continued only when none is.
func continuableIncidents(tx *gorm.DB, projectID uuid.UUID, ids []uuid.UUID, since time.Time) *gorm.DB {
	return tx.Clauses(clause.Locking{Strength: "UPDATE"}).
		Where("project_id = ? AND (ended_at IS NULL OR session_id IN ? OR last_seen_at >= ?)", projectID, ids, since).
		Order("ended_at DESC NULLS FIRST, opened_at, id")
}

func incidentSettings(tx *gorm.DB, projectID uuid.UUID) (*IncidentNotificationSettings, error) {
	var settings IncidentNotificationSettings
	err := tx.Where("project_id = ?", projectID).First(&settings).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return nil, nil
	}
	return &settings, err
}

func (o ObservedSession) quiet() time.Duration {
	return max(o.Quiet, IncidentQuietPeriod)
}

// matchingIncident is the incident session belongs to: the one it opened,
// else one of the same monitor, or sharing a service, with no gap over the
// quiet period between them.
func matchingIncident(incidents []*incidentRecord, session ObservedSession) *incidentRecord {
	for _, record := range incidents {
		if record.SessionID == session.ID {
			return record
		}
	}
	for _, record := range incidents {
		if record.MonitorID != session.MonitorID {
			continue
		}
		quiet := max(time.Duration(record.QuietSeconds)*time.Second, session.quiet())
		if session.WindowStart.After(record.LastSeenAt.Add(quiet)) ||
			session.WindowEnd.Before(record.OpenedAt.Add(-quiet)) {
			continue
		}
		if session.MonitorID != "" {
			return record
		}
		for _, service := range session.Services {
			if slices.Contains(record.Services, service) {
				return record
			}
		}
	}
	return nil
}

func crossesThresholds(settings *IncidentNotificationSettings, record *incidentRecord) bool {
	return record.SignalCount >= settings.MinSignals || len(record.Services) >= settings.MinServices
}

// topServices is the session's top impacted services (at most 5); none when
// the impact query fails, which never holds the notification back.
func topServices(projectID, sessionID uuid.UUID) impactList {
	if incidentImpact == nil {
		return impactList{}
	}
	services, err := incidentImpact(projectID, sessionID)
	if err != nil {
		logger.GetLogger().Warn("incident notification: impact query failed", "sessionId", sessionID, "error", err)
		return impactList{}
	}
	if len(services) > 5 {
		services = services[:5]
	}
	return services
}

func enqueueIncident(
	tx *gorm.DB, settings *IncidentNotificationSettings, record *incidentRecord, status string, now time.Time,
) error {
	channels, err := usableChannelIDs(tx, record.ProjectID, settings.ChannelIDs)
	if err != nil || len(channels) == 0 {
		return err
	}
	n := incidentNotification(record, status)
	for _, channelID := range channels {
		item := &OutboxItem{
			ID: uuid.New(), ProjectID: record.ProjectID, ChannelID: channelID, Fingerprint: n.Fingerprint,
			Status: status, Payload: n, NextAttemptAt: now, CreatedAt: now,
		}
		if err := tx.Create(item).Error; err != nil {
			return err
		}
	}
	return nil
}

func incidentNotification(record *incidentRecord, status string) Notification {
	services := []string(record.Services)
	names := services
	if len(names) > 3 {
		names = append(append([]string{}, names[:3]...), fmt.Sprintf("+%d more", len(services)-3))
	}
	summary := fmt.Sprintf("%d error signal(s) across %d service(s)", record.SignalCount, len(services))
	if record.MonitorID != "" {
		summary = fmt.Sprintf("%d failed run(s)", record.SignalCount)
	}
	n := Notification{
		Kind: KindIncident, Status: status, Severity: normalizeSeverity(record.Severity),
		ProjectID: record.ProjectID, RuleName: "Incident: " + strings.Join(names, ", "), Source: KindIncident,
		Summary: summary,
		Labels: Labels{"alertname": incidentAlertName, "obzly_kind": KindIncident,
			"severity": normalizeSeverity(record.Severity)},
		Fingerprint: incidentFingerprint + record.ID.String(), StartsAt: record.OpenedAt,
		Incident: &IncidentDetails{
			ID: record.SessionID, Services: services, SignalCount: record.SignalCount,
			ErrorLogs: record.ErrorLogs, ErrorSpans: record.ErrorSpans, TopServices: record.TopServices,
			MonitorID: record.MonitorID,
		},
	}
	if status == StatusResolved {
		ended := record.LastSeenAt
		n.EndsAt = &ended
	}
	return n
}
