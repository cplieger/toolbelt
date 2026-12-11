// Package httpapi is the HTTP projection of a toolbelt Engine: one REST
// route per Engine method, JSON in and out, no auth and no SSE. Consumers
// wrap the handler in their own stack, behind their own origin and CSRF
// guard, which this package does not apply, and follow jobs through the
// Engine's Config callbacks or the jobs route.
//
// A route with a request type takes exactly one JSON value, not null, with no
// unknown or repeated member and only Unicode text: anything else is 400
// bad_request, and a body over 64 KiB is
// 413 tool_body_too_large. A route without one ignores any body. A change over
// a tools.json on disk the engine refuses is 400 tool_manifest_invalid.
//
// Mutations return 202 with the enqueued job (null when none was needed). A
// refusal is 409 coded tool_exists,
// tool_has_dependents, tool_essential, tool_disabled, tool_not_configured or
// tool_apt_unavailable. A GitHub API rate limit is 503 coded
// github_rate_limited; a job it failed carries error_code and rate_limit. A
// job the queue cannot take is 503 coded tool_queue_full or
// tool_shutting_down, and once the engine is shutting down GET {prefix} is
// 503 tool_shutting_down too. Each code's detail member and Retry-After wait
// are its [Code] facts. A failure of the engine's own files is 500 with fixed
// text (tool_inventory_failed on GET {prefix}, internal_error elsewhere); its
// detail goes onto the host's access log line through httpserver.AddLogAttrs,
// beside the request id.
//
// GET /search returns installable hits, and with &unavailable=1 the catalog
// entries nothing can install (see [SearchResponse]). Every response carries
// Cache-Control: no-store; a value already set is left as deliberate.
package httpapi

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"reflect"
	"slices"
	"strings"
	"time"

	"github.com/cplieger/go/httpserver/v3"
	"github.com/cplieger/go/jsonx"
	"github.com/cplieger/go/textsafe"
	"github.com/cplieger/toolbelt/v3"
	"github.com/cplieger/toolbelt/v3/internal/storefault"
	"github.com/cplieger/toolbelt/v3/internal/weburl"
)

// maxBodyBytes caps JSON request bodies: tool definitions are small.
const maxBodyBytes = 64 << 10

// The resend classes of the write routes; docs/http-api.md defines each.
const (
	resendConverging  = "converging"
	resendDuplicating = "duplicating"
)

const (
	// cacheControlHeader is the response header this package owns.
	cacheControlHeader = "Cache-Control"
	// noStorePolicy is the policy it states: nothing this control plane
	// answers may be stored by a cache, shared or private.
	noStorePolicy = "no-store"
)

// JobResponse is the 202 body of every mutating route.
type JobResponse struct {
	Job *toolbelt.Job `json:"job"`
}

// SearchHit is one catalog search result. A projection of
// toolbelt.CatalogEntry without the embedded install definition (an
// implementation detail no client needs).
type SearchHit struct {
	Name        string `json:"name"`
	Description string `json:"description,omitempty"`
	Source      string `json:"source"`
	// Version is the catalog's default pinned version, set only for
	// entries without an upstream version source (manual installs).
	Version string `json:"version,omitempty"`
	// Reason says why the hit cannot be installed: the registry backend
	// that defeated the compiler, or for a Debian package
	// [toolbelt.AptUnavailableReason]. Set only alongside Unavailable.
	Reason string `json:"reason,omitempty"`
	// Match names which field the query hit — see [toolbelt.MatchKind].
	// Empty for the featured set and for an unavailable hit. On the wire
	// because a client cannot derive it: aliases are not projected here,
	// so a hit on `rg` would look like a description match otherwise.
	Match    string `json:"match,omitempty"`
	Featured bool   `json:"featured,omitempty"`
	Lsp      bool   `json:"lsp,omitempty"`
	// Unavailable marks a hit the catalog knows about and cannot
	// install, with Reason naming the registry backend that defeated the
	// compiler. Such a hit is informational: a client must not offer an
	// install for it, and the engine refuses one anyway.
	//
	// Both fields are omitempty, so an installable hit serialises exactly
	// as it did before this pair existed.
	Unavailable bool `json:"unavailable,omitempty"`
	// Apt marks a Debian package rather than a catalog entry. Version
	// then carries the distro's candidate, which routinely differs from
	// the catalog's version for the same tool, and the row's install lands
	// in the container layer rather than on the persistent volume.
	Apt bool `json:"apt,omitempty"`
}

