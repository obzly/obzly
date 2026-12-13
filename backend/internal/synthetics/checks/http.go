package checks

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptrace"
	"net/url"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"obzly/internal/synthetics/spec"
	"obzly/internal/util/egress"
)

const (
	maxBodyRead    = 1 << 20
	maxBodyCounted = 10 << 20
	bodySnippetLen = 1024
	maxRedirects   = 10
	maxHeaders     = 40
)

// Response headers left out of results: they can carry session secrets.
var hiddenHeaders = map[string]bool{"Set-Cookie": true, "Authorization": true, "Proxy-Authenticate": true}

// httpSession makes a run's requests: one fresh connection for an HTTP
// check; for a multi-step run, connections and cookies kept across steps.
type httpSession struct {
	transport *http.Transport
	jar       http.CookieJar
	verifyTLS bool
}

// exchange is one request and the response, as far as it got.
type exchange struct {
	status      int
	header      http.Header
	body        []byte
	bytes       int64
	redirects   int
	durationMs  float64
	phases      map[string]float64
	resolvedIPs []string
	tls         *tls.ConnectionState
	host        string
	err         string
	// reason classifies err (spec.Reason*).
	reason string
}

// dialTimings collects one request's DNS and connect time; the dial runs
// on its own goroutine, hence the lock.
type dialTimings struct {
	mu                    sync.Mutex
	dns, connect, tlsTime time.Duration
	ips                   []net.IP
	// stage is the phase in progress, so a timeout can say where it hit.
	stage string
}

// Request stages, in order (redirects go round again).
const (
	stageDNS     = "dns"
	stageConnect = "connect"
	stageTLS     = "tls"
	stageSend    = "send"
	stageWait    = "wait"
	stageHeaders = "headers"
)

type dialTimingsKey struct{}

func runHTTP(ctx context.Context, policy egress.Policy, definition spec.Definition, result *spec.RunResult) {
	session := newHTTPSession(policy, definition.VerifiesTLS(), false, nil)
	defer session.close()
	outcome := session.do(ctx, *definition.Request)
	result.DurationMs, result.PhasesMs, result.Redirects = outcome.durationMs, outcome.phases, outcome.redirects
	if outcome.resolvedIPs != nil {
		result.ResolvedIPs = outcome.resolvedIPs
	}
	if outcome.status == 0 {
		result.Error, result.Reason = outcome.err, outcome.reason
		return
	}
	result.HTTPStatus = outcome.status
	result.ResponseBytes = outcome.bytes
	result.Headers = reportedHeaders(outcome.header)
	result.BodySnippet = snippet(outcome.body)
	if outcome.tls != nil {
		result.TLS = tlsInfo(*outcome.tls, outcome.host, definition.VerifiesTLS(), true)
	}
	if outcome.err != "" {
		result.Error, result.Reason = outcome.err, outcome.reason
		return
	}
	result.Assertions = evaluate(definition.Assertions, outcome.status, result.DurationMs, outcome.header, outcome.body)
}

func newHTTPSession(policy egress.Policy, verifyTLS, keepAlive bool, jar http.CookieJar) *httpSession {
	transport := &http.Transport{
		Proxy:             nil,
		DisableKeepAlives: !keepAlive,
		ForceAttemptHTTP2: true,
		DialContext: func(ctx context.Context, network, addr string) (net.Conn, error) {
			timings, _ := ctx.Value(dialTimingsKey{}).(*dialTimings)
			if timings == nil {
				timings = &dialTimings{}
			}
			host, port, err := net.SplitHostPort(addr)
			if err != nil {
				return nil, err
			}
			timings.mu.Lock()
			timings.stage = stageDNS
			timings.mu.Unlock()
			started := time.Now()
			ips, err := resolve(ctx, policy, host)
			timings.mu.Lock()
			timings.dns += time.Since(started)
			if err == nil {
				timings.ips = ips
				timings.stage = stageConnect
			}
			timings.mu.Unlock()
			if err != nil {
				return nil, err
			}
			started = time.Now()
			defer func() {
				timings.mu.Lock()
				timings.connect += time.Since(started)
				timings.mu.Unlock()
			}()
			return dialAny(ctx, network, ips, port)
		},
		// TLS 1.0 and up, so an old server is measured (and min_protocol
		// can flag it) rather than refused.
		TLSClientConfig: &tls.Config{
			MinVersion:         tls.VersionTLS10,
			InsecureSkipVerify: !verifyTLS,
		}, //nolint:gosec // tls.verify: false is the user's explicit choice
	}
	return &httpSession{transport: transport, jar: jar, verifyTLS: verifyTLS}
}

func (s *httpSession) close() {
	s.transport.CloseIdleConnections()
}

func isHTTPURL(raw string) bool {
	parsed, err := url.Parse(raw)
	return err == nil && (parsed.Scheme == "http" || parsed.Scheme == "https") && parsed.Host != ""
}

