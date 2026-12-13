package checks

import (
	"context"
	"crypto/tls"
	"errors"
	"io"
	"net"
	"strings"
	"syscall"
	"time"

	"obzly/internal/synthetics/spec"
)

// RunWithRetries runs check, and again up to its RetryCount times while it fails, RetryDelaySeconds
// apart, so a single dropped request doesn't count as an outage. A retry that couldn't finish
// before the next scheduled run (deadline) is left out. The last try is the result; the failed
// tries before it are in Retried.
func (r *Runner) RunWithRetries(ctx context.Context, check spec.ProbeCheck, deadline time.Time) spec.RunResult {
	result := r.Run(ctx, check)
	retries := check.Definition.RetryCount()
	timeout := time.Duration(check.Definition.TimeoutSeconds) * time.Second
	if timeout <= 0 {
		timeout = time.Duration(spec.DefaultTimeoutFor(check.Definition.Type)) * time.Second
	}
	var retried []spec.AttemptResult
	for attempt := 0; attempt < retries && result.Status == spec.StatusDown && !result.Unsupported; attempt++ {
		if time.Now().Add(retryDelay + timeout).After(deadline) {
			break
		}
		select {
		case <-ctx.Done():
			return result
		case <-time.After(retryDelay):
		}
		retried = append(retried, spec.AttemptResult{
			StartedAt: result.StartedAt, Reason: result.Reason, Error: result.Error,
			HTTPStatus: result.HTTPStatus, DurationMs: result.DurationMs,
		})
		result = r.Run(ctx, check)
	}
	if len(retried) > 0 {
		result.Attempts, result.Retried = len(retried)+1, retried
	}
	return result
}

// retryDelay is a variable so tests can shorten it.
var retryDelay = spec.RetryDelaySeconds * time.Second

// settleReason fills result.Reason for a run that wasn't green, unless the check already did.
func settleReason(result *spec.RunResult) {
	if result.Status == spec.StatusUp || result.Status == "" {
		result.Reason = ""
		return
	}
	if result.Reason != "" {
		return
	}
	switch {
	case result.Unsupported:
		result.Reason = spec.ReasonUnsupported
	case result.Error != "" && len(result.Steps) == 0:
		result.Reason = reasonFromText(result.Error)
	default:
		result.Reason = assertionsReason(result)
	}
}

// assertionsReason: a failed step's reason for a multi-step run, else the first failed assertion
// (a status check is told apart), else a certificate inside its warning window.
func assertionsReason(result *spec.RunResult) string {
	for _, step := range result.Steps {
		if step.Status != spec.StatusDown && step.Status != spec.StatusWarn {
			continue
		}
		if step.Error != "" {
			return reasonFromText(step.Error)
		}
		return failedAssertionReason(step.Assertions)
	}
	if reason := failedAssertionReason(result.Assertions); reason != "" {
		return reason
	}
	if result.TLS != nil {
		return spec.ReasonCertificate
	}
	return spec.ReasonError
}

func failedAssertionReason(assertions []spec.AssertionResult) string {
	for _, assertion := range assertions {
		if assertion.Passed {
			continue
		}
		if assertion.Kind == spec.AssertStatus {
			return spec.ReasonHTTPStatus
		}
		return spec.ReasonAssertion
	}
	return ""
}

// classifyNetError classifies a request error that isn't a timeout.
func classifyNetError(err error) string {
	var dnsErr *net.DNSError
	var recordErr tls.RecordHeaderError
	var alertErr tls.AlertError
	switch {
	case errors.As(err, &dnsErr):
		if dnsErr.IsTimeout {
			return spec.ReasonDNSTimeout
		}
		return spec.ReasonDNS
	case errors.Is(err, syscall.ECONNREFUSED):
		return spec.ReasonConnectionRefused
	case errors.Is(err, syscall.ECONNRESET), errors.Is(err, io.EOF), errors.Is(err, io.ErrUnexpectedEOF),
		errors.Is(err, syscall.EPIPE):
		return spec.ReasonConnectionReset
	case errors.Is(err, syscall.EHOSTUNREACH), errors.Is(err, syscall.ENETUNREACH):
		return spec.ReasonUnreachable
	case errors.As(err, &recordErr), errors.As(err, &alertErr):
		return spec.ReasonTLS
	}
	return reasonFromText(err.Error())
}

// reasonFromText classifies an error message, for checks that report text only.
func reasonFromText(text string) string {
	lower := strings.ToLower(text)
	has := func(parts ...string) bool {
		for _, part := range parts {
			if strings.Contains(lower, part) {
				return true
			}
		}
		return false
	}
	timeout := has("timed out", "timeout", "deadline exceeded")
	switch {
	case has("secret ", "${env:", "invalid url", "invalid resolver", "unknown check type"):
		return spec.ReasonConfig
	case has("refusing "):
		return spec.ReasonBlocked
	case has("resolve", "no such host", "server misbehaving") && timeout:
		return spec.ReasonDNSTimeout
	case has("failed to resolve", "no such host", "resolved to no addresses", "server misbehaving"):
		return spec.ReasonDNS
	case has("tls handshake") && timeout:
		return spec.ReasonTLSTimeout
	case has("dial", "connecting") && timeout:
		return spec.ReasonConnectTimeout
	case has("waiting for the response"):
		return spec.ReasonResponseTimeout
	case has("reading the response body"):
		return spec.ReasonBodyTimeout
	case timeout:
		return spec.ReasonTimeout
	case has("connection refused"):
		return spec.ReasonConnectionRefused
	case has("connection reset", "broken pipe", "eof"):
		return spec.ReasonConnectionReset
	case has("unreachable", "no route to host"):
		return spec.ReasonUnreachable
	case has("certificate"):
		return spec.ReasonCertificate
	case has("tls"):
		return spec.ReasonTLS
	case has("packet loss", "no replies"):
		return spec.ReasonPacketLoss
	case has("records for", "none of the answers"):
		return spec.ReasonDNSAnswer
	}
	return spec.ReasonError
}
