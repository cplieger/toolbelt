package httpapi

import (
	"maps"
	"net/http"
	"reflect"
	"strconv"
	"time"

	"github.com/cplieger/go/core/errcode"
	"github.com/cplieger/go/httpserver/v3"
	"github.com/cplieger/toolbelt/v3"
)

// codeSpecs holds exactly the codes this package answers besides the
// httpserver codes it writes; httpservertest.CheckCodeSpecs holds it to the
// source. Every refusal here changes nothing, so each is safe to resend.
var codeSpecs = map[errcode.Code]errcode.Spec{
	"tool_inventory_failed":            {Status: http.StatusInternalServerError, Remediation: "Retry the request; if it fails again, the server log's line for this request id carries the operating-system reason, when the failure has one.", NoEffect: true},
	"tool_exists":                      {Status: http.StatusConflict, Remediation: "Pick another name, or change the existing entry with PATCH.", NoEffect: true},
	"tool_body_too_large":              {Status: http.StatusRequestEntityTooLarge, Remediation: "Send a request body of at most 64 KiB.", NoEffect: true},
	"tool_manifest_invalid":            {Status: http.StatusBadRequest, Remediation: "Fix the key or field the message names in tools.json on disk.", NoEffect: true},
	"tool_has_dependents":              {Status: http.StatusConflict, Remediation: "Remove or disable the tools listed in dependents first, or ask the person, and resend with those names in force to include them.", NoEffect: true},
	toolbelt.ErrorCodeForgeRateLimited: {Status: http.StatusServiceUnavailable, Remediation: "Retry after rate_limit.reset_at, or later when it is absent. When an anonymous client spent its hourly quota, a forge client that carries a credential raises it.", NoEffect: true},
	"tool_essential":                   {Status: http.StatusConflict, Remediation: "Keep the tool: the product that serves this API needs it.", NoEffect: true},
	"tool_disabled":                    {Status: http.StatusConflict, Remediation: "Enable the tool's entry, then install it.", NoEffect: true},
	"tool_not_configured":              {Status: http.StatusConflict, Remediation: "This server has no catalog refresh configured, so the request cannot run here.", NoEffect: true},
	toolbelt.ErrorCodeAptUnavailable:   {Status: http.StatusConflict, Remediation: "Install apt packages only where the server runs as root on a Debian-based image, or pick another source.", NoEffect: true},
	queueFullCode:                      {Status: http.StatusServiceUnavailable, Remediation: "Retry once a queued job finishes.", NoEffect: true},
	"tool_upstream_failed":             {Status: http.StatusBadGateway, Remediation: "The tool's registry or the outbound proxy failed or sent an answer that does not decode; retry later, and check the proxy if one is set.", NoEffect: true},
	"tool_upstream_refused":            {Status: http.StatusBadGateway, Remediation: "The tool's registry refused the request in a way a retry will not fix; check the tool's source and version.", NoEffect: true},
	shuttingDownCode:                   {Status: http.StatusServiceUnavailable, Remediation: "Retry after the server restarts.", NoEffect: true},
}

const (
	// queueRetry is about one job's run: the queue takes a job again once one
	// finishes.
	queueRetry = 10 * time.Second
	// shutdownRetry covers a container restart.
	shutdownRetry = 30 * time.Second
)

// queueFullCode and shuttingDownCode are named once for their several uses.
const (
	queueFullCode    = "tool_queue_full"
	shuttingDownCode = "tool_shutting_down"
)

// codeFacts holds each code's [Code] facts besides its code and status.
var codeFacts = map[errcode.Code]Code{
	"tool_has_dependents":              {Detail: reflect.TypeFor[DependentsDetail]()},
	"tool_essential":                   {Detail: reflect.TypeFor[EssentialDetail]()},
	toolbelt.ErrorCodeForgeRateLimited: {Detail: reflect.TypeFor[RateLimitDetail]()},
	queueFullCode:                      {RetryAfter: queueRetry},
	shuttingDownCode:                   {RetryAfter: shutdownRetry},
}

// CodeSpecs returns every code this package answers that httpserver's own
// CodeSpecs does not list, with its status and default remediation, for an
// application's error catalog. The map is the caller's own copy.
func CodeSpecs() map[errcode.Code]errcode.Spec {
	return maps.Clone(codeSpecs)
}

// codeOf is the route table's entry for name, its status read from the one
// spec that owns it: this package's, else httpserver's. name is a plain string
// because httpservertest.CheckCodeSpecs counts a constant passed as an
// errcode.Code as a write, which would hide a code no refusal answers.
func codeOf(name string) Code {
	c := errcode.Code(name)
	spec, ok := codeSpecs[c]
	if !ok {
		spec = httpserver.CodeSpecs()[c]
	}
	out := codeFacts[c]
	out.Code, out.Status = name, spec.Status
	return out
}

// Option configures Handler and Routes; a nil Option is skipped.
type Option func(*server)

// WithErrors sets the writer of every plain refusal, such as an app's catalog
// responder; the last one given wins, and nil means the default envelope with
// this package's remediation. The refusals with extra fields
// (tool_has_dependents, tool_essential, forge_rate_limited) are always
// written here, with their remediation from CodeSpecs.
func WithErrors(r httpserver.ErrorResponder) Option {
	if r == nil {
		r = writeError
	}
	return func(s *server) { s.errs = r }
}

// WithOwnOriginCheck turns the origin check here off, for a host whose own
// middleware checks every write before it reaches these routes; without such
// middleware nothing does. The check here is net/http's CrossOriginProtection:
// a write passes when its Sec-Fetch-Site is same-origin or none, when it has no
// Sec-Fetch-Site and its Origin's host is the request's Host, or when it has
// neither header, as a program's request does.
func WithOwnOriginCheck() Option {
	return func(s *server) { s.ownOriginCheck = true }
}

// server is what every route reads: the engine and the refusal writer.
type server struct {
	e              *toolbelt.Engine
	errs           httpserver.ErrorResponder
	ownOriginCheck bool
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

// refuse writes a plain refusal through the configured writer, with the
// Retry-After its code states.
func (s *server) refuse(w http.ResponseWriter, r *http.Request, status int, code errcode.Code, msg string) {
	if d := codeFacts[code].RetryAfter; d > 0 {
		setRetryAfter(w, d)
	}
	s.errs(w, r, status, code, msg)
}

// setRetryAfter states d in whole seconds, rounded up, and at least one.
func setRetryAfter(w http.ResponseWriter, d time.Duration) {
	secs := int64(d / time.Second)
	if d%time.Second > 0 {
		secs++
	}
	w.Header().Set("Retry-After", strconv.FormatInt(max(secs, 1), 10))
}

// writeError is the default refusal writer: httpserver's envelope, with this
// package's remediation for a code httpserver does not list.
func writeError(w http.ResponseWriter, r *http.Request, status int, code errcode.Code, msg string) {
	httpserver.WriteErrorBody(w, status, newErrorResponse(r, code, msg))
}

// newErrorResponse is httpserver.NewErrorResponse with the remediation of a
// code this package owns.
func newErrorResponse(r *http.Request, code errcode.Code, msg string) httpserver.ErrorResponse {
	env := httpserver.NewErrorResponse(r, code, msg)
	if spec, ok := codeSpecs[code]; ok && env.Remediation == "" {
		env.Remediation = spec.Remediation
	}
	return env
}
