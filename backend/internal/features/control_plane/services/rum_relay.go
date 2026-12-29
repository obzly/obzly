package control_plane_services

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"net/netip"
	"net/url"
	"strconv"
	"sync/atomic"
	"time"

	control_plane_models "obzly/internal/features/control_plane/models"
	"obzly/internal/features/ingestrelay"
	rum_core "obzly/internal/features/rum/core"
	"obzly/internal/telemetry"
	"obzly/internal/util/logger"
	"obzly/internal/util/rate_limit"
	"obzly/internal/util/uploadslots"
)

const (
	// rumSitesTTL and rumRegistryTTL bound how long a Site's switch and a web app's
	// change take to apply here.
	rumSitesTTL    = 10 * time.Second
	rumRegistryTTL = 30 * time.Second
	// rumRegistryMaxBytes: a list of thousands of web apps fits.
	rumRegistryMaxBytes = 4 << 20

	rumForwardTimeout = 10 * time.Second
	rumMaxUserAgent   = 512
	rumMaxKeyLength   = 128
	rumContentType    = "text/plain;charset=UTF-8"

	rumRetryLimit = 1 // Retry-After seconds over a limit
	rumRetryBusy  = 5 // and when the Site or this replica can't take it now
	// rumRefusedMax bounds how long a Site's refusal of a whole web app is remembered,
	// so that a flood isn't passed on just to be refused.
	rumRefusedMax = 3 * time.Second
	// rumRetryMax caps what a Site can ask for (its daily limit resets at midnight).
	rumRetryMax = 24 * 60 * 60
)

// How many visitors' bodies are held at once, at most 64 KB each (so 32 MB in all). They
// apply with a web app's rate limits off too. Whoever sends slowly holds a place here
// and never one at the Site. PerGroupHeld has room for visitors who all send at the same
// moment, whose bodies are here and wait for a place at the Site.
var (
	rumUploadLimits = uploadslots.Limits{Total: 512, PerGroup: 256, PerGroupHeld: 384, PerAddress: 16} // by Site
	// rumSiteUploadLimits, by web app: an office behind one address still fits.
	rumSiteUploadLimits = uploadslots.Limits{Total: 384, PerGroup: 128, PerGroupHeld: 256, PerAddress: 16}
)

// rumTransport is apart from the AI relay's, so neither waits for the other's connections.
var rumTransport = func() *http.Transport {
	t := newHardenedTransport()
	t.ResponseHeaderTimeout = rumForwardTimeout
	t.DisableCompression = true
	return t
}()

// RumAnswer is all a visitor's browser learns: a status and when to try again.
type RumAnswer struct {
	Status     int
	RetryAfter int
}

// rumSite is a Site that takes visitor data. What its web apps share is counted here,
// since a rumApp is replaced with every refresh.
type rumSite struct {
	id      string
	apiURL  string
	target  *url.URL
	apps    *refreshedValue[map[string]*rumApp]
	uploads *uploadslots.Slots // by web app
	places  *rumPlaces
}

func (s *rumSite) url(path, query string) string {
	return (&url.URL{Scheme: s.target.Scheme, Host: s.target.Host, Path: path, RawQuery: query}).String()
}

// rumApp is what is checked here before a request reaches the Site.
type rumApp struct {
	limitKey string
	origins  []string
	limited  bool
	// dailyPerSecond and dailyBurst are one address's share of the app's daily limit.
	dailyPerSecond, dailyBurst float64
	config                     []byte
	// refusedUntil: until then (Unix nanoseconds) the Site takes nothing of the app.
	refusedUntil atomic.Int64
}

// rumShare is one address at one web app.
type rumShare struct {
	app     string
	address netip.Prefix
}

