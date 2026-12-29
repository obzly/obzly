package control_plane_services

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httputil"
	"net/url"
	"regexp"
	"strconv"
	"sync"
	"sync/atomic"
	"time"

	"obzly/internal/config"
	control_plane_models "obzly/internal/features/control_plane/models"
	"obzly/internal/features/ingestrelay"
	"obzly/internal/telemetry"
	"obzly/internal/util/logger"
	"obzly/internal/util/rate_limit"
)

const (
	// relaySiteTimeout bounds one forwarded export; OTLP senders retry a timeout.
	relaySiteTimeout = 30 * time.Second
	// relayRejectedKeyTTL is how long a key the Site refused is refused here
	// without asking it again, so junk keys cost the Site nothing.
	relayRejectedKeyTTL = 5 * time.Minute
	// relayMaxInFlightPerSite caps concurrent exports forwarded to one Site.
	relayMaxInFlightPerSite = 64
	// relaySitesTTL bounds how stale the Site list is here: switching the relay on
	// or off takes effect within about this long.
	relaySitesTTL = 10 * time.Second
	// relayMaxAddresses and relayMaxRejectedKeys bound what strangers can make this
	// replica remember; past them the oldest go.
	relayMaxAddresses    = 50_000
	relayMaxRejectedKeys = 50_000
)

// rejectedKeySecret keys the digests of refused API keys, so they never equal
// the hash a Site stores for a key.
var rejectedKeySecret = func() []byte {
	secret := make([]byte, 32)
	_, _ = rand.Read(secret)
	return secret
}()

// relayKeyPattern is a project API key's shape (api_keys: "lb_" + 32 hex).
var relayKeyPattern = regexp.MustCompile(`^lb_[0-9a-f]{32}$`)

// relayHeaders are the only request headers forwarded to the Site. Origin is
// for the project's domain filter, which lets a request without one through.
var relayHeaders = []string{"Content-Type", "Content-Encoding", "X-Api-Key", "Origin"}

// relayResponseHeaders are the only Site response headers passed back.
var relayResponseHeaders = map[string]bool{
	"Content-Type": true, "Content-Length": true, "Content-Encoding": true, "Retry-After": true,
}

var relayTransport = func() *http.Transport {
	t := newHardenedTransport()
	t.ResponseHeaderTimeout = relaySiteTimeout
	return t
}()

// RelayRejection is an answer the relay gives without asking the Site.
type RelayRejection struct {
	Status     int
	Message    string
	RetryAfter int
}

func (e *RelayRejection) Error() string { return e.Message }

// IngestRelayService forwards OTLP/HTTP exports from senders that can't reach a Site
// to its api_url, signed so the Site knows they came through this control plane. It
// never reads or stores the payload; the Site checks the key and its relay scope.
type IngestRelayService struct {
	signingKeyService *SigningKeyService

	sites        *refreshedValue[map[string]*control_plane_models.Site]
	rejectedKeys rejectedKeys
	addresses    func() *rate_limit.KeyedLimiter[string] // by client IP
	inFlight     sync.Map                                // site -> *atomic.Int64
}

func NewIngestRelayService(
	signingKeyService *SigningKeyService, listSites func() ([]*control_plane_models.Site, error),
) *IngestRelayService {
	return &IngestRelayService{
		signingKeyService: signingKeyService,
		sites: &refreshedValue[map[string]*control_plane_models.Site]{
			name: "the Sites of the ingest relay", ttl: relaySitesTTL,
			load: func(context.Context) (map[string]*control_plane_models.Site, error) {
				rows, err := listSites()
				if err != nil {
					return nil, err
				}
				sites := make(map[string]*control_plane_models.Site, len(rows))
				for _, row := range rows {
					sites[row.ID] = row
				}
				return sites, nil
			},
		},
		// On first use: this service exists before the settings are read.
		addresses: sync.OnceValue(func() *rate_limit.KeyedLimiter[string] {
			perSecond := config.GetEnv().IngestRelayRequestsPerSecond
			return rate_limit.NewKeyedLimiter[string](perSecond, 2*perSecond, relayMaxAddresses)
		}),
	}
}

// Site is a registered Site from memory, nil when there is none: a request with an
// unknown id must not cost a database query.
func (s *IngestRelayService) Site(ctx context.Context, siteID string) (*control_plane_models.Site, error) {
	sites, ok := s.sites.get(ctx)
	if !ok {
		return nil, errors.New("the list of Sites is not available")
	}
	return sites[siteID], nil
}

