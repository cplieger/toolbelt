# The REST handler

This page lists the routes `toolbelt/httpapi` serves, what each returns, and how it handles caching. It is for a developer exposing the engine to a web UI or to another process.

## Mounting it

`httpapi.Handler(engine, prefix)` returns an `http.Handler` with one route per engine call. Mount it at the prefix and at the prefix with a trailing slash:

```go
h := httpapi.Handler(engine, "/api/tools")
mux.Handle("/api/tools", h)
mux.Handle("/api/tools/", h)
```

Every refusal a route writes is the standard error envelope, and this package's own codes carry their remediation. An app with an error catalog passes `httpapi.WithErrors(catalog.Responder())` to `Handler` or `Routes`, so the plain refusals go through it, and adds `httpapi.CodeSpecs()` to the catalog. The two refusals with extra fields, `has_dependents` and `github_rate_limited`, keep this package's writer.

A host that binds every route itself, with its own types and access rule per route, calls `httpapi.Routes()` instead. Each `Route` carries its method, its path suffix under your prefix, the Go types of its path wildcards, body, query and reply, its success status, every error code it can answer with that code's status, and `Handler(engine)`, which serves it with the cache policy below. Bind each one at `Method + " " + prefix + Suffix`, so the handler can read its wildcards. `Handler` serves exactly these routes.

The handler has no authentication and adds no middleware except its own cache policy. Wrap it in your own stack, such as an origin check or a gate that accepts only loopback connections. It speaks JSON in both directions and caps a request body at 64 KiB.

## Routes

| Route | Engine call | Notes |
| --- | --- | --- |
| `GET {prefix}` | `Inventory` | An installed row carries `installed_at`, when its current version was installed, and `updated_at`, when its install state last changed, failures included, both in Unix milliseconds. A row installed by an engine that did not record the install time has no `installed_at` until its next install |
| `GET {prefix}/search?q=` | `SearchWithCounts` | Add `&unavailable=1` to include tools the catalog cannot install and, from the package list already on disk, Debian packages apt cannot install here, each with the reason. See below |
| `POST {prefix}` | `Add` | 202 `{job}`, with a null job for a template |
| `PATCH {prefix}/{name}` | `Patch` | Merges fields into an entry. A source, version or python change on an enabled entry starts a reinstall, enabling installs and disabling uninstalls, and a `requires` change that names a tool with no enabled entry installs that tool. 409 `has_dependents` with the names |
| `POST {prefix}/{name}/install` | `Install` | 409 `disabled` on a template |
| `POST {prefix}/update` | `Update` | Optional `{"names": [...]}` body |
| `DELETE {prefix}/{name}?force=1` | `Remove` or `RemoveWithDependents` | 202 `{job, dependents}`. 409 without `force`. 409 `essential` whatever `force` says |
| `GET {prefix}/jobs` | `Jobs` | The active job carries its output tail. A cancelled job carries `cancel_cause`. A failed job carries `error_code` when the engine names its reason: `github_rate_limited`, with `rate_limit`, or `dpkg_interrupted` |
| `POST {prefix}/jobs/{id}/cancel` | `CancelJob` | The job reports `cancel_cause: caller` |
| `GET {prefix}/catalog` | `CatalogInfo` | Where the live catalog came from and how fresh it is. `url` carries only the refresh URL's scheme and host |
| `POST {prefix}/catalog/refresh` | `RefreshCatalog` | 202 `{job}`. 409 `not_configured` without `Config.Refresh` |

`POST {prefix}` takes `name` and the optional `source` (required when the catalog does not know the name), `version`, `description`, `origin`, `install`, `uninstall`, `probe`, `python`, `requires`, `version_args`, `pin` and `disabled`. An empty `version_args` takes the catalog's.

