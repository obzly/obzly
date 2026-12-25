// Package rum_receiving takes visitors' browser events (docs/RUM.md). Its
// senders are anonymous, so everything that can be refused is refused from
// memory before the body is read, and their addresses are never stored or logged.
package rum_receiving

import (
	"errors"
	"log/slog"
	"math"
	"net/http"
	"net/netip"
	"net/url"
	"strconv"
	"time"

	"obzly/internal/config"
	"obzly/internal/features/ingestion"
	"obzly/internal/features/ingestrelay"
	rum_core "obzly/internal/features/rum/core"
	"obzly/internal/telemetry"
	"obzly/internal/util/geoip"
	"obzly/internal/util/rate_limit"
	"obzly/internal/util/uploadslots"
	"obzly/internal/util/useragent"
)

const (
	// maxQueryLength is far over "key=obz_rum_...".
	maxQueryLength     = 512
	maxUserAgentLength = 512

	retryLimit = 1 // Retry-After seconds over a limit
	retryBusy  = 5 // and when the events can't be taken now
)

// outcome is what became of a request. result is a metric label, from this
// fixed set only.
type outcome struct {
	result string
	status int
	// retryAfter in seconds, for 429 and 503.
	retryAfter int
	// code counts it as refused for the web app, on its page and on the
	// project's ingestion status.
	code string
}

// uploadLimits bound the bodies read at once (64 KB each), whether or not a web
// app's rate limits are on: slow senders of one app can't keep out the others'.
var uploadLimits = uploadslots.Limits{Total: 512, PerGroup: 128, PerAddress: 16}

var (
	accepted     = outcome{result: "accepted", status: http.StatusNoContent}
	ignoredBot   = outcome{result: "bot", status: http.StatusNoContent}
	unsampled    = outcome{result: "unsampled", status: http.StatusNoContent}
	nothingValid = outcome{result: "nothing_valid", status: http.StatusNoContent}
	unknownKey   = outcome{result: "unknown_key", status: http.StatusUnauthorized}
	// notReady: whether the key exists isn't known yet (Service.loaded).
	notReady      = outcome{result: "not_ready", status: http.StatusServiceUnavailable, retryAfter: retryBusy}
	badRelayToken = outcome{result: "relay_token", status: http.StatusServiceUnavailable, retryAfter: retryBusy}
	overAddress   = outcome{
		result: "address_limit", status: http.StatusTooManyRequests, retryAfter: retryLimit,
		code: ingestion.RUMAddressLimitReason,
	}
	wrongOrigin = outcome{result: "origin", status: http.StatusBadRequest, code: "DOMAIN_NOT_ALLOWED"}
	overDaily   = outcome{result: "daily_limit", status: http.StatusTooManyRequests, code: "RUM_DAILY_LIMIT"}
	overRate    = outcome{
		result: "app_limit", status: http.StatusTooManyRequests, retryAfter: retryLimit,
		code: ingestion.RUMEventLimitReason,
	}
	// overSite: over what the Site takes from web apps without rate limits, or
	// over the organization's plan.
	overSite = outcome{
		result: "site_limit", status: http.StatusTooManyRequests, retryAfter: retryLimit,
		code: ingestion.RUMEventLimitReason,
	}
	compressed = outcome{result: "encoding", status: http.StatusUnsupportedMediaType, code: "RUM_INVALID"}
	tooLarge   = outcome{result: "too_large", status: http.StatusRequestEntityTooLarge, code: "BATCH_TOO_LARGE"}
	malformed  = outcome{result: "malformed", status: http.StatusBadRequest, code: "RUM_INVALID"}
	queueFull  = outcome{
		result: "queue_full", status: http.StatusServiceUnavailable, retryAfter: retryBusy, code: "INGEST_BUFFER_FULL",
	}
	busy = outcome{
		result: "busy", status: http.StatusServiceUnavailable, retryAfter: retryBusy, code: "INGEST_BUFFER_FULL",
	}
	uploadsFull = outcome{
		result: "uploads_full", status: http.StatusServiceUnavailable, retryAfter: retryBusy,
		code: "INGEST_BUFFER_FULL",
	}
	addressUploads = outcome{
		result: "address_uploads", status: http.StatusServiceUnavailable, retryAfter: retryBusy,
		code: ingestion.RUMAddressLimitReason,
	}
)

