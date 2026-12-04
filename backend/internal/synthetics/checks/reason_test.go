package checks

import (
	"context"
	"net"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"obzly/internal/synthetics/spec"
)

// A server that accepts the request but doesn't answer within the timeout: the run says it was
// waiting for the response, after the request was sent, not just "timed out".
func Test_RunHTTP_ServerNeverAnswers_ReasonIsResponseTimeout(t *testing.T) {
	release := make(chan struct{})
	server := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { <-release }))
	defer server.Close()
	defer close(release)
	check := httpCheck(server.URL)
	check.Definition.TimeoutSeconds = 1

	result := testRunner().Run(context.Background(), check)

	require.Equal(t, spec.StatusDown, result.Status)
	require.Equal(t, spec.ReasonResponseTimeout, result.Reason)
	require.Contains(t, result.Error, "timed out after 1.0 s waiting for the response")
	require.Contains(t, result.Error, "request sent")
}

func Test_RunHTTP_BodyStalls_ReasonIsBodyTimeout(t *testing.T) {
	release := make(chan struct{})
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("partial"))
		w.(http.Flusher).Flush()
		<-release
	}))
	defer server.Close()
	defer close(release)
	check := httpCheck(server.URL)
	check.Definition.TimeoutSeconds = 1

	result := testRunner().Run(context.Background(), check)

	require.Equal(t, spec.StatusDown, result.Status)
	require.Equal(t, spec.ReasonBodyTimeout, result.Reason)
	require.Contains(t, result.Error, "reading the response body (HTTP 200")
}

func Test_RunHTTP_FailedAssertions_ReasonTellsAStatusCheckFromOthers(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusServiceUnavailable)
	}))
	defer server.Close()

	status := testRunner().Run(context.Background(), httpCheck(server.URL,
		spec.Assertion{Kind: spec.AssertStatus, Op: spec.OpEquals, Value: "200"}))
	body := testRunner().Run(context.Background(), httpCheck(server.URL,
		spec.Assertion{Kind: spec.AssertBody, Op: spec.OpContains, Value: "ok"}))
	warn := testRunner().Run(context.Background(), httpCheck(server.URL,
		spec.Assertion{Kind: spec.AssertBody, Op: spec.OpContains, Value: "ok", Severity: spec.SeverityWarn}))

	require.Equal(t, spec.ReasonHTTPStatus, status.Reason)
	require.Equal(t, spec.ReasonAssertion, body.Reason)
	require.Equal(t, spec.StatusWarn, warn.Status)
	require.Equal(t, spec.ReasonAssertion, warn.Reason)
}

func Test_Run_ConnectionRefusedAndUp_Reasons(t *testing.T) {
	closed, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	address := closed.Addr().String()
	require.NoError(t, closed.Close())
	server := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))
	defer server.Close()

	refusedHTTP := testRunner().Run(context.Background(), httpCheck("http://"+address))
	refusedTCP := testRunner().Run(context.Background(),
		spec.ProbeCheck{Definition: spec.Definition{Type: spec.TypeTCP, Target: address, TimeoutSeconds: 3}})
	up := testRunner().Run(context.Background(), httpCheck(server.URL))

	require.Equal(t, spec.ReasonConnectionRefused, refusedHTTP.Reason, refusedHTTP.Error)
	require.Equal(t, spec.ReasonConnectionRefused, refusedTCP.Reason, refusedTCP.Error)
	require.Equal(t, spec.StatusUp, up.Status)
	require.Empty(t, up.Reason)
}

// One failed try doesn't make a failed run: the retry's result counts, and the failed try is
// kept with its reason.
func Test_RunWithRetries_FailsOnceThenPasses_IsUpWithTheFailedTry(t *testing.T) {
	shortRetryDelay(t)
	var requests atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		if requests.Add(1) == 1 {
			w.WriteHeader(http.StatusBadGateway)
		}
	}))
	defer server.Close()
	check := httpCheck(server.URL, spec.Assertion{Kind: spec.AssertStatus, Op: spec.OpEquals, Value: "200"})

	result := testRunner().RunWithRetries(context.Background(), check, time.Now().Add(time.Minute))

	require.Equal(t, spec.StatusUp, result.Status)
	require.Equal(t, 2, result.Attempts)
	require.Len(t, result.Retried, 1)
	require.Equal(t, spec.ReasonHTTPStatus, result.Retried[0].Reason)
	require.Equal(t, http.StatusBadGateway, result.Retried[0].HTTPStatus)
	require.EqualValues(t, 2, requests.Load())
}