// SearchResponse is the search route's body: installable hits merged
// into one relevance order via [toolbelt.Match] (catalog and Debian, not
// concatenated — a bare concatenation put every catalog hit ahead of
// every Debian one regardless of score), then the opt-in unavailable
// block, kept separate and unranked since ranking a dead end above a
// live option would be wrong.
//
// AptAvailable distinguishes "no Debian package matched" from "the
// package list could not be consulted" — identical in an empty result,
// opposite in meaning. AptState says which of the two reasons the list
// could not be consulted, which is what lets a client report a pending
// condition instead of asserting an absence.
type SearchResponse struct {
	// AptState names what the Debian corpus could say — see
	// [toolbelt.AptState] for the three values. Absent from an engine
	// predating the field, where AptAvailable is the whole answer.
	AptState string `json:"apt_state,omitempty"`
	// AptReason says why apt cannot install here, set only when AptState
	// is unavailable, so a client can say why even when no Debian hit
	// reaches the unavailable block.
	AptReason string      `json:"apt_reason,omitempty"`
	Results   []SearchHit `json:"results"`
	// Matched is how many rows the query matched across the blocks
	// Results holds, before each was cut to its cap. It is the
	// denominator Truncated has no room for, so a client can say "25 of
	// 61" instead of stating a cut it cannot size. Same population as
	// Truncated: an unavailable block the caller did not ask for is not
	// counted. Absent when the query matched nothing, and from an engine
	// predating the field.
	Matched      int  `json:"matched,omitempty"`
	AptAvailable bool `json:"apt_available"`
	// Truncated reports a CUT: some block in Results matched more rows than
	// the reply carries, so a client showing "N results" is showing fewer than
	// the query found. It is judged only over the blocks the reply holds, so
	// an unavailable block the caller did not ask for never sets it, and a
	// reply carrying every row the query matched is never flagged.
	Truncated bool `json:"truncated"`
}

// JobsResponse is the jobs route's body: the active job (with output
// tail) and recent history.
type JobsResponse struct {
	Active *toolbelt.Job   `json:"active,omitempty"`
	Recent []*toolbelt.Job `json:"recent"`
}

// DependentsResponse is the 409 tool_has_dependents envelope.
type DependentsResponse struct {
	httpserver.ErrorResponse
	DependentsDetail
}

// DependentsDetail names the enabled tools that block a remove or disable.
type DependentsDetail struct {
	Dependents []string `json:"dependents"`
}

// EssentialResponse is the 409 tool_essential envelope.
type EssentialResponse struct {
	httpserver.ErrorResponse
	EssentialDetail
}

// EssentialDetail is [toolbelt.EssentialError]'s fields.
type EssentialDetail struct {
	Tool      string `json:"tool"`
	Dependent string `json:"dependent,omitempty"`
}

// RateLimitResponse is the 503 github_rate_limited envelope.
type RateLimitResponse struct {
	httpserver.ErrorResponse
	RateLimitDetail
}

// RateLimitDetail is the limit GitHub's API refused under.
type RateLimitDetail struct {
	RateLimit toolbelt.GitHubRateLimit `json:"rate_limit"`
}

// RemoveResponse rides a 409-free DELETE alongside the job (dependents
// is populated on forced cascades so the client can report what else
// was removed).
type RemoveResponse struct {
	Job        *toolbelt.Job `json:"job"`
	Dependents []string      `json:"dependents,omitempty"`
}

// UpdateRequest is the update route's body: the tools to update, or, when
// Names is empty ({}), every unpinned, enabled tool.
type UpdateRequest struct {
	Names []string `json:"names,omitempty"`
}

// ReconcileRequest is the reconcile route's body: mode "missing" or "full",
// as [toolbelt.ReconcileMissing] and [toolbelt.ReconcileFull].
type ReconcileRequest struct {
	Mode string `json:"mode"`
}

// OKResponse is the cancel route's body.
type OKResponse struct {
	OK bool `json:"ok"`
}

// SearchQuery is the search route's query.
type SearchQuery struct {
	Q string `json:"q,omitempty"`
	// Unavailable opts into the uninstallable block: present and empty,
	// 1, true, yes or on.
	Unavailable string `json:"unavailable,omitempty"`
}

// RemoveQuery is the delete route's query: Force 1 or true cascades.
type RemoveQuery struct {
	Force string `json:"force,omitempty"`
}

// NameParams is the path of the routes under /{name}.
type NameParams struct {
	Name string `json:"name"`
}

// JobParams is the cancel route's path.
type JobParams struct {
	ID string `json:"id"`
}

// Code is one error code a route can answer, with the facts a host's error
// catalog records for it.
type Code struct {
	// Detail is the struct whose members the code's envelope carries beside
	// httpserver.ErrorResponse's; nil when it carries none.
	Detail reflect.Type
	Code   string
	Status int
	// RetryAfter is the wait every answer's Retry-After header states; 0 when
	// it states none or, for github_rate_limited, a wait of its own until
	// GitHub's reset.
	RetryAfter time.Duration
}

