package toolbelt

import (
	"context"
	"errors"
	"fmt"

	"github.com/cplieger/go/httpclient/v2"
	"github.com/cplieger/go/ssrf/v2"
	"github.com/cplieger/toolbelt/v3/internal/weburl"
)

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
		msg = fmt.Sprintf("%s refused: %s", op, re.Kind)
	} else if errors.Is(cause, context.Canceled) {
		msg = op + " canceled"
	} else if pe, ok := errors.AsType[*ssrf.ProxyError](cause); ok {
		msg = op + " failed: " + pe.Error()
	} else if c := httpclient.CauseOf(cause); c != httpclient.CauseUnknown {
		msg = fmt.Sprintf("%s failed: %s", op, c)
	}
	return weburl.Fixed(msg, cause)
}