type Service struct {
	appByKey  func(key string) (*rum_core.App, bool)
	apps      func() []rum_core.App
	env       func() config.EnvVariables
	addresses *rate_limit.KeyedLimiter[netip.Prefix]
	limits    *limits
	tracker   *ingestion.Tracker
	countries *geoip.CountryDB
	pressure  *pressure
	batcher   *batcher
	uploads   *uploadslots.Slots
	log       *slog.Logger
	now       func() time.Time
	// loaded is false while the web apps were never read, as when Postgres is
	// down at startup. No key is refused then: that would be remembered.
	loaded func() bool
}

// App is the web app a request's key belongs to, from memory. Without one, the
// outcome says why: unknownKey or notReady.
func (s *Service) App(query string) (*rum_core.App, outcome) {
	if !s.loaded() {
		return nil, notReady
	}
	if len(query) > maxQueryLength {
		return nil, unknownKey
	}
	values, err := url.ParseQuery(query)
	if err != nil {
		return nil, unknownKey
	}
	app, known := s.appByKey(values.Get("key"))
	if !known {
		return nil, unknownKey
	}
	return app, accepted
}

// Receive takes one request of a visitor at clientIP, or of the control plane
// for one.
func (s *Service) Receive(w http.ResponseWriter, r *http.Request, clientIP string) outcome {
	uploadslots.LimitUnread(w)

	app, refusal := s.App(r.URL.RawQuery)
	if app == nil {
		telemetry.RUMRequests.WithLabelValues(refusal.result).Inc()
		return refusal
	}
	result, events := s.receive(w, r, app, clientIP)
	telemetry.RUMRequests.WithLabelValues(result.result).Inc()
	if result.code != "" {
		s.limits.usage.Refused(app.ID, events)
		s.tracker.Refused(app.ProjectID, ingestion.SignalRUM, result.code, events)
	}
	return result
}

// Registry is the enabled web apps, for this Site's control plane only; false
// too while they aren't loaded.
func (s *Service) Registry(r *http.Request) (*rum_core.Registry, bool) {
	if _, ok := s.verifyRelay(r, ingestrelay.TokenUseRUMRegistry); !ok || !s.loaded() {
		return nil, false
	}
	apps := s.apps()
	registry := &rum_core.Registry{Apps: make([]rum_core.RegistryApp, len(apps))}
	for i := range apps {
		registry.Apps[i] = apps[i].Registry()
	}
	return registry, true
}