`PATCH` takes any of `source`, `version`, `pin`, `disabled`, `description`, `origin`, `requires`, `install`, `uninstall`, `probe`, `python` and `version_args`, plus `force` to disable a tool that enabled entries require, which disables them and every enabled entry that needs them. A `source` is checked as `POST {prefix}` checks it: an enabled entry needs one that installs, and a template may set it empty to take the catalog's. A source change on an enabled entry returns a job that uninstalls what the old source installed and then installs from the new one, and a source change on a template is only recorded. The engine records which source installed each tool, so an install, a disable or a reconcile that finds a tool installed from another source than its entry names uninstalls it with that source first, also after a cancelled job or a restart. A source change drops the old source's version, `probe`, `version_args`, `install`, `uninstall` and, off `pip:`, `python`, then fills them from the catalog's entry for the new source, as `POST {prefix}` does. Without a catalog version, the new source's latest is resolved when it installs. A field sent in the same request, an empty one included, wins over both. A source change keeps `requires`, and a `requires` sent in the same request replaces it. An empty `origin` or `probe` clears it. A `probe` or `version_args` change applies at the next install check with no job. An empty `version_args` list clears it, so the check only requires the tool to answer `--version`. `python` applies only to a `pip:` entry. A `pin` change on an enabled `apt:` entry returns the job that sets the package's dpkg hold. A `requires` change on an enabled entry returns the job that adds or enables each tool it names that has no enabled entry, and returns a null job when every one has.

`DELETE` takes `force` in the query, which removes every enabled entry that needs the tool, directly or through another entry. A cascade that includes an essential tool is refused whole.

Search results leave out each entry's embedded install definition. In the reply, `truncated` is true when a block was cut to its limit, and `matched` is how many rows the query found before the cut. `apt_state` is `unavailable`, `indexing` or `available`, and `apt_available` gives the same answer as a bool. When `apt_state` is `unavailable`, `apt_reason` says why, for example `apt packages need the container to run as root`. It answers even when no package list is on disk, where the reply holds no Debian packages at all.

## Replies and refusals

A change returns `202 {"job": ...}`, with a null job when nothing needed doing. Every refusal body a route writes has `code`, `message`, `remediation` and `request_id`. `request_id` is the ID httpserver v2's `WithRequestID` stored in the request's context, or a fresh one, and the handler sets the `X-Request-ID` header to it when the response has none yet. Serve the handler behind httpserver v2's `Logging`, or store your own ID with `httpserver.WithRequestID`, so the body and the header carry one ID. A failed job's reason is the job's own `error` field. A refusal is `409` with a coded error:

- `has_dependents` names the enabled tools that need this one, directly or through other tools, enabled, disabled or not yet added, in a `dependents` array.
- `essential` marks a tool your product declares it needs.
- `disabled` marks an install sent to a template.
- `not_configured` marks a catalog refresh on an engine without `Config.Refresh`.

A job the queue cannot take gets a `503` reply: `queue_full` when 8 jobs already wait, which a client may retry once one finishes, and `shutting_down` once the engine is shutting down, which `GET {prefix}` also answers then. A refused `POST {prefix}`, `PATCH` or `DELETE` changes nothing.

A request that a GitHub rate limit stops before any job starts gets a `503` reply with the code `github_rate_limited`. That happens, for example, when `POST {prefix}` looks up the latest version. A job that fails for the same reason carries `error_code: github_rate_limited`. An apt job that apt refused because an earlier dpkg run was interrupted carries `error_code: dpkg_interrupted` and no `rate_limit`; an operator runs `dpkg --configure -a` as root, then installs again. Both carry a `rate_limit` object:

```json
{"reset_at": 1791192600000, "limit": 60, "authenticated": false}
```

`reset_at` is in Unix milliseconds. For a limit on bursts of requests that names no time, it is one minute after the refusal. `limit` is the hourly limit, left out when GitHub did not send it. `authenticated` is false when the request carried no token. `secondary` is true when GitHub refused under its limit on bursts of requests rather than its hourly limit.

To follow job progress, use the `Config` callbacks or poll `GET {prefix}/jobs`.

## Cache policy

Every response carries `Cache-Control: no-store`, including success bodies, rejected requests, engine errors, and the router's own 404, 405 and redirect replies. You need no no-store middleware of your own.

A `Cache-Control` your stack already set on the response is left as it is, the same rule `httpserver.JSONHeaders` applies to `X-Content-Type-Options`. A stricter policy such as `no-store, no-cache, must-revalidate`, or a weaker one on purpose, stays yours to set.
