// Package rum_apps manages the web apps that send visitor data (docs/RUM.md):
// their settings, public keys and the in-memory list the receiver checks.
package rum_apps

import (
	"errors"
	"time"

	rum_core "obzly/internal/features/rum/core"

	"github.com/google/uuid"
)

const (
	maxNameLength = 64
	maxOrigins    = 20

	defaultSampleRate = 100
)

var (
	ErrNotFound  = errors.New("web app not found")
	ErrNameTaken = errors.New("this project already has a web app with that name")
	ErrTooMany   = errors.New("a project can have at most 20 web apps")
)

// InvalidError is a refused setting; its text is for the user.
type InvalidError struct{ message string }

func (e *InvalidError) Error() string { return e.message }

// AppRequest is a web app's editable settings. One left out keeps its value on
// update and gets its default on create.
type AppRequest struct {
	Name *string `json:"name"`
	// AllowedOrigins: sites that may send, such as https://www.example.com or
	// https://*.example.com (1 to 20).
	AllowedOrigins []string `json:"allowedOrigins"`
	// SampleRate: percent of sessions kept, 1 to 100.
	SampleRate *int `json:"sampleRate"`
	// RateLimitsEnabled off lifts the events per second, daily and address limits;
	// a safety ceiling per Site stays.
	RateLimitsEnabled *bool  `json:"rateLimitsEnabled"`
	DailyLimit        *int64 `json:"dailyLimit"`
	// TraceEnabled is off by default: a request that carries a traceparent
	// header and is redirected to another origin fails.
	TraceEnabled *bool `json:"traceEnabled"`
	// TraceOrigins: other addresses requests to which carry a traceparent
	// header; no wildcards.
	TraceOrigins    []string `json:"traceOrigins"`
	WaitForConsent  *bool    `json:"waitForConsent"`
	RememberSession *bool    `json:"rememberSession"`
	CountryEnabled  *bool    `json:"countryEnabled"`
	Enabled         *bool    `json:"enabled"`
}

// RumApp is a web app as project members see it.
type RumApp struct {
	ID                uuid.UUID `json:"id"`
	Name              string    `json:"name"`
	PublicKey         string    `json:"publicKey"`
	AllowedOrigins    []string  `json:"allowedOrigins"`
	SampleRate        int       `json:"sampleRate"`
	RateLimitsEnabled bool      `json:"rateLimitsEnabled"`
	DailyLimit        int64     `json:"dailyLimit"`
	TraceEnabled      bool      `json:"traceEnabled"`
	TraceOrigins      []string  `json:"traceOrigins"`
	WaitForConsent    bool      `json:"waitForConsent"`
	RememberSession   bool      `json:"rememberSession"`
	CountryEnabled    bool      `json:"countryEnabled"`
	Enabled           bool      `json:"enabled"`
	CreatedAt         time.Time `json:"createdAt"`
	UpdatedAt         time.Time `json:"updatedAt"`
	// LastEventAt is null when nothing arrived lately.
	LastEventAt *time.Time `json:"lastEventAt"`
	EventsToday int64      `json:"eventsToday"`
	// BytesToday: stored size of today's events. The daily limit is also
	// reached at dailyLimit x 2,048 of them.
	BytesToday   int64 `json:"bytesToday"`
	RefusedToday int64 `json:"refusedToday"`
}

type RumAppsResponse struct {
	Apps      []RumApp `json:"apps"`
	CanManage bool     `json:"canManage"`
	// ClientIPWarning: every visitor would look like one address (managers only).
	ClientIPWarning *string `json:"clientIpWarning"`
}

func defaultApp(projectID uuid.UUID) *rum_core.App {
	return &rum_core.App{
		ProjectID: projectID, SampleRate: defaultSampleRate, RateLimitsEnabled: true,
		DailyLimit: rum_core.DefaultDailyLimit, RememberSession: true, CountryEnabled: true, Enabled: true,
	}
}