// Route is one route of the projection, for a host that binds each route
// itself instead of mounting Handler. A nil type means none: no path
// wildcard, no body, no query key read.
type Route struct {
	Params   reflect.Type
	Request  reflect.Type
	Query    reflect.Type
	Response reflect.Type
	// Handler serves the route over e, with the package's cache policy.
	// It reads path wildcards with PathValue, so the host's pattern must
	// name them as Suffix does.
	Handler func(e *toolbelt.Engine) http.Handler
	Method  string
	// Suffix is appended to the mount prefix; "" is the prefix itself.
	Suffix string
	// Name is the route's <area>.<verb> name, unique in the table.
	Name string
	// Resend is a write route's resend class, converging or duplicating
	// (docs/http-api.md); empty on a read.
	Resend string
	// Codes is every error code the route can answer, in a stable order.
	Codes  []Code
	Status int
}

var (
	codeInventoryFailed = codeOf("tool_inventory_failed")
	codeNotFound        = codeOf("not_found")
	codeInternal        = codeOf("internal_error")
	codeShuttingDown    = codeOf("tool_shutting_down")
	// engineCodes are the codes writeEngineError answers with.
	engineCodes = []Code{
		codeOf("tool_exists"),
		codeOf("tool_has_dependents"),
		codeOf(toolbelt.ErrorCodeGitHubRateLimited),
		codeOf("tool_essential"),
		codeNotFound,
		codeOf("tool_disabled"),
		codeOf("tool_not_configured"),
		codeOf(toolbelt.ErrorCodeAptUnavailable),
		codeOf("tool_queue_full"),
		codeShuttingDown,
		codeOf("tool_upstream_failed"),
		codeOf("tool_manifest_invalid"),
		codeOf("bad_request"),
		codeInternal,
	}
	// bodyCodes are a mutation's codes when it takes a body.
	bodyCodes = append(slices.Clone(engineCodes), codeOf("tool_body_too_large"))
)

// Routes returns the projection's routes in table order: the routes
// Handler serves.
func Routes(opts ...Option) []Route {
	out := make([]Route, 0, len(routes))
	for i := range routes {
		rt := &routes[i]
		h := rt.h
		out = append(out, Route{
			Handler: func(e *toolbelt.Engine) http.Handler {
				s := newRouteServer(e, opts)
				return withNoStore(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { h(s, w, r) }))
			},
			Params:   rt.params,
			Request:  rt.request,
			Query:    rt.query,
			Response: rt.response,
			Method:   rt.method,
			Suffix:   rt.suffix,
			Name:     rt.name,
			Resend:   rt.resend,
			Codes:    slices.Clone(rt.codes),
			Status:   rt.status,
		})
	}
	return out
}

// routeHandler is the shape of every entry in the route table: the
// engine the projection reads, plus the standard http pair.
type routeHandler func(s *server, w http.ResponseWriter, r *http.Request)

// route is one route of the projection. Field order is
// fieldalignment's, not the reading order; the table below uses keyed
// literals so it reads method, path, handler regardless.
type route struct {
	params, request, query, response reflect.Type
	// h serves the route.
	h routeHandler
	// method is the HTTP method the ServeMux pattern is anchored to.
	method string
	// suffix is appended to the mount prefix to form the pattern's path
	// ("" is the prefix itself); wildcards use ServeMux "{name}" syntax.
	suffix       string
	name, resend string
	codes        []Code
	status       int
}

