// Package rum_core is what the parts of real user monitoring share: the web app
// model, the stored field names and the limits. See docs/RUM.md.
package rum_core

import (
	"strings"
	"time"

	"github.com/google/uuid"
)

// Event types, stored as event_name "rum.<type>".
const (
	EventView    = "view"
	EventVitals  = "vitals"
	EventError   = "error"
	EventRequest = "request"
	EventLeave   = "leave"

	EventNamePrefix = "rum."
)

// Stored fields of an event (logs schema, stream logs_core.StreamRUM). Absent
// means not measured; a reader must never show it as 0.
const (
	FieldApp            = "rum_app"
	FieldSession        = "session_id"
	FieldView           = "view_id"
	FieldPage           = "page"
	FieldNav            = "nav_type"
	FieldBrowser        = "browser"
	FieldBrowserVersion = "browser_version"
	FieldOS             = "os"
	FieldDevice         = "device"
	FieldCountry        = "country"
	FieldRelease        = "release"

	FieldLoadMs      = "load_ms"
	FieldLCP         = "lcp_ms"
	FieldINP         = "inp_ms"
	FieldCLS         = "cls"
	FieldFCP         = "fcp_ms"
	FieldTTFB        = "ttfb_ms"
	FieldLCPTTFB     = "lcp_ttfb_ms"
	FieldLCPDelay    = "lcp_delay_ms"
	FieldLCPLoad     = "lcp_load_ms"
	FieldLCPRender   = "lcp_render_ms"
	FieldLCPElement  = "lcp_element"
	FieldErrorKind   = "error_kind"
	FieldErrorName   = "error_name"
	FieldErrorGroup  = "error_group"
	FieldErrorStack  = "error_stack"
	FieldMethod      = "method"
	FieldURL         = "url"
	FieldStatus      = "status"
	FieldDurationMs  = "duration_ms"
	FieldTraceID     = "trace_id"
	FieldServiceName = "service_name"
)

const (
	KeyPrefix = "obz_rum_"

	MaxBodyBytes   = 64 << 10
	MaxEvents      = 50
	MaxEventAge    = time.Hour
	MaxEventAhead  = time.Minute
	MaxAppsPerProj = 20

	AppEventsPerSecond = 100
	AppEventsBurst     = 500
	DefaultDailyLimit  = 2_000_000
	MinDailyLimit      = 1_000
	MaxDailyLimit      = 1_000_000_000
	// DailyBytesPerEvent times the daily limit is what an app may store a day,
	// as encoded rows: far over a usual event, far under the largest.
	DailyBytesPerEvent = 2 << 10

	// All web apps with their rate limits off together, per Site replica. More
	// would slow down searches of the project's logs, which share their queue.
	SiteEventsPerSecond = 10_000
	SiteEventsBurst     = 20_000
	// One of them can't take it all from the others.
	SiteAppEventsPerSecond = SiteEventsPerSecond * 8 / 10
	SiteAppEventsBurst     = SiteEventsBurst * 8 / 10

	RawRetentionDays     = 14
	SummaryRetentionDays = 90
)

// App is one website that sends visitor data. Its key is public: it can only
// send events for this app, so it is stored readable to show the snippet again.
type App struct {
	ID                uuid.UUID `gorm:"column:id;primaryKey"`
	ProjectID         uuid.UUID `gorm:"column:project_id"`
	Name              string    `gorm:"column:name"`
	PublicKey         string    `gorm:"column:public_key"`
	AllowedOriginsRaw string    `gorm:"column:allowed_origins"`
	SampleRate        int       `gorm:"column:sample_rate"`
	RateLimitsEnabled bool      `gorm:"column:rate_limits_enabled"`
	DailyLimit        int64     `gorm:"column:daily_limit"`
	TraceEnabled      bool      `gorm:"column:trace_enabled"`
	TraceOriginsRaw   string    `gorm:"column:trace_origins"`
	WaitForConsent    bool      `gorm:"column:wait_for_consent"`
	RememberSession   bool      `gorm:"column:remember_session"`
	CountryEnabled    bool      `gorm:"column:country_enabled"`
	Enabled           bool      `gorm:"column:enabled"`
	CreatedAt         time.Time `gorm:"column:created_at"`
	UpdatedAt         time.Time `gorm:"column:updated_at"`
}

func (App) TableName() string { return "rum_apps" }

func (a *App) AllowedOrigins() []string { return splitList(a.AllowedOriginsRaw) }

func (a *App) TraceOrigins() []string { return splitList(a.TraceOriginsRaw) }

// JoinList is how origin lists are stored.
func JoinList(items []string) string { return strings.Join(items, ",") }

func splitList(raw string) []string {
	if raw == "" {
		return []string{}
	}
	return strings.Split(raw, ",")
}