// RumRelayService passes visitors' RUM data on to Sites they can't reach. The senders
// are anonymous, so everything that can be refused is refused from memory: neither the
// database nor the Site is asked about an unknown Site, key or origin. It shares no
// limiter, counter or connection with IngestRelayService.
type RumRelayService struct {
	signingKeyService *SigningKeyService
	listSites         func() ([]*control_plane_models.Site, error)

	sites     *refreshedValue[map[string]*rumSite]
	known     map[string]*rumSite // the last loaded sites; only loadSites uses it
	addresses *rate_limit.KeyedLimiter[netip.Prefix]
	apps      *rate_limit.KeyedLimiter[string]
	// daily and events are what was accepted from one address: its share of the web
	// app's daily limit and of its events per second.
	daily, events *rate_limit.KeyedLimiter[rumShare]
	uploads       *uploadslots.Slots // by Site
}

func NewRumRelayService(
	signingKeyService *SigningKeyService, listSites func() ([]*control_plane_models.Site, error),
) *RumRelayService {
	s := &RumRelayService{
		signingKeyService: signingKeyService,
		listSites:         listSites,
		addresses: rate_limit.NewKeyedLimiter[netip.Prefix](
			rum_core.AddressRequestsPerSecond, rum_core.AddressBurst, rum_core.MaxAddresses),
		// A request holds at least one event, so the app's events per second is a
		// safe ceiling for its requests; the Site counts the events themselves.
		apps: rate_limit.NewKeyedLimiter[string](
			rum_core.AppEventsPerSecond, rum_core.AppEventsBurst, rum_core.MaxAddresses),
		daily: rate_limit.NewKeyedLimiter[rumShare](0, 0, rum_core.MaxAddresses),
		events: rate_limit.NewKeyedLimiter[rumShare](
			rum_core.AddressEventsPerSecond, rum_core.AddressEventsBurst, rum_core.MaxAddresses),
		uploads: uploadslots.New(rumUploadLimits),
	}
	s.sites = &refreshedValue[map[string]*rumSite]{
		name: "the Sites that take visitor data", ttl: rumSitesTTL, load: s.loadSites,
	}
	return s
}

// Config is the browser script's settings for key: 404 for a key or Site that isn't
// taking data, without saying which.
func (s *RumRelayService) Config(ctx context.Context, siteID, key string) (body []byte, status int) {
	_, app, status := s.lookup(ctx, siteID, key)
	switch {
	case app != nil:
		return app.config, http.StatusOK
	case status == http.StatusUnauthorized:
		return nil, http.StatusNotFound
	default:
		return nil, status
	}
}