// routes is the projection's complete route table and the single source
// of truth for it: Handler registers exactly these, and the package's
// tests enumerate the same slice, so a route added here inherits the
// cache-policy coverage without the tests being touched.
var routes = []route{
	{
		method: http.MethodGet, suffix: "", name: "tools.inventory", h: getInventory, response: reflect.TypeFor[toolbelt.Inventory](),
		codes: []Code{codeInventoryFailed, codeShuttingDown}, status: http.StatusOK,
	},
	{
		method: http.MethodGet, suffix: "/search", name: "tools.search", h: getSearch,
		query: reflect.TypeFor[SearchQuery](), response: reflect.TypeFor[SearchResponse](), status: http.StatusOK,
	},
	{
		method: http.MethodGet, suffix: "/jobs", name: "jobs.list", h: func(s *server, w http.ResponseWriter, _ *http.Request) { getJobs(s.e, w) },
		response: reflect.TypeFor[JobsResponse](), status: http.StatusOK,
	},
	{
		method: http.MethodGet, suffix: "/catalog", name: "catalog.info", h: func(s *server, w http.ResponseWriter, _ *http.Request) { getCatalog(s.e, w) },
		response: reflect.TypeFor[toolbelt.CatalogInfo](), status: http.StatusOK,
	},
	{
		method: http.MethodPost, suffix: "/catalog/refresh", name: "catalog.refresh", resend: resendDuplicating, h: postCatalogRefresh,
		response: reflect.TypeFor[JobResponse](), codes: engineCodes, status: http.StatusAccepted,
	},
	{
		method: http.MethodPost, suffix: "", name: "tools.add", resend: resendConverging, h: postAdd,
		request: reflect.TypeFor[toolbelt.AddRequest](), response: reflect.TypeFor[JobResponse](), codes: bodyCodes, status: http.StatusAccepted,
	},
	{
		method: http.MethodPost, suffix: "/update", name: "tools.update", resend: resendDuplicating, h: postUpdate,
		request: reflect.TypeFor[UpdateRequest](), response: reflect.TypeFor[JobResponse](), codes: bodyCodes, status: http.StatusAccepted,
	},
	{
		method: http.MethodPatch, suffix: "/{name}", name: "tools.patch", resend: resendConverging, h: patchTool, params: reflect.TypeFor[NameParams](),
		request: reflect.TypeFor[toolbelt.PatchRequest](), response: reflect.TypeFor[JobResponse](), codes: bodyCodes, status: http.StatusAccepted,
	},
	{
		method: http.MethodPost, suffix: "/{name}/install", name: "tools.install", resend: resendDuplicating, h: postInstall, params: reflect.TypeFor[NameParams](),
		response: reflect.TypeFor[JobResponse](), codes: engineCodes, status: http.StatusAccepted,
	},
	{
		method: http.MethodDelete, suffix: "/{name}", name: "tools.remove", resend: resendConverging, h: deleteTool, params: reflect.TypeFor[NameParams](),
		query: reflect.TypeFor[RemoveQuery](), response: reflect.TypeFor[RemoveResponse](), codes: engineCodes, status: http.StatusAccepted,
	},
	{
		method: http.MethodPost, suffix: "/jobs/{id}/cancel", name: "jobs.cancel", resend: resendConverging, h: postCancel, params: reflect.TypeFor[JobParams](),
		response: reflect.TypeFor[OKResponse](), codes: []Code{codeNotFound}, status: http.StatusOK,
	},
	{
		method: http.MethodPost, suffix: "/reconcile", name: "tools.reconcile", resend: resendDuplicating, h: postReconcile,
		request: reflect.TypeFor[ReconcileRequest](), response: reflect.TypeFor[JobResponse](), codes: bodyCodes, status: http.StatusAccepted,
	},
}

// Handler builds the projection's routes under prefix, mounted at both the exact prefix and the subtree:
//
//	h := httpapi.Handler(engine, "/api/tools")
//	mux.Handle("/api/tools", h)
//	mux.Handle("/api/tools/", h)
//
// Every response carries Cache-Control: no-store unless already set. A request no route
// serves gets 404 not_found, or 405 method_not_allowed with Allow, through WithErrors' writer.
func Handler(e *toolbelt.Engine, prefix string, opts ...Option) http.Handler {
	s := newRouteServer(e, opts)
	prefix = strings.TrimSuffix(prefix, "/")
	mux := http.NewServeMux()
	for i := range routes {
		h := routes[i].h
		mux.HandleFunc(routes[i].method+" "+prefix+routes[i].suffix, func(w http.ResponseWriter, r *http.Request) {
			h(s, w, r)
		})
	}
	return withNoStore(withEnvelopeRefusals(s, mux))
}

// withEnvelopeRefusals answers the mux's own 404 and 405 through s's error
// writer, keeping the mux's Allow and dropping a host's preset Content-Length
// as http.Error does. The mux's path-cleaning redirect, which can also have an
// empty pattern, and its 400 for a "*" request pass through.
// The probe pass runs no route: for an empty pattern the mux returns only its
// own synthesised handlers, none of which reads the body.
func withEnvelopeRefusals(s *server, mux *http.ServeMux) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.RequestURI == "*" {
			mux.ServeHTTP(w, r)
			return
		}
		if _, pattern := mux.Handler(r); pattern != "" {
			mux.ServeHTTP(w, r)
			return
		}
		probe := &refusalProbe{header: http.Header{}}
		mux.ServeHTTP(probe, r)
		switch probe.status {
		case http.StatusMethodNotAllowed:
			w.Header().Del("Content-Length")
			w.Header().Set("Allow", probe.header.Get("Allow"))
			s.refuse(w, r, http.StatusMethodNotAllowed, "method_not_allowed", "method not allowed")
		case http.StatusNotFound:
			w.Header().Del("Content-Length")
			s.refuse(w, r, http.StatusNotFound, "not_found", "not found")
		default:
			mux.ServeHTTP(w, r)
		}
	})
}