// do sends request and reads at most maxBodyRead of the response.
func (s *httpSession) do(ctx context.Context, request spec.HTTPRequest) exchange {
	var outcome exchange
	parsed, err := url.Parse(request.URL)
	if err != nil || !isHTTPURL(request.URL) {
		outcome.err = fmt.Sprintf("invalid URL %q", request.URL)
		return outcome
	}
	outcome.host = parsed.Hostname()

	timings := &dialTimings{}
	// ttfb is summed over redirect hops like dns, connect and tls, so the phases add up to the
	// total. The transport writes and reads on different goroutines, hence the lock.
	var ttfb time.Duration
	var tlsStarted, gotConnAt, wroteAt time.Time
	trace := &httptrace.ClientTrace{
		GotConn: func(httptrace.GotConnInfo) {
			timings.mu.Lock()
			gotConnAt = time.Now()
			timings.stage = stageSend
			timings.mu.Unlock()
		},
		TLSHandshakeStart: func() {
			timings.mu.Lock()
			tlsStarted = time.Now()
			timings.stage = stageTLS
			timings.mu.Unlock()
		},
		TLSHandshakeDone: func(tls.ConnectionState, error) {
			timings.mu.Lock()
			if !tlsStarted.IsZero() {
				timings.tlsTime += time.Since(tlsStarted)
			}
			timings.mu.Unlock()
		},
		WroteRequest: func(httptrace.WroteRequestInfo) {
			timings.mu.Lock()
			wroteAt = time.Now()
			timings.stage = stageWait
			timings.mu.Unlock()
		},
		GotFirstResponseByte: func() {
			timings.mu.Lock()
			defer timings.mu.Unlock()
			timings.stage = stageHeaders
			from := wroteAt
			if from.IsZero() {
				from = gotConnAt
			}
			if !from.IsZero() {
				ttfb += time.Since(from)
			}
			gotConnAt, wroteAt = time.Time{}, time.Time{}
		},
	}
	client := &http.Client{
		Transport: s.transport,
		Jar:       s.jar,
		CheckRedirect: func(_ *http.Request, via []*http.Request) error {
			if !request.FollowsRedirects() {
				return http.ErrUseLastResponse
			}
			if len(via) >= maxRedirects {
				return fmt.Errorf("stopped after %d redirects", maxRedirects)
			}
			outcome.redirects = len(via)
			return nil
		},
	}

	var body io.Reader
	if request.Body != "" {
		body = strings.NewReader(request.Body)
	}
	requestCtx := httptrace.WithClientTrace(context.WithValue(ctx, dialTimingsKey{}, timings), trace)
	httpRequest, err := http.NewRequestWithContext(requestCtx, request.Method, request.URL, body)
	if err != nil {
		outcome.err = err.Error()
		return outcome
	}
	httpRequest.Header.Set("User-Agent", "obzly-probe")
	for name, value := range request.Headers {
		httpRequest.Header.Set(name, value)
	}

	started := time.Now()
	response, err := client.Do(httpRequest)
	snapshot := func(transfer time.Duration) {
		timings.mu.Lock()
		defer timings.mu.Unlock()
		outcome.phases = phases(timings.dns, timings.connect, timings.tlsTime, ttfb, transfer)
		if timings.ips != nil {
			outcome.resolvedIPs = ipStrings(timings.ips)
		}
	}
	if err != nil {
		elapsed := time.Since(started)
		outcome.durationMs = millis(elapsed)
		snapshot(0)
		timings.mu.Lock()
		stage := timings.stage
		timings.mu.Unlock()
		outcome.err, outcome.reason = describeHTTPError(err, stage, elapsed, outcome.phases)
		return outcome
	}
	defer func() { _ = response.Body.Close() }()
	bodyStarted := time.Now()
	data, readErr := io.ReadAll(io.LimitReader(response.Body, maxBodyRead))
	rest, _ := io.Copy(io.Discard, io.LimitReader(response.Body, maxBodyCounted))
	transfer := time.Since(bodyStarted)

	outcome.durationMs = millis(time.Since(started))
	snapshot(transfer)
	outcome.status, outcome.header, outcome.body = response.StatusCode, response.Header, data
	outcome.bytes = int64(len(data)) + rest
	outcome.tls = response.TLS
	if readErr != nil && !errors.Is(readErr, io.EOF) {
		outcome.err, outcome.reason = "failed to read the response: "+readErr.Error(), spec.ReasonConnectionReset
		if isTimeout(readErr) {
			outcome.err = fmt.Sprintf("timed out after %s reading the response body (HTTP %d, headers after %s)",
				seconds(time.Since(started)), response.StatusCode, seconds(bodyStarted.Sub(started)))
			outcome.reason = spec.ReasonBodyTimeout
		}
	}
	return outcome
}

