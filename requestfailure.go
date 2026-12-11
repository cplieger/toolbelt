package toolbelt

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"net/http"

	"github.com/cplieger/go/httpclient/v2"
	"github.com/cplieger/go/ssrf/v2"
	"github.com/cplieger/toolbelt/v3/internal/weburl"
)

// ErrUpstream marks a failure a retry can clear: a registry or download host
// that did not answer, answered a 5xx, 408 or 429, or sent an answer that does
// not decode, or a proxy that could not be reached, timed out, closed the
// connection, its TLS handshake included, or answered a 5xx. A cancellation, a 4xx about the
// tool, an answer over the size cap, a TLS refusal, an address-check refusal
// and any other proxy answer or setting are not. Add returns it when its
// latest-version lookup fails that way, and EnsureInstalled when the
// install's lookup does.
var ErrUpstream = errors.New("toolbelt: upstream failure")

// upstreamError marks err as an ErrUpstream for errors.Is, keeping err for
// errors.Is and errors.As and its text.
type upstreamError struct{ err error }

func (e upstreamError) Error() string   { return e.err.Error() }
func (e upstreamError) Unwrap() []error { return []error{ErrUpstream, e.err} }

// requestError renders a failed outbound request as op with the token
// provider's failure, the GitHub rate limit, a fixed text already in the
// chain, the status code, the SSRF refusal's kind, the cancellation, the
// proxy failure's host, port and reason or the failure's class, in that
// precedence. Every other part of the error can quote the URL or a
// server's free text, so none of it is shown.
// The cause is reduced first, so a *url.Error neither drops this text from
// httpclient's retry line nor hands the raw URL to a caller that unwraps.
// A provider failure keeps the provider's own error as the cause.
func requestError(op string, err error) error {
	cause := httpclient.LogSafeError(err)
	if pe, ok := errors.AsType[*providerError](cause); ok {
		return weburl.Fixed(op+": "+pe.Error(), pe.err)
	}
	msg := op + " failed"
	if rl, ok := errors.AsType[*GitHubRateLimitError](cause); ok {
		msg = rl.Error()
	} else if fe, ok := errors.AsType[*weburl.Error](cause); ok {
		msg = op + ": " + fe.Error()
	} else if se, ok := errors.AsType[*httpclient.StatusError](cause); ok {
		msg = fmt.Sprintf("%s: HTTP %d", op, se.Code)
	} else if re, ok := errors.AsType[*ssrf.Error](cause); ok {
		verb := "refused"
		if re.Kind == ssrf.KindDNSFailed {
			verb = "failed"
		}
		msg = fmt.Sprintf("%s %s: %s", op, verb, re.Kind)
	} else if errors.Is(cause, context.Canceled) {
		msg = op + " canceled"
	} else if pe, ok := errors.AsType[*ssrf.ProxyError](cause); ok {
		msg = op + " failed: " + pe.Error()
	} else if c := httpclient.CauseOf(cause); c != httpclient.CauseUnknown {
		msg = fmt.Sprintf("%s failed: %s", op, c)
	}
	if !retryable(cause) {
		return weburl.Fixed(msg, cause)
	}
	return weburl.Fixed(msg, upstreamError{cause})
}

// retryable reports whether a retry can clear err, the set ErrUpstream documents.
func retryable(err error) bool {
	if errors.Is(err, context.Canceled) || httpclient.CauseOf(err) == httpclient.CauseTooLarge {
		return false
	}
	if _, ok := errors.AsType[*tls.CertificateVerificationError](err); ok {
		return false
	}
	if se, ok := errors.AsType[*httpclient.StatusError](err); ok {
		return se.Code >= 500 || se.Code == http.StatusRequestTimeout || se.Code == http.StatusTooManyRequests
	}
	if re, ok := errors.AsType[*ssrf.Error](err); ok {
		return re.Kind == ssrf.KindDNSFailed
	}
	if pe, ok := errors.AsType[*ssrf.ProxyError](err); ok {
		switch pe.Reason {
		case ssrf.ProxyLookupFailed, ssrf.ProxyDialFailed, ssrf.ProxyTimeout, ssrf.ProxyClosed, ssrf.ProxyUnavailable:
			return true
		case ssrf.ProxyTLSFailed:
			// A refused handshake repeats; one the proxy cut off may not.
			return httpclient.CauseOf(pe) != httpclient.CauseTLS
		default:
			return false
		}
	}
	return true
}