// refusalProbe records the status and headers of the mux's own refusal and
// drops its plain-text body.
type refusalProbe struct {
	header http.Header
	status int
}

func (p *refusalProbe) Header() http.Header       { return p.header }
func (*refusalProbe) Write(b []byte) (int, error) { return len(b), nil }
func (p *refusalProbe) WriteHeader(status int)    { p.status = status }

// withNoStore states the package's cache policy before h runs: upstream
// of every route, every error writer, and the mux's own 404/405/redirect
// responses, and before any handler can call WriteHeader (after which a
// header set here would be ignored). A value already present is left
// alone; see the package doc for why.
func withNoStore(h http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if w.Header().Get(cacheControlHeader) == "" {
			w.Header().Set(cacheControlHeader, noStorePolicy)
		}
		h.ServeHTTP(w, r)
	})
}

func getInventory(s *server, w http.ResponseWriter, r *http.Request) {
	e := s.e
	inv, err := e.Inventory()
	if errors.Is(err, toolbelt.ErrShuttingDown) {
		s.refuse(w, r, http.StatusServiceUnavailable, "tool_shutting_down", err.Error())
		return
	}
	if err != nil {
		logDetail(r, err)
		s.refuse(w, r, http.StatusInternalServerError, "tool_inventory_failed", "the tool inventory could not be read")
		return
	}
	for i := range inv.Tools {
		inv.Tools[i].Description = textsafe.SanitizeSingleLine(inv.Tools[i].Description)
	}
	httpserver.WriteJSON(w, inv)
}

// searchUnavailableParam opts a caller INTO the uninstallable block;
// absent means hidden. Hidden by default because a UI offering installs
// has no use for a row it cannot act on, while an agent reading this
// API benefits from knowing why a tool cannot be installed rather than
// getting an empty result. A per-request parameter serves both without
// a deployment flag.
const searchUnavailableParam = "unavailable"

func getSearch(s *server, w http.ResponseWriter, r *http.Request) {
	e := s.e
	q := r.URL.Query().Get("q")
	sc := e.SearchWithCounts(q)
	httpserver.WriteJSON(w, searchReply(&sc, q, searchWantsUnavailable(r)))
}

// searchReply assembles the search route's body from one engine answer;
// withUnavailable adds the opt-in uninstallable block.
func searchReply(sc *toolbelt.SearchCounts, q string, withUnavailable bool) SearchResponse {
	merged := mergeSearchHits(sc.Installable, sc.Apt, q)
	res := SearchResponse{
		Results:      make([]SearchHit, 0, len(merged)+len(sc.Unavailable)+len(sc.AptUnavailable)),
		AptState:     string(sc.AptState),
		AptReason:    sc.AptReason,
		Matched:      sc.InstallableMatched + sc.AptMatched,
		AptAvailable: sc.AptAvailable,
		Truncated:    sc.InstallableMatched > len(sc.Installable) || sc.AptMatched > len(sc.Apt),
	}
	res.Results = append(res.Results, merged...)
	if withUnavailable {
		for i := range sc.Unavailable {
			res.Results = append(res.Results, searchHit(&sc.Unavailable[i], true))
		}
		res.Results = append(res.Results, unavailableAptHits(sc.AptUnavailable, sc.AptReason)...)
		res.Matched += sc.UnavailableMatched + sc.AptUnavailableMatched
		res.Truncated = res.Truncated || sc.UnavailableMatched > len(sc.Unavailable) ||
			sc.AptUnavailableMatched > len(sc.AptUnavailable)
	}
	for i := range res.Results {
		res.Results[i].Description = textsafe.SanitizeSingleLine(res.Results[i].Description)
		res.Results[i].Reason = textsafe.SanitizeSingleLine(res.Results[i].Reason)
	}
	return res
}

// mergeSearchHits projects both installable corpora into ONE
// relevance-ordered list, stamping each hit's match kind on the way.
//
// A pure function of its inputs: apt needs root, so a test driving the
// route can only exercise this merge on a privileged host — this way
// the ordering gets a test that runs on every CI runner.
//
// Sort is skipped for an empty query (the featured set): every hit
// scores 0 then, so sorting would discard Featured's by-name order for
// the length tie-break instead.
func mergeSearchHits(catalog []toolbelt.CatalogEntry, apt []toolbelt.AptHit, query string) []SearchHit {
	// The score is an implementation detail of the ranking and never
	// reaches the wire, unlike the match kind, which is a contract.
	type ranked struct {
		hit  SearchHit
		rank toolbelt.Rank
	}
	scored := make([]ranked, 0, len(catalog)+len(apt))
	add := func(hit SearchHit, aliases []string) {
		kind, score := toolbelt.Match(hit.Name, aliases, hit.Description, query)
		hit.Match = string(kind)
		scored = append(scored, ranked{hit: hit, rank: toolbelt.Rank{Name: hit.Name, Score: score}})
	}
	for i := range catalog {
		add(searchHit(&catalog[i], false), catalog[i].Aliases)
	}
	for i := range apt {
		add(SearchHit{
			Name:        apt[i].Name,
			Description: apt[i].Description,
			Source:      toolbelt.SourceApt + ":" + apt[i].Name,
			Version:     apt[i].Candidate,
			Apt:         true,
		}, nil)
	}
	if strings.TrimSpace(query) != "" {
		slices.SortStableFunc(scored, func(a, b ranked) int {
			return toolbelt.CompareRank(a.rank, b.rank)
		})
	}
	hits := make([]SearchHit, 0, len(scored))
	for i := range scored {
		hits = append(hits, scored[i].hit)
	}
	return hits
}

