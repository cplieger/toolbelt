package httpapi

import (
	"maps"
	"net/http"

	"github.com/cplieger/go/httpserver/v2"
	"github.com/cplieger/toolbelt/v3"
)

// codeSpecs holds exactly the codes this package answers besides httpserver's
// own bad_request and not_found; httpservertest.CheckCodeSpecs holds it to the
// source. Every refusal here changes nothing, so each is safe to resend.
var codeSpecs = map[httpserver.ErrorCode]httpserver.CodeSpec{
	"tool_inventory_failed":             {Status: http.StatusInternalServerError, Remediation: "Retry the request; if it fails again, the server log names the error under this request id.", NoEffect: true},
	"tool_exists":                       {Status: http.StatusConflict, Remediation: "Pick another name, or change the existing entry with PATCH.", NoEffect: true},
	"tool_body_too_large":               {Status: http.StatusRequestEntityTooLarge, Remediation: "Send a request body of at most 64 KiB.", NoEffect: true},
	"tool_has_dependents":               {Status: http.StatusConflict, Remediation: "Remove or disable the tools listed in dependents first, or resend with force=1 to remove them too.", NoEffect: true},
	toolbelt.ErrorCodeGitHubRateLimited: {Status: http.StatusServiceUnavailable, Remediation: "Retry after rate_limit.reset_at, or give the server a GitHub token to raise the limit.", NoEffect: true},
	"tool_essential":                    {Status: http.StatusConflict, Remediation: "Keep the tool: the product that serves this API needs it.", NoEffect: true},
	"tool_disabled":                     {Status: http.StatusConflict, Remediation: "Enable the tool's entry, then install it.", NoEffect: true},
	"tool_not_configured":               {Status: http.StatusConflict, Remediation: "This server has no catalog refresh configured, so the request cannot run here.", NoEffect: true},
	toolbelt.ErrorCodeAptUnavailable:    {Status: http.StatusConflict, Remediation: "Install apt packages only where the server runs as root on a Debian-based image, or pick another source.", NoEffect: true},
	"tool_queue_full":                   {Status: http.StatusServiceUnavailable, Remediation: "Retry once a queued job finishes.", NoEffect: true},
	"tool_shutting_down":                {Status: http.StatusServiceUnavailable, Remediation: "Retry after the server restarts.", NoEffect: true},
}

// CodeSpecs returns every code this package answers that httpserver's own
// CodeSpecs does not list, with its status and default remediation, for an
// application's error catalog. The map is the caller's own copy.
func CodeSpecs() map[httpserver.ErrorCode]httpserver.CodeSpec {
	return maps.Clone(codeSpecs)
}

// codeOf is the route table's entry for c, its status read from the one spec
// that owns c: this package's, else httpserver's.
func codeOf(c httpserver.ErrorCode) Code {
	spec, ok := codeSpecs[c]
	if !ok {
		spec = httpserver.CodeSpecs()[c]
	}
	return Code{Code: string(c), Status: spec.Status}
}

// Option configures Handler and Routes; a nil Option is skipped.
type Option func(*server)

// WithErrors sets the ErrorResponder that writes every plain refusal, such as
// an app's catalog responder; the last one given wins. Nil means the default,
// which answers the standard envelope with this package's own remediation. The
// refusals that carry extra fields (tool_has_dependents, tool_essential and
// github_rate_limited) are always written here, with their remediation from
// CodeSpecs.
func WithErrors(r httpserver.ErrorResponder) Option {
	if r == nil {
		r = writeError
	}
	return func(s *server) { s.errs = r }
}

// server is what every route reads: the engine and the refusal writer.
type server struct {
	e    *toolbelt.Engine
	errs httpserver.ErrorResponder
}

func newRouteServer(e *toolbelt.Engine, opts []Option) *server {
	s := &server{e: e, errs: writeError}
	for _, o := range opts {
		if o != nil {
			o(s)
		}
	}
	return s
}

// writeError is the default refusal writer: httpserver's envelope, with this
// package's remediation for a code httpserver does not list.
func writeError(w http.ResponseWriter, r *http.Request, status int, code httpserver.ErrorCode, msg string) {
	httpserver.WriteErrorBody(w, status, newErrorResponse(r, code, msg))
}

// newErrorResponse is httpserver.NewErrorResponse with the remediation of a
// code this package owns.
func newErrorResponse(r *http.Request, code httpserver.ErrorCode, msg string) httpserver.ErrorResponse {
	env := httpserver.NewErrorResponse(r, code, msg)
	if spec, ok := codeSpecs[code]; ok && env.Remediation == "" {
		env.Remediation = spec.Remediation
	}
	return env
}