// MaxBodyBytes is the largest body the relay forwards.
func (s *IngestRelayService) MaxBodyBytes() int64 {
	return int64(config.GetEnv().IngestRelayMaxMB) << 20
}

// Admit checks what the relay can on its own: the Site takes relayed OTLP, the key
// has a key's shape and wasn't just refused, and the sender is within its rate.
func (s *IngestRelayService) Admit(
	site *control_plane_models.Site, apiKey, clientIP string, contentLength int64,
) error {
	if site == nil || !site.Enabled || !site.IngestRelay {
		return &RelayRejection{
			Status: http.StatusNotFound, Message: "this Site doesn't take telemetry through the control plane",
		}
	}
	if !relayKeyPattern.MatchString(apiKey) {
		return &RelayRejection{Status: http.StatusUnauthorized, Message: "a project API key is required in X-API-Key"}
	}
	if s.rejectedKeys.has(rejectedKeyID(site.ID, apiKey), time.Now()) {
		return &RelayRejection{Status: http.StatusUnauthorized, Message: "the Site refused this API key"}
	}
	if contentLength > s.MaxBodyBytes() {
		return &RelayRejection{Status: http.StatusRequestEntityTooLarge, Message: "request body too large"}
	}
	if !s.addresses().Allow(clientIP) {
		return &RelayRejection{
			Status: http.StatusTooManyRequests, Message: "too many requests from this address", RetryAfter: 1,
		}
	}
	return nil
}

// Forward sends an admitted request (body already capped) to the Site's /v1/{signal}
// and writes the Site's answer back.
func (s *IngestRelayService) Forward(
	w http.ResponseWriter, r *http.Request, site *control_plane_models.Site, signal, clientIP string,
) error {
	counter := s.inFlightFor(site.ID)
	if counter.Add(1) > relayMaxInFlightPerSite {
		counter.Add(-1)
		return &RelayRejection{
			Status: http.StatusServiceUnavailable, Message: "the Site is busy, retry shortly", RetryAfter: 1,
		}
	}
	defer counter.Add(-1)

	target, err := url.Parse(site.ApiURL)
	if err != nil {
		return fmt.Errorf("invalid site api url: %w", err)
	}
	token, err := s.signingKeyService.SignSiteDocument(site.ID, ingestrelay.TokenUse, ingestrelay.Lifetime,
		map[string]any{"ip": clientIP})
	if err != nil {
		return fmt.Errorf("failed to sign the relay token: %w", err)
	}
	apiKey := r.Header.Get("X-Api-Key")
	body := &countingReader{reader: r.Body}

	proxy := &httputil.ReverseProxy{
		Rewrite: func(pr *httputil.ProxyRequest) {
			// Only what an OTLP export needs: never the sender's cookies,
			// credentials or forwarding headers.
			kept := http.Header{}
			for _, name := range relayHeaders {
				if value := pr.In.Header.Get(name); value != "" {
					kept.Set(name, value)
				}
			}
			kept.Set(ingestrelay.Header, token)
			pr.Out.Header = kept
			pr.Out.Body = body
			pr.Out.URL.Scheme = target.Scheme
			pr.Out.URL.Host = target.Host
			pr.Out.URL.Path = "/v1/" + signal
			pr.Out.URL.RawPath = ""
			pr.Out.URL.RawQuery = ""
			pr.Out.Host = target.Host
		},
		ModifyResponse: func(resp *http.Response) error {
			if resp.StatusCode >= 300 && resp.StatusCode < 400 {
				return errors.New("site answered with a redirect")
			}
			for name := range resp.Header {
				if !relayResponseHeaders[name] {
					resp.Header.Del(name)
				}
			}
			switch {
			case resp.StatusCode == http.StatusUnauthorized && refusedTheRelayToken(resp):
				// A Site before v1.3.7 that couldn't check our signature: a retry
				// may work, and the key itself was never looked at.
				resp.StatusCode = http.StatusServiceUnavailable
				resp.Status = ""
				resp.Header.Set("Retry-After", "5")
			case resp.StatusCode == http.StatusUnauthorized, resp.StatusCode == http.StatusForbidden:
				s.rejectedKeys.add(rejectedKeyID(site.ID, apiKey), time.Now().Add(relayRejectedKeyTTL))
			}
			telemetry.IngestRelayRequests.WithLabelValues(site.ID, strconv.Itoa(resp.StatusCode)).Inc()
			return nil
		},
		ErrorHandler: func(w http.ResponseWriter, _ *http.Request, err error) {
			var tooLarge *http.MaxBytesError
			if errors.As(err, &tooLarge) {
				writeRelayError(w, http.StatusRequestEntityTooLarge, "request body too large", 0)
				telemetry.IngestRelayRequests.WithLabelValues(site.ID, "413").Inc()
				return
			}
			logger.GetLogger().Warn("ingest relay request failed", "site", site.ID, "error", err)
			writeRelayError(w, http.StatusServiceUnavailable, "the Site is unreachable, retry later", 5)
			telemetry.IngestRelayRequests.WithLabelValues(site.ID, "503").Inc()
		},
		Transport: relayTransport,
	}
	proxy.ServeHTTP(w, r)
	telemetry.IngestRelayBytes.WithLabelValues(site.ID).Add(float64(body.read.Load()))
	return nil
}