// Receive checks one visitor's request and forwards it. The body is read only once
// everything else has passed.
func (s *RumRelayService) Receive(w http.ResponseWriter, r *http.Request, siteID, key, clientIP string) RumAnswer {
	uploadslots.LimitUnread(w)

	site, app, status := s.lookup(r.Context(), siteID, key)
	if app == nil {
		label, result := "", "unknown_key"
		if site != nil {
			label = site.id
		}
		if status == http.StatusServiceUnavailable {
			result = "registry_unavailable"
		}
		return rumAnswer(label, result, status, rumRetryBusy)
	}

	visitor := parseVisitorAddress(clientIP)
	address := addressPrefix(visitor, 32, 64)
	origin := r.Header.Get("Origin")
	switch {
	case app.limited && !s.addresses.Allow(address):
		return rumAnswer(site.id, "address_limit", http.StatusTooManyRequests, rumRetryLimit)
	case !rum_core.OriginAllowed(origin, app.origins):
		return rumAnswer(site.id, "origin", http.StatusBadRequest, 0)
	}
	if wait := s.shareUsedUp(app, address); wait > 0 {
		retryAfter := int(math.Ceil(min(wait.Seconds(), rumRetryMax)))
		return rumAnswer(site.id, "address_limit", http.StatusTooManyRequests, retryAfter)
	}
	switch {
	case app.limited && !s.apps.Allow(app.limitKey):
		return rumAnswer(site.id, "app_limit", http.StatusTooManyRequests, rumRetryLimit)
	case r.ContentLength > rum_core.MaxBodyBytes:
		return rumAnswer(site.id, "too_large", http.StatusRequestEntityTooLarge, 0)
	case r.Header.Get("Content-Encoding") != "":
		return rumAnswer(site.id, "encoding", http.StatusUnsupportedMediaType, 0)
	}

	if wait := app.refusedFor(); wait > 0 {
		return rumAnswer(site.id, "site_limit", http.StatusTooManyRequests, int(math.Ceil(wait.Seconds())))
	}

	upload := uploadslots.NewBody(w, r, rum_core.MaxBodyBytes)
	places, refused := s.takeUpload(site, app, address, upload)
	if refused != "" {
		return rumAnswer(site.id, refused, http.StatusServiceUnavailable, rumRetryLimit)
	}
	defer places.release()
	body, err := upload.Read()
	var tooLarge *http.MaxBytesError
	switch {
	case errors.As(err, &tooLarge):
		return rumAnswer(site.id, "too_large", http.StatusRequestEntityTooLarge, 0)
	case errors.Is(err, uploadslots.ErrCut):
		return rumAnswer(site.id, "uploads_full", http.StatusServiceUnavailable, rumRetryLimit)
	case err != nil || len(body) == 0:
		return rumAnswer(site.id, "body", http.StatusBadRequest, 0)
	}
	places.arrived()
	// Taken only now: a slow sender holds no place at the Site. Its upload place bounds
	// how many wait here.
	if !site.places.take(app.limitKey, address) {
		return rumAnswer(site.id, "busy", http.StatusServiceUnavailable, rumRetryLimit)
	}
	defer site.places.give(app.limitKey, address)
	places.release()

	// The visitor may close the page at once: that must not cut off what arrived.
	ctx, cancel := context.WithTimeout(context.WithoutCancel(r.Context()), rumForwardTimeout)
	defer cancel()
	answer, cost, err := s.forward(ctx, site, app, key, origin, r.UserAgent(), networkOf(visitor), body)
	if err != nil {
		// Debug: its volume is up to strangers, and refreshing the registry warns.
		logger.GetLogger().Debug("rum relay request failed", "site", site.id, "error", err)
		return rumAnswer(site.id, "site_unavailable", http.StatusServiceUnavailable, rumRetryBusy)
	}
	s.charge(app, address, cost)
	result := "accepted"
	if answer.Status != http.StatusNoContent {
		result = "site_refused"
	}
	return rumAnswer(site.id, result, answer.Status, answer.RetryAfter)
}

// refusedFor is how long the Site's last refusal of the whole web app still holds. With
// rate limits on, the app's requests are limited here already.
func (a *rumApp) refusedFor() time.Duration {
	if a.limited {
		return 0
	}
	return time.Until(time.Unix(0, a.refusedUntil.Load()))
}

// rumUpload is a body's places in this replica and among the Site's.
type rumUpload struct{ ofReplica, ofSite *uploadslots.Place }

func (u rumUpload) arrived() { u.ofReplica.Arrived(); u.ofSite.Arrived() }
func (u rumUpload) release() { u.ofReplica.Release(); u.ofSite.Release() }

// takeUpload takes the places for one body. Only a web app's own slow bodies are cut off
// for it: one cut off for the replica's sake would still hold its place at the Site.
func (s *RumRelayService) takeUpload(
	site *rumSite, app *rumApp, address netip.Prefix, body *uploadslots.Body,
) (places rumUpload, refused string) {
	ofReplica, refused := s.uploads.Take(site.id, address, nil)
	if refused != "" {
		return rumUpload{}, refused
	}
	ofSite, refused := site.uploads.Take(app.limitKey, address, body)
	if refused != "" {
		ofReplica.Release()
		return rumUpload{}, refused
	}
	return rumUpload{ofReplica, ofSite}, ""
}

// shareUsedUp is how long address must wait for its share of app's events, 0 for not.
func (s *RumRelayService) shareUsedUp(app *rumApp, address netip.Prefix) time.Duration {
	if !app.limited {
		return 0
	}
	share := rumShare{app: app.limitKey, address: address}
	return max(
		s.daily.Wait(share, app.dailyPerSecond, app.dailyBurst),
		s.events.Wait(share, rum_core.AddressEventsPerSecond, rum_core.AddressEventsBurst))
}