// unavailableAptHits projects the Debian packages apt cannot install here
// as the catalog's uninstallable entries are projected: flagged, with the
// reason, and no candidate version.
func unavailableAptHits(apt []toolbelt.AptHit, reason string) []SearchHit {
	hits := make([]SearchHit, 0, len(apt))
	for i := range apt {
		hits = append(hits, SearchHit{
			Name:        apt[i].Name,
			Description: apt[i].Description,
			Source:      toolbelt.SourceApt + ":" + apt[i].Name,
			Apt:         true,
			Unavailable: true,
			Reason:      reason,
		})
	}
	return hits
}

// searchWantsUnavailable reads the opt-in parameter. A bare
// `?unavailable` counts too: a caller writing that plainly means yes.
func searchWantsUnavailable(r *http.Request) bool {
	qs := r.URL.Query()
	if !qs.Has(searchUnavailableParam) {
		return false
	}
	switch strings.ToLower(strings.TrimSpace(qs.Get(searchUnavailableParam))) {
	case "", "1", "true", "yes", "on":
		return true
	default:
		return false
	}
}

// searchHit projects a catalog entry, dropping the embedded install
// definition no client needs.
func searchHit(e *toolbelt.CatalogEntry, unavailable bool) SearchHit {
	return SearchHit{
		Name:        e.Name,
		Description: e.Description,
		Source:      e.Source,
		Version:     e.Version,
		Featured:    e.Featured,
		Lsp:         e.Lsp,
		Unavailable: unavailable,
		Reason:      e.Reason,
	}
}

func getJobs(e *toolbelt.Engine, w http.ResponseWriter) {
	active, recent := e.Jobs()
	if recent == nil {
		recent = []*toolbelt.Job{}
	}
	httpserver.WriteJSON(w, JobsResponse{Active: active, Recent: recent})
}

func getCatalog(e *toolbelt.Engine, w http.ResponseWriter) {
	info := e.CatalogInfo()
	info.URL, _ = weburl.New(info.URL).Origin()
	info.Refs, info.Commits = displayRefs(info.Refs, info.Commits)
	httpserver.WriteJSON(w, info)
}

// displayRefs cleans each ref key and tag, keeping each kept key's commit,
// which a loaded catalog holds as hex under a ref's name. Keys that clean to
// the same text are all dropped, since no one of them is the right answer.
func displayRefs(refs, commits map[string]string) (outRefs, outCommits map[string]string) {
	outRefs = make(map[string]string, len(refs))
	outCommits = map[string]string{}
	collided := map[string]bool{}
	for k, v := range refs {
		key := textsafe.SanitizeSingleLine(k)
		if _, dup := outRefs[key]; dup || collided[key] {
			delete(outRefs, key)
			delete(outCommits, key)
			collided[key] = true
			continue
		}
		outRefs[key] = textsafe.SanitizeSingleLine(v)
		if c, ok := commits[k]; ok {
			outCommits[key] = c
		}
	}
	return outRefs, outCommits
}

func postCatalogRefresh(s *server, w http.ResponseWriter, r *http.Request) {
	e := s.e
	job, err := e.RefreshCatalog()
	if err != nil {
		s.writeEngineError(w, r, err)
		return
	}
	httpserver.WriteJSONStatus(w, http.StatusAccepted, JobResponse{Job: job})
}

func postAdd(s *server, w http.ResponseWriter, r *http.Request) {
	e := s.e
	var req toolbelt.AddRequest
	if !s.decodeBody(w, r, &req) {
		return
	}
	job, err := e.Add(r.Context(), &req)
	if err != nil {
		s.writeEngineError(w, r, err)
		return
	}
	httpserver.WriteJSONStatus(w, http.StatusAccepted, JobResponse{Job: job})
}