// tlsInfo describes the peer certificate. With verification off it is checked here anyway, so a
// self-signed or expired certificate is still reported as such.
func tlsInfo(state tls.ConnectionState, host string, handshakeVerified, checkHostname bool) *spec.TLSInfo {
	if len(state.PeerCertificates) == 0 {
		return nil
	}
	leaf := state.PeerCertificates[0]
	info := &spec.TLSInfo{
		Subject:    leaf.Subject.CommonName,
		Issuer:     leaf.Issuer.CommonName,
		NotAfter:   leaf.NotAfter.UTC(),
		DaysLeft:   time.Until(leaf.NotAfter).Hours() / 24,
		Protocol:   tls.VersionName(state.Version),
		Cipher:     tls.CipherSuiteName(state.CipherSuite),
		Verified:   handshakeVerified,
		SelfSigned: string(leaf.RawIssuer) == string(leaf.RawSubject),
	}
	if info.Subject == "" {
		info.Subject = leaf.Subject.String()
	}
	if info.Issuer == "" {
		info.Issuer = leaf.Issuer.String()
	}
	info.SANs = append(info.SANs, leaf.DNSNames...)
	for _, ip := range leaf.IPAddresses {
		info.SANs = append(info.SANs, ip.String())
	}
	if !handshakeVerified {
		options := x509.VerifyOptions{Intermediates: x509.NewCertPool()}
		if checkHostname {
			options.DNSName = host
		}
		for _, certificate := range state.PeerCertificates[1:] {
			options.Intermediates.AddCert(certificate)
		}
		if _, err := leaf.Verify(options); err != nil {
			info.VerifyError = err.Error()
		} else {
			info.Verified = true
		}
	}
	return info
}

func phases(dns, connect, tlsTime, ttfb, transfer time.Duration) map[string]float64 {
	result := map[string]float64{
		"dns":      millis(dns),
		"connect":  millis(connect),
		"ttfb":     millis(ttfb),
		"transfer": millis(transfer),
	}
	if tlsTime > 0 {
		result["tls"] = millis(tlsTime)
	}
	return result
}

func reportedHeaders(header http.Header) map[string]string {
	result := map[string]string{}
	for name, values := range header {
		if hiddenHeaders[name] || len(values) == 0 {
			continue
		}
		if len(result) >= maxHeaders {
			break
		}
		result[name] = values[0]
	}
	return result
}

func snippet(data []byte) string {
	if len(data) > bodySnippetLen {
		data = data[:bodySnippetLen]
	}
	for len(data) > 0 && !utf8.Valid(data) {
		data = data[:len(data)-1]
	}
	return string(data)
}

// describeHTTPError says why a request got no response, and classifies it. A timeout names the
// stage it hit and how long the stages before it took, e.g. "timed out after 10.0 s waiting for
// the response (DNS 4 ms, connect 85 ms, TLS 210 ms; request sent)".
func describeHTTPError(err error, stage string, elapsed time.Duration, phasesMs map[string]float64) (string, string) {
	var urlErr *url.Error
	if errors.As(err, &urlErr) {
		err = urlErr.Err
	}
	var certErr *tls.CertificateVerificationError
	if errors.As(err, &certErr) {
		return "TLS certificate verification failed: " + certErr.Err.Error(), spec.ReasonCertificate
	}
	if !isTimeout(err) {
		return err.Error(), classifyNetError(err)
	}
	took := func(names ...string) string {
		var parts []string
		for _, name := range names {
			if ms, ok := phasesMs[name]; ok && ms > 0 {
				parts = append(parts, fmt.Sprintf("%s %.0f ms", phaseLabel[name], ms))
			}
		}
		return strings.Join(parts, ", ")
	}
	prefix := "timed out after " + seconds(elapsed)
	with := func(text, details string) string {
		if details == "" {
			return text
		}
		return text + " (" + details + ")"
	}
	switch stage {
	case stageDNS:
		return prefix + " resolving the host name", spec.ReasonDNSTimeout
	case stageConnect:
		return with(prefix+" connecting", took("dns")), spec.ReasonConnectTimeout
	case stageTLS:
		return with(prefix+" in the TLS handshake", took("dns", "connect")), spec.ReasonTLSTimeout
	case stageSend, stageWait, stageHeaders:
		details := took("dns", "connect", "tls")
		if stage != stageSend {
			details = strings.TrimPrefix(details+"; request sent", "; ")
		}
		return with(prefix+" waiting for the response", details), spec.ReasonResponseTimeout
	}
	return prefix, spec.ReasonTimeout
}

var phaseLabel = map[string]string{"dns": "DNS", "connect": "connect", "tls": "TLS"}

func isTimeout(err error) bool {
	var netErr net.Error
	return errors.Is(err, context.DeadlineExceeded) || (errors.As(err, &netErr) && netErr.Timeout())
}

func seconds(d time.Duration) string {
	return fmt.Sprintf("%.1f s", d.Seconds())
}