// charge counts what the Site accepted towards address's share. Only the Site can tell
// the cost: the events, or more for large ones.
func (s *RumRelayService) charge(app *rumApp, address netip.Prefix, cost int) {
	if !app.limited || cost == 0 {
		return
	}
	share := rumShare{app: app.limitKey, address: address}
	s.daily.Debit(share, cost, app.dailyPerSecond, app.dailyBurst)
	s.events.Debit(share, cost, rum_core.AddressEventsPerSecond, rum_core.AddressEventsBurst)
}

// lookup finds the web app in memory. Without one, status is 401 (unknown Site or key)
// or 503 (this replica doesn't know yet).
func (s *RumRelayService) lookup(ctx context.Context, siteID, key string) (*rumSite, *rumApp, int) {
	if key == "" || len(key) > rumMaxKeyLength {
		return nil, nil, http.StatusUnauthorized
	}
	sites, ok := s.sites.get(ctx)
	if !ok {
		return nil, nil, http.StatusServiceUnavailable
	}
	site := sites[siteID]
	if site == nil {
		return nil, nil, http.StatusUnauthorized
	}
	apps, ok := site.apps.get(ctx)
	if !ok {
		return site, nil, http.StatusServiceUnavailable
	}
	app := apps[key]
	if app == nil {
		return site, nil, http.StatusUnauthorized
	}
	return site, app, http.StatusOK
}

// loadSites keeps the state of a Site whose address didn't change.
func (s *RumRelayService) loadSites(context.Context) (map[string]*rumSite, error) {
	rows, err := s.listSites()
	if err != nil {
		return nil, err
	}
	sites := map[string]*rumSite{}
	for _, row := range rows {
		if !row.Enabled || !row.RumRelay {
			continue
		}
		if known := s.known[row.ID]; known != nil && known.apiURL == row.ApiURL {
			sites[row.ID] = known
			continue
		}
		target, err := url.Parse(row.ApiURL)
		if err != nil {
			logger.GetLogger().Warn("invalid site api url", "site", row.ID, "error", err)
			continue
		}
		site := &rumSite{
			id: row.ID, apiURL: row.ApiURL, target: target,
			uploads: uploadslots.New(rumSiteUploadLimits), places: newRumPlaces(),
		}
		site.apps = &refreshedValue[map[string]*rumApp]{
			name: "the web apps of Site " + row.ID, ttl: rumRegistryTTL,
			load: func(ctx context.Context) (map[string]*rumApp, error) { return s.loadApps(ctx, site) },
		}
		sites[row.ID] = site
	}
	s.known = sites
	return sites, nil
}

// loadApps reads the Site's registry.
func (s *RumRelayService) loadApps(ctx context.Context, site *rumSite) (map[string]*rumApp, error) {
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, site.url("/v1/rum/registry", ""), nil)
	if err != nil {
		return nil, err
	}
	response, err := s.send(request, site, ingestrelay.TokenUseRUMRegistry, nil)
	if err != nil {
		return nil, err
	}
	defer closeRumResponse(response)
	if response.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("the Site answered %d", response.StatusCode)
	}
	raw, err := io.ReadAll(io.LimitReader(response.Body, rumRegistryMaxBytes+1))
	if err != nil {
		return nil, err
	}
	if len(raw) > rumRegistryMaxBytes {
		return nil, fmt.Errorf("the Site's list is over %d bytes", rumRegistryMaxBytes)
	}
	var registry rum_core.Registry
	if err := json.Unmarshal(raw, &registry); err != nil {
		return nil, err
	}
	apps := make(map[string]*rumApp, len(registry.Apps))
	for _, entry := range registry.Apps {
		if !entry.Enabled || entry.Key == "" {
			continue
		}
		config, err := json.Marshal(entry.ClientConfig())
		if err != nil {
			return nil, err
		}
		app := &rumApp{
			limitKey: site.id + "|" + entry.Key, origins: entry.AllowedOrigins, limited: entry.RateLimitsEnabled,
			config: config,
		}
		app.dailyPerSecond, app.dailyBurst = rum_core.AddressDailyShare(entry.DailyLimit)
		apps[entry.Key] = app
	}
	return apps, nil
}