func postUpdate(s *server, w http.ResponseWriter, r *http.Request) {
	e := s.e
	var req UpdateRequest
	if !s.decodeBody(w, r, &req) {
		return
	}
	job, err := e.Update(req.Names...)
	if err != nil {
		s.writeEngineError(w, r, err)
		return
	}
	httpserver.WriteJSONStatus(w, http.StatusAccepted, JobResponse{Job: job})
}

func patchTool(s *server, w http.ResponseWriter, r *http.Request) {
	e := s.e
	var req toolbelt.PatchRequest
	if !s.decodeBody(w, r, &req) {
		return
	}
	job, err := e.Patch(r.PathValue("name"), req)
	if err != nil {
		s.writeEngineError(w, r, err)
		return
	}
	httpserver.WriteJSONStatus(w, http.StatusAccepted, JobResponse{Job: job})
}

func postInstall(s *server, w http.ResponseWriter, r *http.Request) {
	e := s.e
	job, err := e.Install(r.PathValue("name"))
	if err != nil {
		s.writeEngineError(w, r, err)
		return
	}
	httpserver.WriteJSONStatus(w, http.StatusAccepted, JobResponse{Job: job})
}

func deleteTool(s *server, w http.ResponseWriter, r *http.Request) {
	e := s.e
	// The route's ?force=1 is the caller's cascade intent; the two engine
	// methods are what that intent selects.
	force := r.URL.Query().Get("force") == "1" || r.URL.Query().Get("force") == "true"
	remove := e.Remove
	if force {
		remove = e.RemoveWithDependents
	}
	job, dependents, err := remove(r.PathValue("name"))
	if err != nil {
		s.writeEngineError(w, r, err)
		return
	}
	httpserver.WriteJSONStatus(w, http.StatusAccepted, RemoveResponse{Job: job, Dependents: dependents})
}

func postReconcile(s *server, w http.ResponseWriter, r *http.Request) {
	var req ReconcileRequest
	if !s.decodeBody(w, r, &req) {
		return
	}
	var mode toolbelt.ReconcileMode
	switch req.Mode {
	case "missing":
		mode = toolbelt.ReconcileMissing
	case "full":
		mode = toolbelt.ReconcileFull
	default:
		s.refuse(w, r, http.StatusBadRequest, "bad_request", `mode must be "missing" or "full"`)
		return
	}
	job, _, err := s.e.Reconcile(mode)
	if err != nil {
		s.writeEngineError(w, r, err)
		return
	}
	httpserver.WriteJSONStatus(w, http.StatusAccepted, JobResponse{Job: job})
}

func postCancel(s *server, w http.ResponseWriter, r *http.Request) {
	e := s.e
	if !e.CancelJob(r.PathValue("id")) {
		s.refuse(w, r, http.StatusNotFound, "not_found", "no such job")
		return
	}
	httpserver.WriteJSON(w, OKResponse{OK: true})
}

// decodeBody decodes the body into v as exactly one JSON value, not null, with
// no unknown or repeated member and only Unicode text, answering the refusal
// itself; it reports whether v holds
// the body. The whole body is read first, so the size cap is judged on every
// byte sent, with or without a Content-Length, before any syntax error.
func (s *server) decodeBody(w http.ResponseWriter, r *http.Request, v any) bool {
	httpserver.LimitBody(w, r, maxBodyBytes)
	data, err := io.ReadAll(r.Body)
	if err == nil {
		err = decodeStrict(data, v)
	}
	if err != nil {
		s.bodyRefusal(w, r, err)
		return false
	}
	return true
}

// decodeStrict is decodeBody's judgement of the bytes read: jsonx refuses
// text that is not Unicode, a repeated member and trailing data, then a strict
// encoding/json pass refuses an unknown member, which jsonx does not.
func decodeStrict(data []byte, v any) error {
	data = bytes.Trim(data, " \t\r\n")
	// A null decodes into v as a no-op, which would read as the defaults.
	if len(data) == 0 || string(data) == "null" {
		return errNoBody
	}
	lim := jsonx.Limits{MaxBytes: len(data), RefuseNoncharacters: true}
	if err := jsonx.Unmarshal(data, v, lim); errors.Is(err, jsonx.ErrTrailingData) {
		return httpserver.ErrTrailingData
	} else if err != nil {
		return err
	}
	strict := json.NewDecoder(bytes.NewReader(data))
	strict.DisallowUnknownFields()
	return strict.Decode(v)
}

// errNoBody refuses an empty or null body on a route that takes one.
var errNoBody = errors.New("a JSON request body is required; send {} for the defaults")