// refusedTheRelayToken reads the start of a 401's body for the Site's "couldn't verify
// the relay token" error and puts it back for the sender.
func refusedTheRelayToken(resp *http.Response) bool {
	start, _ := io.ReadAll(io.LimitReader(resp.Body, 1024))
	resp.Body = &replayedBody{Reader: io.MultiReader(bytes.NewReader(start), resp.Body), Closer: resp.Body}
	return bytes.Contains(start, []byte(ingestrelay.TokenRefusedMessage))
}

type replayedBody struct {
	io.Reader
	io.Closer
}

// WriteRelayError answers a RelayRejection, or any other error as a retryable 503.
func WriteRelayError(w http.ResponseWriter, siteID string, err error) {
	var rejected *RelayRejection
	if !errors.As(err, &rejected) {
		logger.GetLogger().Warn("ingest relay failed", "site", siteID, "error", err)
		rejected = &RelayRejection{
			Status: http.StatusServiceUnavailable, Message: "relay unavailable, retry later", RetryAfter: 5,
		}
	}
	// Unknown Sites aren't labelled: the id is the sender's input.
	if rejected.Status != http.StatusNotFound {
		telemetry.IngestRelayRequests.WithLabelValues(siteID, strconv.Itoa(rejected.Status)).Inc()
	}
	writeRelayError(w, rejected.Status, rejected.Message, rejected.RetryAfter)
}

func writeRelayError(w http.ResponseWriter, status int, message string, retryAfter int) {
	if retryAfter > 0 {
		w.Header().Set("Retry-After", strconv.Itoa(retryAfter))
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_, _ = fmt.Fprintf(w, `{"error":%s}`, strconv.Quote(message))
}

func (s *IngestRelayService) inFlightFor(siteID string) *atomic.Int64 {
	entry, _ := s.inFlight.LoadOrStore(siteID, &atomic.Int64{})
	counter, _ := entry.(*atomic.Int64)
	return counter
}

type rejectedKey [sha256.Size]byte

// rejectedKeyID never keeps the key itself.
func rejectedKeyID(siteID, apiKey string) (id rejectedKey) {
	mac := hmac.New(sha256.New, rejectedKeySecret)
	mac.Write([]byte(siteID + "|" + apiKey))
	mac.Sum(id[:0])
	return id
}

// rejectedKeys remembers the last relayMaxRejectedKeys refused keys. A forgotten one is
// only asked of the Site again.
type rejectedKeys struct {
	mu    sync.Mutex
	until map[rejectedKey]time.Time
	order []rejectedKey // a ring once full, with the oldest at next
	next  int
}

func (k *rejectedKeys) has(id rejectedKey, now time.Time) bool {
	k.mu.Lock()
	defer k.mu.Unlock()
	return now.Before(k.until[id])
}

func (k *rejectedKeys) add(id rejectedKey, until time.Time) {
	k.mu.Lock()
	defer k.mu.Unlock()
	if k.until == nil {
		k.until = map[rejectedKey]time.Time{}
	}
	if _, known := k.until[id]; !known {
		if len(k.order) < relayMaxRejectedKeys {
			k.order = append(k.order, id)
		} else {
			delete(k.until, k.order[k.next])
			k.order[k.next] = id
			k.next = (k.next + 1) % len(k.order)
		}
	}
	k.until[id] = until
}

type countingReader struct {
	reader io.ReadCloser
	read   atomic.Int64
}

func (c *countingReader) Read(p []byte) (int, error) {
	n, err := c.reader.Read(p)
	c.read.Add(int64(n))
	return n, err
}

func (c *countingReader) Close() error { return c.reader.Close() }