func Test_RunWithRetries_TriesAsConfigured_NotPastTheNextRun(t *testing.T) {
	shortRetryDelay(t)
	var requests atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		requests.Add(1)
		w.WriteHeader(http.StatusServiceUnavailable)
	}))
	defer server.Close()
	failing := func(retries *int) spec.ProbeCheck {
		check := httpCheck(server.URL, spec.Assertion{Kind: spec.AssertStatus, Op: spec.OpEquals, Value: "200"})
		check.Definition.Retries = retries
		return check
	}
	two, none := 2, 0
	later := time.Now().Add(time.Minute)

	cases := []struct {
		name     string
		check    spec.ProbeCheck
		deadline time.Time
		tries    int32
	}{
		{"default", failing(nil), later, 2},
		{"two retries", failing(&two), later, 3},
		{"off", failing(&none), later, 1},
		// A retry and its timeout (5 s) wouldn't end before the next run.
		{"next run too close", failing(&two), time.Now().Add(2 * time.Second), 1},
	}
	for _, c := range cases {
		requests.Store(0)
		result := testRunner().RunWithRetries(context.Background(), c.check, c.deadline)
		require.Equal(t, spec.StatusDown, result.Status, c.name)
		require.Equal(t, c.tries, requests.Load(), c.name)
		require.Len(t, result.Retried, int(c.tries)-1, c.name)
		if c.tries > 1 {
			require.Equal(t, int(c.tries), result.Attempts, c.name)
		} else {
			require.Zero(t, result.Attempts, c.name)
		}
	}
}

func Test_RetryCount_DefaultsToOneAndNoneForMultiStep(t *testing.T) {
	one := 1
	require.Equal(t, 1, spec.Definition{Type: spec.TypeHTTP}.RetryCount())
	require.Equal(t, 0, spec.Definition{Type: spec.TypeMulti}.RetryCount())
	require.Equal(t, 1, spec.Definition{Type: spec.TypeMulti, Retries: &one}.RetryCount())
}

func Test_ReasonFromText_ClassifiesOtherChecksErrors(t *testing.T) {
	cases := map[string]string{
		"failed to resolve db.example.com: lookup db.example.com: no such host": spec.ReasonDNS,
		"failed to resolve db.example.com: i/o timeout":                         spec.ReasonDNSTimeout,
		"dial tcp 192.0.2.10:443: i/o timeout":                                  spec.ReasonConnectTimeout,
		"dial tcp 192.0.2.10:443: connect: connection refused":                  spec.ReasonConnectionRefused,
		"read tcp 192.0.2.10:443: connection reset by peer":                     spec.ReasonConnectionReset,
		"dial tcp 192.0.2.10:443: connect: no route to host":                    spec.ReasonUnreachable,
		"TLS handshake failed: remote error: tls: handshake failure":            spec.ReasonTLS,
		"certificate verification failed: x509: certificate has expired":        spec.ReasonCertificate,
		"timed out after 10s":                                  spec.ReasonTimeout,
		"40% packet loss (allowed 0%)":                         spec.ReasonPacketLoss,
		"no A records for www.example.com":                     spec.ReasonDNSAnswer,
		"refusing localhost: address 127.0.0.1 is not allowed": spec.ReasonBlocked,
		"secret API_KEY has no value (set it on the monitor)":  spec.ReasonConfig,
		"something else entirely":                              spec.ReasonError,
	}
	for text, want := range cases {
		require.Equal(t, want, reasonFromText(text), text)
	}
}

func shortRetryDelay(t *testing.T) {
	previous := retryDelay
	retryDelay = 10 * time.Millisecond
	t.Cleanup(func() { retryDelay = previous })
}