// forward sends body to the Site with nothing else of the visitor's request, and keeps
// only the status and Retry-After of its answer. cost is what the accepted events take
// from the address's share.
func (s *RumRelayService) forward(
	ctx context.Context, site *rumSite, app *rumApp, key, origin, userAgent, network string, body []byte,
) (answer RumAnswer, cost int, err error) {
	request, err := http.NewRequestWithContext(ctx, http.MethodPost,
		site.url("/v1/rum", "key="+url.QueryEscape(key)), bytes.NewReader(body))
	if err != nil {
		return RumAnswer{}, 0, err
	}
	request.Header.Set("Origin", origin)
	request.Header.Set("Content-Type", rumContentType)
	request.Header.Set("User-Agent", userAgent[:min(len(userAgent), rumMaxUserAgent)])
	response, err := s.send(request, site, ingestrelay.TokenUseRUM, map[string]any{"ip": network})
	if err != nil {
		return RumAnswer{}, 0, err
	}
	defer closeRumResponse(response)
	switch response.StatusCode {
	case http.StatusOK, http.StatusAccepted, http.StatusNoContent:
		accepted, _ := strconv.Atoi(response.Header.Get(ingestrelay.RUMEventsHeader))
		return RumAnswer{Status: http.StatusNoContent}, max(0, accepted), nil
	case http.StatusBadRequest, http.StatusUnauthorized, http.StatusRequestEntityTooLarge,
		http.StatusUnsupportedMediaType:
		return RumAnswer{Status: response.StatusCode}, 0, nil
	case http.StatusTooManyRequests, http.StatusServiceUnavailable:
		retryAfter, err := strconv.Atoi(response.Header.Get("Retry-After"))
		if err != nil || retryAfter < 1 {
			retryAfter = rumRetryBusy
		}
		if response.StatusCode == http.StatusTooManyRequests && response.Header.Get(rum_core.AppRefusedHeader) != "" {
			wait := min(time.Duration(retryAfter)*time.Second, rumRefusedMax)
			app.refusedUntil.Store(time.Now().Add(wait).UnixNano())
		}
		return RumAnswer{Status: response.StatusCode, RetryAfter: min(retryAfter, rumRetryMax)}, 0, nil
	default:
		// Also a Site from before RUM (404) and a redirect, which is never followed.
		return RumAnswer{}, 0, fmt.Errorf("the Site answered %d", response.StatusCode)
	}
}

// send signs request for use and sends it to the Site.
func (s *RumRelayService) send(
	request *http.Request, site *rumSite, use string, claims map[string]any,
) (*http.Response, error) {
	token, err := s.signingKeyService.SignSiteDocument(site.id, use, ingestrelay.Lifetime, claims)
	if err != nil {
		return nil, fmt.Errorf("failed to sign the relay token: %w", err)
	}
	request.Header.Set(ingestrelay.Header, token)
	return rumTransport.RoundTrip(request)
}

// closeRumResponse drains a small body, so the connection can be used again.
func closeRumResponse(response *http.Response) {
	_, _ = io.CopyN(io.Discard, response.Body, 4096)
	_ = response.Body.Close()
}

func rumAnswer(siteID, result string, status, retryAfter int) RumAnswer {
	telemetry.RumRelayRequests.WithLabelValues(siteID, result).Inc()
	if status != http.StatusTooManyRequests && status != http.StatusServiceUnavailable {
		retryAfter = 0
	}
	return RumAnswer{Status: status, RetryAfter: retryAfter}
}

func parseVisitorAddress(raw string) netip.Addr {
	address, _ := netip.ParseAddr(raw) // the zero address when unknown
	return address.Unmap().WithZone("")
}

// networkOf is a visitor's address without its last part: enough for the country, and
// all a Site gets to see. Empty for an unknown address.
func networkOf(address netip.Addr) string {
	prefix := addressPrefix(address, 24, 48)
	if !prefix.IsValid() {
		return ""
	}
	return prefix.Addr().String()
}

func addressPrefix(address netip.Addr, bitsV4, bitsV6 int) netip.Prefix {
	bits := bitsV6
	if address.Is4() {
		bits = bitsV4
	}
	prefix, _ := address.Prefix(bits)
	return prefix
}
