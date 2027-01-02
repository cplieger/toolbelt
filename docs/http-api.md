# The REST handler

This page lists the routes `toolbelt/httpapi` serves, what each returns, and how it handles caching. It is for a developer exposing the engine to a web UI or to another process. For a web UI, [`@cplieger/ui/tools`](https://github.com/cplieger/ui/blob/dev/docs/screens/tools.md) makes these calls and draws the page, from version 1.3 of `@cplieger/ui` on.

## Mounting it

`httpapi.Handler(engine, prefix)` returns an `http.Handler` with one route per engine call. Mount it at the prefix and at the prefix with a trailing slash:

```go
h := httpapi.Handler(engine, "/api/tools")
mux.Handle("/api/tools", h)
mux.Handle("/api/tools/", h)
```

Every refusal a route writes is the standard error envelope, and this package's own codes carry their remediation. An app with an error catalog passes `httpapi.WithErrors(catalog.Responder())` to `Handler` or `Routes`, so the plain refusals go through it, and adds `httpapi.CodeSpecs()` to the catalog. The refusals with extra fields, `tool_has_dependents`, `tool_essential` and `forge_rate_limited`, keep this package's writer. The last `WithErrors` given wins, `WithErrors(nil)` restores the default writer, and a nil option is skipped.

A host that binds every route itself, with its own types and access rule per route, calls `httpapi.Routes()` instead. Each `Route` carries its method, its path suffix under your prefix, its `Name` (`<area>.<verb>`, unique in the table), the Go types of its path wildcards, body, query and reply, its success status, a write's `Resend` class, every error code it can answer, and `Handler(engine)`, which serves it with the cache policy below. Each `Code` carries its status, its `RetryAfter` wait and, for a refusal with extra members, its `Detail` type. Bind each one at `Method + " " + prefix + Suffix`, so the handler can read its wildcards. `Handler` serves exactly these routes.

`Resend` says what sending a write again changes:

- `converging`: a repeat changes nothing once the first applied (add, patch, remove, cancel).
- `duplicating`: a repeat queues more work (install, update, reconcile, catalog refresh).

The handler has no authentication. Put your own in front of every route, reads included.

A write that a page of another site sends is refused with `403 cross_origin_refused`, so such a page cannot make a visitor's browser install a tool. The check reads the headers a browser sets, `Sec-Fetch-Site` and `Origin`. A request without both, such as one from `curl` or from your own program, passes.

If a proxy in front of your app rewrites the `Host` header, make it keep the original one. A browser that reaches your app over plain HTTP sends only `Origin`, which the check compares with `Host`.

If your app's own middleware already checks the origin of every write, pass `httpapi.WithOwnOriginCheck()` to `Handler` or `Routes`. The check here is then off, so pass it only when nothing reaches these routes around your middleware. An app whose page has another origin than its API needs the same option, with a check of its own that accepts that page.

The check does not replace a list of the host names your app answers to. Without such a list, a page can point its own name at your server's address and read and write as if it came from your app. A gate that accepts only loopback connections does not stop that either.

For who may read the jobs and inventory routes, see [Job output](security-model.md#job-output).

The handler speaks JSON in both directions. A route that takes a body decodes exactly one JSON value. It refuses an empty or `null` body, an unknown member, a member named twice, text that is not Unicode, and malformed or trailing JSON with `400 bad_request`, in fixed text that does not quote the body. A member in another letter case, such as `Names` for `names`, is unknown. Behind httpserver's `Logging`, the access line of a refused JSON body names its class as `reason`, such as `trailing_data`, while the line has room for it (the line keeps eight added attributes). An empty, blank or `null` body, one over 64 KiB and one the client cut short carry none. A body over 64 KiB, counted on the bytes read, is `413 tool_body_too_large`. A route that takes no body ignores one.

## Routes

| Route | Engine call | Notes |
| --- | --- | --- |
| `GET {prefix}` | `Inventory` | An installed row carries `installed_at`, when its current version was installed, and `updated_at`, when its install state last changed, failures included, both in Unix milliseconds. A row installed by an engine that did not record the install time has no `installed_at` until its next install. `latest` is the version an update of all tools would take. `waiting_version` is one that `min_release_age_days` holds back, and `waiting_until` the end of its wait in Unix milliseconds. `incomplete_version` is the maker's newest release when it has [no file for this machine](how-it-works.md#which-version-an-update-takes). `server_error` says why an installed language server cannot serve, when your overlay names its [`lsp_command`](configuration.md#config-fields). It is absent when the server answered, was not asked yet or took too long to say. `own` lists [the app's own tools](how-it-works.md#the-apps-own-tools), each with the `version` the app wants, the `installed_version` that works now and a `last_error`. No route changes them |
| `GET {prefix}/search?q=` | `SearchWithCounts` | Add `&unavailable=1` to include tools the catalog cannot install and, from the package list already on disk, Debian packages apt cannot install here, each with the reason. See below. A search that reaches the engine once it is shutting down is 503 `tool_shutting_down` |
| `POST {prefix}` | `Add` | 202 `{job}`, with a null job for a template. 409 `tool_exists` for a name already in the manifest, before any version lookup |
| `PATCH {prefix}/{name}` | `Patch` | Merges fields into an entry. A field the entry refuses, such as `python` on an entry that is not `pip:`, is 400 `bad_request`. A version, python or `allow_scripts` change on an enabled entry starts a reinstall, enabling installs and disabling uninstalls, and a `requires` change that names a tool with no enabled entry installs that tool. 409 `tool_has_dependents` with the names |
| `POST {prefix}/{name}/install` | `Install` | 409 `tool_disabled` on a template |
| `POST {prefix}/update` | `Update` | `{"names": [...]}`, or `{}` for every unpinned, enabled tool. A missing body is 400 |
| `DELETE {prefix}/{name}?force=<name>&force=<name>` | `Remove` | 202 `{job, dependents}`. 409 `tool_has_dependents` when `force` leaves out an enabled entry that needs the tool. 409 `tool_essential` whatever `force` says |
| `GET {prefix}/jobs` | `Jobs` | `{active, waiting, recent}`: the running job, those behind it in the order they will run, and up to 10 ended ones, newest first. While no job runs, `active` is the first that waits, so read its `state`. Those that have run carry `output_tail`, as [Job output](security-model.md#job-output) describes. A cancelled job carries `cancel_cause` when the engine knows who cancelled it. A failed job carries `error_code` when the engine names its reason: `forge_rate_limited`, with `rate_limit`, `tool_apt_unavailable` or `tool_dpkg_interrupted` |
| `POST {prefix}/jobs/{id}/cancel` | `CancelJob` | The job reports `cancel_cause: caller` |
| `GET {prefix}/catalog` | `CatalogInfo` | Where the live catalog came from and how fresh it is. `refs` maps each registry to its tag and `commits` to the commit that tag named. `url` carries only the refresh URL's scheme and host. `skipped` counts the entries that need a newer version of your app |
| `POST {prefix}/catalog/refresh` | `RefreshCatalog` | 202 `{job}`. 409 `tool_not_configured` without `Config.Refresh` |
| `GET {prefix}/settings` | `Settings` | `{"min_release_age_days": 0}`, the choices that hold for every tool |
| `PUT {prefix}/settings` | `SetSettings` | The same object, which it also answers. Every field is required. It applies at the next update and starts no job |
| `POST {prefix}/reconcile` | `Reconcile` | `{"mode": "missing"}` or `{"mode": "full"}`. 202 `{job}`, with a null job when the manifest and the state are empty |

Edit `tools.json` through the Go API (`ParseManifest`, `ReplaceManifest`) or on disk. The REST handler does not serve the file.

`POST {prefix}` takes `name` and the optional `source` (required when the catalog does not know the name), `version`, `description`, `origin`, `install`, `uninstall`, `probe`, `python`, `requires`, `version_args`, `allow_scripts`, `prereleases`, `pin` and `disabled`. An empty `version_args` takes the catalog's.

`PATCH` takes any of `version`, `pin`, `disabled`, `description`, `origin`, `requires`, `install`, `uninstall`, `probe`, `python`, `version_args`, `allow_scripts` and `prereleases`, plus `force`, the names of the enabled entries that may be disabled with a tool they need, directly or through another entry. When it leaves one out, the call answers 409 `tool_has_dependents` and changes nothing. `source` and `release` are not patchable: to change a tool's source, remove it and add it again. An empty `origin` or `probe` clears it. A `prereleases` change applies at the next update with no job. A `probe` or `version_args` change applies at the next install check with no job. An empty `version_args` list clears it, so the check only requires the tool to answer `--version`, and an update to answer it as well as the installed version does. A `version` alone lasts until the next update of all tools, except on a `manual` entry, which has no updates. Send `pin` with it to keep it. `python` applies only to a `pip:` entry and `allow_scripts` only to an `npm:` entry. A change of either reinstalls an enabled entry. A `pin` change on an enabled `apt:` entry returns the job that sets the package's dpkg hold. A `requires` change on an enabled entry returns the job that adds or enables each tool it names that has no enabled entry, and returns a null job when every one has.

`DELETE` takes the same names in the query, separated by commas, and removes those entries with the tool. The names stand in the 409's `dependents` and on the inventory row. Show them to the person who decides, and send back the ones they said yes to. When one of them is essential, the call is refused whole.

With `?output=<id>`, `GET {prefix}/jobs` gives the output of that job alone. Use it when you poll: the output of every job can be 256 KiB each.

Every word of `q` has to stand in the name, an alias or the description of a tool, as a part of it, without case and accents. So `git diff` finds a tool whose description has both words anywhere, behind those that have them side by side. What stands in double quotes is looked for as one piece. Search results leave out each entry's embedded install definition. In the reply, `truncated` is true when a block was cut to its limit, and `matched` is how many rows the query found before the cut. `apt_state` is `unavailable`, `indexing` or `available`, and `apt_available` gives the same answer as a bool. When `apt_state` is `unavailable`, `apt_reason` says why, for example `apt packages need the container to run as root`. It answers even when no package list is on disk, where the reply holds no Debian packages at all.

A search can run `apt-get update`. The first time a search or an install needs the host's apt package list, the engine checks whether `/var/lib/apt/lists` holds a package list. When it holds none, the engine runs `apt-get update`, which reaches the host's configured apt sources, writes the lists there and runs any apt hooks the host configures. It runs by itself: whoever stops waiting for it does not end it. When it reaches none of the sources or only some, the engine uses what is there and runs it again for the next search or install that needs the list, a minute later at the earliest. That wait doubles with each failure in a row, up to 15 minutes.

Where apt can install, a search starts a background load of the package list when none is loaded, when the loaded one is more than 24 hours old or from before the last `apt-get update`, and when a failed update is due again. Searches answer `apt_state: indexing` until a list is in memory, and a loaded list keeps answering while a newer one loads or after a load fails. Each installable Debian package in a reply costs one local `apt-cache policy` attempt, eight at most within 10 seconds. Where apt cannot install, the first search waits for one local read of the list already on disk, whether or not it asks for `unavailable=1`.

`GET {prefix}` checks each enabled tool through its package record, its files or a command with a time limit, and caches the answer in memory. That command runs with the engine's permissions. No `GET` writes the manifest or the install state. A list load writes a log line, as does a failed load or update.

## What each route refuses with

A client branches on these statuses and codes. A `4xx` or `503` refusal changes nothing. Beyond each row:

- `POST {prefix}`, `PATCH`, `POST /update` and `POST /reconcile` decode one JSON value: an empty or `null` body, an unknown member, a member named twice, text that is not Unicode, and malformed or trailing JSON are `400 bad_request`, and a body over 64 KiB is `413 tool_body_too_large`.
- `POST {prefix}`, `PATCH` and `DELETE` answer `400 tool_manifest_invalid` while `tools.json` on disk is a document the engine refuses, such as a hand edit with a typo. `POST /{name}/install` and `POST /reconcile` answer the same once `SyncManifest` has adopted an invalid `tools.json`. The message names the parse error. Fix the file, or replace it through `ReplaceManifest`.
- Every route that queues a job answers `503 tool_shutting_down` once the engine is shutting down, except `POST /reconcile` over an empty manifest and state, which answers `202` with a null job.
- Every route but the `GET` ones answers `403 cross_origin_refused` to a page of another site, unless you pass `WithOwnOriginCheck()`.
- A path no route matches is `404 not_found`, and a method its path does not serve is `405 method_not_allowed` with an `Allow` header naming the methods it does serve. Both are the standard envelope, written through `WithErrors`' writer. A host that binds `Routes` itself answers these.

| Route | Refusals |
| --- | --- |
| `GET {prefix}` | `500 tool_inventory_failed`, `503 tool_shutting_down` |
| `GET {prefix}/search` | none |
| `GET {prefix}/jobs` | none |
| `GET {prefix}/catalog` | none |
| `POST {prefix}/catalog/refresh` | `409 tool_not_configured` without `Config.Refresh`, `503 tool_queue_full` |
| `POST {prefix}` | `400 bad_request` for an invalid field, an unknown tool with no source or a version lookup that fails another way, such as a registry 4xx, `409 tool_exists`, `409 tool_apt_unavailable`, `500 internal_error`, `502 tool_upstream_failed` for a version lookup a retry can clear, `502 tool_upstream_refused` for one the registry refuses with a 5xx no retry clears, `503 forge_rate_limited`, `503 tool_queue_full` |
| `PATCH {prefix}/{name}` | `400 bad_request` for an invalid field, `404 not_found`, `409 tool_has_dependents`, `500 internal_error`, `503 tool_queue_full` |
| `POST {prefix}/{name}/install` | `400 tool_manifest_invalid` once `SyncManifest` has adopted an invalid `tools.json`, `404 not_found`, `409 tool_disabled`, `500 internal_error`, `503 tool_queue_full` |
| `POST {prefix}/update` | `400 bad_request` for a missing or `null` body or an invalid name, `503 tool_queue_full` |
| `DELETE {prefix}/{name}` | `404 not_found`, `409 tool_has_dependents` when `force` leaves one out, `409 tool_essential`, `500 internal_error`, `503 tool_queue_full` |
| `POST {prefix}/jobs/{id}/cancel` | `404 not_found` |
| `POST {prefix}/reconcile` | `400 bad_request` for a mode other than `missing` or `full`, `400 tool_manifest_invalid` once `SyncManifest` has adopted an invalid `tools.json`, `500 internal_error` |

`500` means the engine's own files could not be read or written. Its text is fixed, and the operating-system reason goes to your access log.

## Replies and refusals

A change returns `202 {"job": ...}`, with a null job when nothing needed doing. [What each route refuses with](#what-each-route-refuses-with) lists the statuses and codes. Every refusal body a route writes has `code`, `message`, `remediation` and `request_id`, and so does `Handler`'s `404 not_found` for a path no route matches and `405 method_not_allowed`, with `Allow`, for a method its path does not serve. `request_id` is the ID httpserver v3's `WithRequestID` stored in the request's context, or a fresh one, and the handler sets the `X-Request-ID` header to it when the response has none yet. Serve the handler behind httpserver v3's `Logging`, or store your own ID with `httpserver.WithRequestID`, so the body and the header carry one ID. A failed job's reason is the job's own `error` field. A refusal is `409` with a coded error:

- `tool_exists` marks an add of a name the manifest already holds.
- `tool_has_dependents` names the enabled tools that need this one, directly or through other tools, enabled, disabled or not yet added, in a `dependents` array.
- `tool_essential` marks a tool your product declares it needs.
- `tool_disabled` marks an install sent to a template.
- `tool_not_configured` marks a catalog refresh on an engine without `Config.Refresh`.
- `tool_apt_unavailable` marks an `apt:` add with no version where apt cannot work (not root, or no apt-get), since apt picks the version. The message is the reason. An `apt:` job that fails for it carries `error_code: tool_apt_unavailable`.

`tool_essential` also carries `tool`, the tool the request would remove, and `dependent` when the essential tool is one that requires it. `tool_queue_full` and `tool_shutting_down` carry `Retry-After` (10 and 30 seconds), and `forge_rate_limited` carries it up to `rate_limit.reset_at` when it names one. While `tools.json` on disk is a document the engine refuses, a change (`POST {prefix}`, `PATCH`, `DELETE`) is `400 tool_manifest_invalid`, naming the parse error but not the file's path, and so are `POST {prefix}/{name}/install` and `POST {prefix}/reconcile` once `SyncManifest` has adopted that file. Fixing the file, or replacing it through `ReplaceManifest`, clears it. Any other failure of the engine's own files (`tools.json` or the state file, an unreadable `tools-state.json` included) is `500` with fixed text: `tool_inventory_failed` on `GET {prefix}`, `internal_error` on a change. Its operating-system reason, such as `permission denied`, goes onto the host's `Logging` access line as `reason` beside the request ID, empty when the failure has none. Neither the reason nor the error's text reaches the client, and the text stays off the log too.

A `POST {prefix}` with no version takes the one your overlay [holds the tool at](configuration.md#config-fields), or else looks up the latest version first. That lookup ends after 45 seconds, since a proxy such as nginx ends the whole call after 60. In a new container, an `apt:` tool can need longer, while the list of Debian packages is fetched. The fetch goes on, so a later try finds it. It answers `502 tool_upstream_failed` when that time is over and when a retry can help, which a client may retry later. That is when the registry does not answer, answers 408, 429 or a 5xx other than the ones below, or sends an answer that does not decode or, for npm, PyPI, crates.io and the release lists of Node.js and Go, names no version. From the Go module proxy, it is also an answer the proxy protocol or the module version rules rule out. That is a 2xx other than 200, a version list with a line that does not start with a version, an `@latest` whose `Version` or `Time` does not decode as the go command decodes them, or whose `Version` is not a version of the module, or a go.mod the lookup reads that the proxy does not serve. It is also a go.mod read for retractions that does not parse or has a `retract` directive the lookup cannot read, where the go command's lax read would skip that directive, or apply the interval it can read and drop the tokens after it, or a picked version's go.mod that does not parse strictly, names no module or declares a path that is not a module path. A registry 5xx that no retry clears, a 501, 505, 506, 508, 510, 511 or 600 and above, answers `502 tool_upstream_refused` instead, which a client should not retry.

The outbound proxy's failures answer `502 tool_upstream_failed` when it cannot be reached, times out, closes the connection or cuts off its own TLS handshake. So does an HTTP proxy answering the tunnel request with a 5xx other than 501, 505, 506, 508, 510 and 511. A SOCKS5 proxy's reply of general failure, unreachable network or host, refused connection or expired TTL answers the same.

Every other failure stays `400 bad_request`. That covers a registry 4xx, such as a 404 for a mistyped package or a repository with no release, and a lookup that finds only prereleases for a tool that takes none, which for a Go module counts the versions left after its retractions. From the Go module proxy it covers a module whose every listed version is retracted, and one whose picked version's go.mod declares another module path or has a `replace` or `exclude` directive, which `go install` refuses. It also covers a 200 answer over the size cap, and a TLS handshake that is refused, a certificate that fails verification included. A 2xx other than 200 from the Go module proxy stays `502` even past the size cap, since its status decides first. Any other answer from the proxy stays `400` too: a rejected login, an HTTP 403, those six HTTP 5xx statuses and any other SOCKS5 reply. So does a failure of your `Config.Proxy` function. A GitHub or GitLab read is classed by the rules below.

A job the queue cannot take gets a `503` reply: `tool_queue_full` when 8 jobs already wait, a queued reconcile and `check-servers` job not counted, which a client may retry once one finishes, and `tool_shutting_down` once the engine is shutting down, which `GET {prefix}` and `GET {prefix}/search` also answer then. A refused `POST {prefix}`, `PATCH` or `DELETE` changes nothing.

A version lookup or asset listing on GitHub or GitLab goes through forgeapi, and forgeapi's own word on its failure decides its class:

- `502 tool_upstream_failed` when forgeapi marks it retryable or it timed out. An unreachable proxy is retryable. So is a 2xx answer forgeapi could not decode (`validation`). So is an answer that named another resource than the one asked, or carried paging data forgeapi refuses (`answer_mismatch`).
- `502 tool_upstream_refused` for a 5xx forgeapi does not mark retryable.
- `400 bad_request` otherwise. That covers a repository or release the forge does not find, a 2xx answer over forgeapi's 8 MiB bound, a proxy setting the anonymous client refuses and a proxy's permanent refusal (`proxy_refused`).
- `400 bad_request` too for a tag or release list the engine cannot read whole, and the message names why. The forge may not end the list within 20 pages. GitHub may withhold a page's rows under single sign-on. The forge may name no new page to continue from, such as a page the engine already read. Your client's page budget may let no page be read at all.

The `validation` and `answer_mismatch` rules cover the forge's answers only. A refusal from your client's credential source keeps forgeapi's word, since the source, not the forge, refused that attempt. The message names the forge and, for a `*forgeapi.Error`, that error's own text: forgeapi's operation, code, status and message, from which forgeapi redacts every secret the exchange carried. A `*forgeapi.Error` your own adapter builds carries whatever text the adapter put in it.

Any other error your reader returns reads as `GitHub read failed` or `GitLab read failed`, its own text left out. One that is `context.DeadlineExceeded`, such as your reader's own deadline, reads as `timed out` and is retryable. An error whose first `*forgeapi.Error` is nil, or that holds a nil one anywhere, reads as `failed` and keeps nothing of it. The code is the engine's class of the read: a toolbelt error that your reader's own error holds does not change it.

A read that fails once its own context was cancelled or passed its deadline reads as `canceled`, or as `timed out` and retryable, whatever error your reader returned. Only the context's error stays under it, so it carries no `rate_limit`, and a repository move met then is not followed.

A request that a GitHub or GitLab rate limit stops before any job starts gets a `503` reply with the code `forge_rate_limited`. That happens, for example, when `POST {prefix}` looks up the latest version. A job that fails for the same reason carries `error_code: forge_rate_limited`. Both carry a `rate_limit` object:

```json
{"family": "github", "reset_at": 1791192600000, "authenticated": false}
```

`family` is `github` or `gitlab`, the forge whose limit stopped the read. `reset_at` is in Unix milliseconds. Where forgeapi held the read and names the hold's end, it is that end.

Where the budget is spent, it is the budget's reset, or the `Retry-After` delay counted from when toolbelt classed the failed read, when that is later. It is left out when neither is known. Otherwise it is that `Retry-After` time, or one minute after toolbelt classed the failed read when the forge names none. A time outside 1 to 2^53-1 Unix milliseconds counts as none.

`authenticated` is false when the client that read sends no credential. `secondary` is true when GitHub refused under its limit on bursts of requests rather than its hourly limit, or held the read under a hold such a limit set.

An apt job that apt refused because an earlier dpkg run was interrupted carries `error_code: tool_dpkg_interrupted` and no `rate_limit`. An operator runs `dpkg --configure -a` as root, then installs again.

To follow job progress, use the `Config` callbacks or poll `GET {prefix}/jobs`.

## Cache policy

Every response carries `Cache-Control: no-store`, including success bodies, rejected requests, engine errors, and the router's own 404, 405 and redirect replies. You need no no-store middleware of your own.

A `Cache-Control` your stack already set on the response is left as it is, the same rule `httpserver.JSONHeaders` applies to `X-Content-Type-Options`. A stricter policy such as `no-store, no-cache, must-revalidate`, or a weaker one on purpose, stays yours to set.