// bodyRefusal answers a failed body read: 413 past the route's cap, else 400
// with fixed text, since a decoder's message quotes the sender's own bytes.
func (s *server) bodyRefusal(w http.ResponseWriter, r *http.Request, err error) {
	if tooLarge, ok := errors.AsType[*http.MaxBytesError](err); ok {
		s.refuse(w, r, http.StatusRequestEntityTooLarge, "tool_body_too_large", fmt.Sprintf("request body exceeds %d KiB", tooLarge.Limit>>10))
		return
	}
	msg := badBodyReason
	switch {
	case errors.Is(err, errNoBody):
		msg = errNoBody.Error()
	case errors.Is(err, httpserver.ErrTrailingData):
		msg = httpserver.ErrTrailingData.Error()
	case errors.Is(err, jsonx.ErrInvalidUTF8):
		msg = errBodyText.Error()
	case errors.Is(err, jsonx.ErrDuplicateKey):
		msg = errBodyRepeat.Error()
	}
	s.refuse(w, r, http.StatusBadRequest, "bad_request", msg)
}

// errBodyText and errBodyRepeat are the 400 texts for a body the JSON grammar
// accepts and decodeStrict still refuses.
var (
	errBodyText   = errors.New("a string in the request body is not valid Unicode text or holds a noncharacter; remove that character and resend")
	errBodyRepeat = errors.New("the request body names one member twice; send each member once")
)

// badBodyReason is the 400 text for any body that failed to read or decode:
// malformed JSON, a wrong type, an unknown member, or a read the client cut
// short.
const badBodyReason = "the request body is not a JSON object this route accepts; check the member names and types in the API reference"

// writeEngineError maps engine sentinels onto wire responses. A store
// failure is checked first: its text names host paths, whatever it wraps.
func (s *server) writeEngineError(w http.ResponseWriter, r *http.Request, err error) {
	var dep *toolbelt.DependentsError
	var ess *toolbelt.EssentialError
	var rl *toolbelt.GitHubRateLimitError
	switch {
	case storefault.Is(err):
		logDetail(r, err)
		s.refuse(w, r, http.StatusInternalServerError, "internal_error", "internal error")
	case errors.As(err, &dep):
		httpserver.WriteErrorBody(w, http.StatusConflict, DependentsResponse{
			ErrorResponse: newErrorResponse(r, "tool_has_dependents", dep.Error()),
			Dependents:    dep.Dependents,
		})
	case errors.As(err, &rl):
		if !rl.Reset.IsZero() {
			setRetryAfter(w, time.Until(rl.Reset))
		}
		httpserver.WriteErrorBody(w, http.StatusServiceUnavailable, RateLimitResponse{
			ErrorResponse: newErrorResponse(r, toolbelt.ErrorCodeGitHubRateLimited, err.Error()),
			RateLimit:     rl.Wire(),
		})
	case errors.As(err, &ess):
		httpserver.WriteErrorBody(w, http.StatusConflict, EssentialResponse{
			ErrorResponse: newErrorResponse(r, "tool_essential", ess.Error()),
			Tool:          ess.Tool,
			Dependent:     ess.Dependent,
		})
	case errors.Is(err, toolbelt.ErrNotFound):
		s.refuse(w, r, http.StatusNotFound, "not_found", err.Error())
	case errors.Is(err, toolbelt.ErrExists):
		s.refuse(w, r, http.StatusConflict, "tool_exists", err.Error())
	case errors.Is(err, toolbelt.ErrDisabled):
		s.refuse(w, r, http.StatusConflict, "tool_disabled", err.Error())
	case errors.Is(err, toolbelt.ErrRefreshNotConfigured):
		s.refuse(w, r, http.StatusConflict, "tool_not_configured", err.Error())
	case errors.Is(err, toolbelt.ErrAptUnavailable):
		s.refuse(w, r, http.StatusConflict, toolbelt.ErrorCodeAptUnavailable, err.Error())
	case errors.Is(err, toolbelt.ErrQueueFull):
		s.refuse(w, r, http.StatusServiceUnavailable, "tool_queue_full", err.Error())
	case errors.Is(err, toolbelt.ErrShuttingDown):
		s.refuse(w, r, http.StatusServiceUnavailable, "tool_shutting_down", err.Error())
	case errors.Is(err, toolbelt.ErrUpstream):
		s.refuse(w, r, http.StatusBadGateway, "tool_upstream_failed", err.Error())
	case errors.Is(err, toolbelt.ErrManifestInvalid):
		s.refuse(w, r, http.StatusBadRequest, "tool_manifest_invalid", err.Error())
	default:
		s.refuse(w, r, http.StatusBadRequest, "bad_request", err.Error())
	}
}

// logDetail puts a server fault's text on the host's access log line, which
// carries the request id the refusal answers with.
func logDetail(r *http.Request, err error) {
	httpserver.AddLogAttrs(r.Context(), slog.String("error", err.Error()))
}
