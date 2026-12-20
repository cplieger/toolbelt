package toolbelt

import (
	"context"
	"errors"
	"fmt"
	"net/url"

	"github.com/cplieger/go/httpclient/v2"
	"github.com/cplieger/go/ssrf/v2"
	"github.com/cplieger/toolbelt/v3/internal/weburl"
)

// ErrUpstream marks a failure a retry can clear: a registry or download host
// that did not answer, answered a status httpclient.IsRetryableStatus retries,
// or sent an answer that does not decode or, from the Go module proxy, one its
// protocol rules out; or a proxy that could not be reached, timed out, closed
// the connection (its TLS handshake included) or failed on its side. Not: a
// cancellation, a 4xx about the tool, an over-cap answer, a TLS refusal, an
// address-check refusal, a URL that does not parse, or any other proxy answer
// or setting. A failure none of these names counts as one a retry can clear.
// Add and EnsureInstalled return it from a lookup.
var ErrUpstream = errors.New("toolbelt: upstream failure")

// ErrUpstreamRefused marks a registry or download host that answered a 5xx no
// retry clears: 501, 505, 506, 508, 510, 511 or 600 and above. Add and
// EnsureInstalled return it where they return ErrUpstream.
var ErrUpstreamRefused = errors.New("toolbelt: upstream refused the request")

// upstreamError marks err with mark (ErrUpstream or ErrUpstreamRefused) for
// errors.Is, keeping err for errors.Is and errors.As and its text.
type upstreamError struct{ mark, err error }

func (e upstreamError) Error() string   { return e.err.Error() }
func (e upstreamError) Unwrap() []error { return []error{e.mark, e.err} }

// requestError renders a failed outbound request as op and the failure's
// most specific safe detail: any other part of the error can quote the URL or
// a server's free text. The cause is reduced first, so a *url.Error neither
// drops this text from httpclient's retry line nor hands the raw URL to a
// caller that unwraps.
func requestError(op string, err error) error {
	cause := httpclient.LogSafeError(err)
	// Read from err, since the reduction drops the *url.Error: a request
	// whose URL does not parse was never sent, and no retry changes it.
	if ue, ok := errors.AsType[*url.Error](err); ok && ue.Op == "parse" {
		return weburl.Fixed(op+": the URL does not parse", cause)
	}
	if pe, ok := errors.AsType[*providerError](cause); ok {
		return weburl.Fixed(op+": "+pe.Error(), pe.err)
	}
	msg := op + " failed"
	if rl, ok := errors.AsType[*GitHubRateLimitError](cause); ok {
		// rl itself, not the reduced tree, which asks no Is method of rl:
		// errors.Is(err, ErrGitHubRateLimited) must hold.
		cause, msg = rl, rl.Error()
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
		// The reason alone: the proxy's address is the operator's
		// configuration, which a caller of the REST handler must not learn.
		msg = op + " failed at the outbound proxy: " + pe.Reason.String()
	} else if c := httpclient.CauseOf(cause); c != httpclient.CauseUnknown {
		msg = fmt.Sprintf("%s failed: %s", op, c)
	}
	if mark := upstreamMark(cause); mark != nil {
		return weburl.Fixed(msg, upstreamError{mark, cause})
	}
	return weburl.Fixed(msg, cause)
}

func upstreamMark(err error) error {
	if errors.Is(err, context.Canceled) || httpclient.CauseOf(err) == httpclient.CauseTooLarge {
		return nil
	}
	if se, ok := errors.AsType[*httpclient.StatusError](err); ok {
		switch {
		case httpclient.IsRetryableStatus(se.Code):
			return ErrUpstream
		case se.Code >= 500:
			return ErrUpstreamRefused
		default:
			return nil
		}
	}
	if re, ok := errors.AsType[*ssrf.Error](err); ok {
		return markIf(re.Kind == ssrf.KindDNSFailed)
	}
	if pe, ok := errors.AsType[*ssrf.ProxyError](err); ok {
		switch pe.Reason {
		case ssrf.ProxyLookupFailed, ssrf.ProxyDialFailed, ssrf.ProxyTimeout, ssrf.ProxyClosed, ssrf.ProxyUnavailable:
			return ErrUpstream
		case ssrf.ProxyTLSFailed:
			// A refused handshake repeats; one the proxy cut off may not.
			return markIf(httpclient.CauseOf(pe) != httpclient.CauseTLS)
		default:
			return nil
		}
	}
	// Past the proxy cases on purpose: a proxy's reason decides its own leg
	// even with a TLS alert in the chain. A registry's TLS refusal repeats on
	// every attempt, as httpclient's retry rule holds too.
	return markIf(httpclient.CauseOf(err) != httpclient.CauseTLS)
}

func markIf(retry bool) error {
	if retry {
		return ErrUpstream
	}
	return nil
}