// receive also returns how many events the outcome is about: 1 for a request
// refused before they were counted.
func (s *Service) receive(
	w http.ResponseWriter, r *http.Request, app *rum_core.App, clientIP string,
) (outcome, int) {
	arrival := s.now()
	from := sender{app: app.ID}
	// A relayed request comes from the control plane's address, which has
	// checked the visitor's and names their network.
	relayed := r.Header.Get(ingestrelay.Header) != ""
	if relayed {
		claims, ok := s.verifyRelay(r, ingestrelay.TokenUseRUM)
		if !ok {
			return badRelayToken, 1
		}
		clientIP = claims.ClientIP
	} else {
		from.address = addressKey(clientIP)
		if app.RateLimitsEnabled && !s.addresses.Allow(from.address) {
			return overAddress, 1
		}
	}
	if !rum_core.OriginAllowed(r.Header.Get("Origin"), app.AllowedOrigins()) {
		return wrongOrigin, 1
	}
	agent := s.agentOf(r)
	if agent.Bot {
		return ignoredBot, 0
	}
	if refusal, refused := s.limits.refuses(app, from, 1, arrival); refused {
		if relayed {
			w.Header().Set(rum_core.AppRefusedHeader, "1")
		}
		return refusal, 1
	}
	switch {
	case r.Header.Get("Content-Encoding") != "":
		return compressed, 1
	case r.ContentLength > rum_core.MaxBodyBytes:
		return tooLarge, 1
	case s.pressure.isHigh():
		return queueFull, 1
	}

	request, refusal := s.readRequest(w, r, from)
	if request == nil {
		return refusal, 1
	}
	if !rum_core.Sampled(request.Session, app.SampleRate) {
		return unsampled, 0
	}
	// Again for all its events: masking them is most of the work.
	if refusal, refused := s.limits.refuses(app, from, len(request.Events), arrival); refused {
		return refusal, len(request.Events)
	}
	about := visitor{agent: agent}
	if app.CountryEnabled {
		about.country = s.countryOf(clientIP)
	}
	rows, invalid := toRows(app, request, about, arrival)
	telemetry.RUMEvents.WithLabelValues("invalid").Add(float64(invalid))
	if len(rows) == 0 {
		return nothingValid, 0
	}
	if refusal, ok := s.limits.take(app, len(rows)); !ok {
		return refusal, len(rows)
	}
	taken, size, err := s.batcher.add(app.ProjectID, rows)
	if err != nil {
		s.log.Error("Failed to encode visitor data", "projectId", app.ProjectID, "error", err)
	}
	if !taken {
		return busy, len(rows)
	}
	telemetry.RUMEvents.WithLabelValues("accepted").Add(float64(len(rows)))
	cost := s.limits.count(app, from, len(rows), size)
	s.tracker.ObserveRUM(app.ProjectID, app.Name, int64(len(rows)))
	if relayed {
		w.Header().Set(ingestrelay.RUMEventsHeader, strconv.Itoa(cost))
	}
	return accepted, len(rows)
}

func (s *Service) readRequest(w http.ResponseWriter, r *http.Request, from sender) (*envelope, outcome) {
	upload := uploadslots.NewBody(w, r, rum_core.MaxBodyBytes)
	place, refused := s.uploads.Take(from.app.String(), from.address, upload)
	switch refused {
	case "":
		defer place.Release()
	case addressUploads.result:
		return nil, addressUploads
	default:
		return nil, uploadsFull
	}
	body, err := upload.Read()
	if tooBig := (*http.MaxBytesError)(nil); errors.As(err, &tooBig) {
		return nil, tooLarge
	}
	if errors.Is(err, uploadslots.ErrCut) {
		return nil, uploadsFull
	}
	if err != nil {
		return nil, malformed
	}
	request, err := decode(body)
	switch {
	case errors.Is(err, errTooManyEvents):
		return nil, tooLarge
	case err != nil:
		return nil, malformed
	}
	return request, accepted
}

// verifyRelay checks that this Site's control plane signed the request for use.
func (s *Service) verifyRelay(r *http.Request, use string) (*ingestrelay.Claims, bool) {
	raw := r.Header.Get(ingestrelay.Header)
	if raw == "" {
		return nil, false
	}
	claims, err := ingestrelay.VerifyUse(r.Context(), s.env(), raw, s.now(), use)
	if err != nil {
		// Debug: how often is up to the sender. The control plane warns that
		// it can't read this Site's web apps.
		s.log.Debug("RUM relay token refused", "error", err)
		return nil, false
	}
	return claims, true
}

func (s *Service) agentOf(r *http.Request) useragent.Agent {
	header := r.UserAgent()
	header = header[:min(len(header), maxUserAgentLength)]
	return useragent.Parse(header, useragent.IsBot(header))
}

func (s *Service) countryOf(address string) string {
	if country := s.countries.Lookup(address); country != geoip.UnknownCountry {
		return country
	}
	return ""
}

func (o outcome) after(wait time.Duration) outcome {
	o.retryAfter = max(retryLimit, int(math.Ceil(wait.Seconds())))
	return o
}

// addressKey groups IPv6 by /64, which one visitor usually has to themselves.
func addressKey(address string) netip.Prefix {
	parsed, _ := netip.ParseAddr(address)
	parsed = parsed.Unmap().WithZone("")
	bits := 64
	if parsed.Is4() {
		bits = 32
	}
	prefix, _ := parsed.Prefix(bits)
	return prefix
}

func untilMidnight(now time.Time) time.Duration {
	return now.Truncate(24 * time.Hour).Add(24 * time.Hour).Sub(now)
}
