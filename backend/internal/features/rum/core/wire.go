package rum_core

import "time"

// ClientConfig is what GET <endpoint>/config tells the browser script. Anyone
// can read it, so it names no project, app, allowed site or limit.
type ClientConfig struct {
	Version  int      `json:"v"`
	Sample   int      `json:"sample"`
	Trace    bool     `json:"trace"`
	TraceTo  []string `json:"traceTo"`
	Consent  bool     `json:"consent"`
	Remember bool     `json:"remember"`
}

// Registry is a Site's answer to its control plane: what the relay needs to
// check a visitor's request before passing it on, without names or ids.
type Registry struct {
	Apps []RegistryApp `json:"apps"`
}

type RegistryApp struct {
	Key               string   `json:"key"`
	AllowedOrigins    []string `json:"allowedOrigins"`
	SampleRate        int      `json:"sampleRate"`
	RateLimitsEnabled bool     `json:"rateLimitsEnabled"`
	DailyLimit        int64    `json:"dailyLimit"`
	TraceEnabled      bool     `json:"traceEnabled"`
	TraceOrigins      []string `json:"traceOrigins"`
	WaitForConsent    bool     `json:"waitForConsent"`
	RememberSession   bool     `json:"rememberSession"`
	Enabled           bool     `json:"enabled"`
}

const (
	WireVersion = 1

	// ConfigMaxAge and UnknownKeyMaxAge are the config answer's
	// Cache-Control max-age, in seconds: found, and unknown or disabled key.
	ConfigMaxAge     = 300
	UnknownKeyMaxAge = 60

	// AppRefusedHeader is a Site's answer to the control plane only, beside a 429:
	// it is about the web app, so it would refuse any other visitor's events too.
	AppRefusedHeader = "X-Obzly-Rum-App-Refused"

	// Per visitor address (AddressKey) and replica.
	AddressRequestsPerSecond = 20
	AddressBurst             = 60
	MaxAddresses             = 50_000

	// One address's share of a web app's events while the app's rate limits are
	// on, so that nobody alone can use them up. An office behind one address
	// must still fit.
	AddressEventsPerSecond = AppEventsPerSecond / 2
	AddressEventsBurst     = AppEventsBurst / 2
	addressDailyPercent    = 10
)

// AddressCost is what events, stored as bytes, take from an address's shares: large
// ones count as several, since the daily limit is one of bytes too.
func AddressCost(events, bytes int) int {
	return max(events, (bytes+DailyBytesPerEvent-1)/DailyBytesPerEvent)
}

// AddressDailyShare is one address's part of dailyLimit as a bucket: events it
// can send at once, and how fast they come back (all of them in 24 hours).
func AddressDailyShare(dailyLimit int64) (perSecond, burst float64) {
	burst = float64(dailyLimit) * addressDailyPercent / 100
	return burst / (24 * time.Hour).Seconds(), burst
}

// Registry is the app as the control plane sees it.
func (a *App) Registry() RegistryApp {
	return RegistryApp{
		Key: a.PublicKey, AllowedOrigins: a.AllowedOrigins(), SampleRate: a.SampleRate,
		RateLimitsEnabled: a.RateLimitsEnabled, DailyLimit: a.DailyLimit,
		TraceEnabled: a.TraceEnabled, TraceOrigins: a.TraceOrigins(),
		WaitForConsent: a.WaitForConsent, RememberSession: a.RememberSession, Enabled: a.Enabled,
	}
}

// ClientConfig is the browser script's settings.
func (a RegistryApp) ClientConfig() ClientConfig {
	traceTo := a.TraceOrigins
	if traceTo == nil {
		traceTo = []string{}
	}
	return ClientConfig{
		Version: WireVersion, Sample: a.SampleRate, Trace: a.TraceEnabled, TraceTo: traceTo,
		Consent: a.WaitForConsent, Remember: a.RememberSession,
	}
}
