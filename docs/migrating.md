# Migrating

This page lists each change that needs something from your code or your operators, with the steps to take. Each entry names the first pre-release that carries it.

## Upgrading to v3.16.0

### From v3.16.0-dev.8: refusal bodies are the v2 error envelope

The module moved to `github.com/cplieger/go/httpserver/v2` and `github.com/cplieger/go/scheduler/v2`. Every refusal a route of the REST handler writes now carries `code`, `message`, `remediation` and `request_id`. The router's own 404 and 405, for a path or a method no route matches, stay Go's plain-text replies. The refusal text moved from `error` to `message`. A failed job still carries its own reason in the job's `error` field, which did not change. The `has_dependents` and `github_rate_limited` bodies embed the same envelope and add their own `dependents` and `rate_limit` fields. In Go, `httpapi.DependentsResponse` and `httpapi.RateLimitResponse` embed `httpserver.ErrorResponse` in place of their own `Error` and `Code` fields, and their `Code` is an `httpserver.ErrorCode` instead of a `string`.

`request_id` is the request ID that httpserver v2's `WithRequestID` stored in the request's context, or a fresh one when the context has none ([`NewErrorResponse`](https://github.com/cplieger/go/blob/httpserver/v2.0.0-dev.7/httpserver/json.go#L127)). The handler sets `X-Request-ID` to it only when the response has no `X-Request-ID` yet ([`WriteErrorBody`](https://github.com/cplieger/go/blob/httpserver/v2.0.0-dev.7/httpserver/json.go#L151)). A middleware that sets the header but stores its ID where v2 cannot read it, such as httpserver v1's `Logging`, therefore gets a body whose `request_id` differs from the header.

Steps:

1. Show a refusal from `message` instead of `error`. Keep reading a failed job's reason from the job's `error`.
2. Branch on `code`, whose values are unchanged.
3. Code that reads `DependentsResponse` or `RateLimitResponse` in Go reads `Message` and `Code` through the embedded `httpserver.ErrorResponse`, and converts the code where it needs a string: `string(resp.Code)`. A composite literal cannot name a promoted field, so it names the embedded envelope:

   ```go
   httpapi.DependentsResponse{
       ErrorResponse: httpserver.ErrorResponse{Code: "has_dependents", Message: msg},
       Dependents:    names,
   }
   ```

4. Give the handler one request ID in both places: serve it behind httpserver v2's `Logging`, which stores the ID in the context and sets the header, or store the ID your own middleware puts in `X-Request-ID` with v2's `httpserver.WithRequestID` before the handler runs.

### From v3.16.0-dev.13: `Handler` and `Routes` take options

`httpapi.Handler(e, prefix)` became `Handler(e, prefix, opts ...Option)` and `httpapi.Routes()` became `Routes(opts ...Option)`. A call compiles unchanged. A variable, field or parameter typed `func(*toolbelt.Engine, string) http.Handler` or `func() []httpapi.Route` no longer accepts them.

Steps:

1. Change such a type to `func(*toolbelt.Engine, string, ...httpapi.Option) http.Handler` or `func(...httpapi.Option) []httpapi.Route`, or wrap the call in a function literal of the old type.
2. An app with its own error catalog may pass `httpapi.WithErrors(catalog.Responder())` so the plain refusals go through it, and add `httpapi.CodeSpecs()` to the catalog. Without it, the package's own writer answers, now with each code's remediation filled.

### From v3.16.0-dev.28: the engine owns every process it starts

No API changes, but behaviour does:

- Each command the engine runs, whether a package manager, a `manual` script, apt, dpkg or an install check, starts in its own session and process group. When the command exits, or its job is cancelled, the engine ends every process left in the command's original process group, with SIGTERM and then SIGKILL. A process a `manual` install script leaves in that group is ended with its job. A process that leaves the group, with `setsid` or `setpgid`, is not ended, so a script must not leave one behind. A script that needs a long-running service must leave it to your server or the container's init. The `xz` and `zstd` processes that decompress a download are the exception: they stay in your server's process group.
- A cancelled `apt-get install` gets SIGINT, to `apt-get` alone, then SIGTERM to its whole group once apt-get has exited, and SIGKILL to the whole group 2 minutes after the cancel. apt-get runs with `-o Dpkg::Use-Pty=0`, so dpkg stays in that group. On SIGINT apt-get lets the dpkg run in progress finish and starts no further unpack or removal. The SIGKILL can still interrupt an unpack, and the next apt install then fails with `ErrDpkgInterrupted`.
- A process in the group that switched to another user ID cannot be signalled. Its command then fails, once the grace runs out, with an error naming it.
- A stopped install command gets 2 minutes between its stop signal and SIGKILL. A query that changes nothing, such as `dpkg-query` or `apt-cache policy`, and an install check get 2 seconds.
- An output line longer than 4 KiB, whether a command printed it or the engine wrote it, is cut to 4 KiB ending with the note `[line cut at 4096 bytes]`, and the rest of that line is dropped. Output a descendant outside the group still writes 2 seconds after the group is gone is cut: the job's log marks it with the note `[output cut: the pipe was still open 2s after the process group ended]`, and a query whose output was cut fails. A job keeps its last 500 output lines within 256 KiB. One `Config.OnJobOutput` batch carries at most 256 KiB, and a batch that dropped lines ends with a line counting them, within the 256 KiB.
- An apt job that apt refused because an earlier dpkg run was interrupted fails with `ErrDpkgInterrupted` and carries `error_code: dpkg_interrupted`. The engine never repairs dpkg itself.

Steps:

1. When a job reports `dpkg_interrupted`, run `dpkg --configure -a` as root in the container, then install again.
2. Move anything a `manual` script started in the background and expected to keep running out of the script.

### From v3.16.0-dev.30: no `TOOLBELT_JOB` marker and no apt lock retry

- The `toolbelt.MarkerEnv` constant is removed, and the commands the engine runs no longer carry `TOOLBELT_JOB`. A `TOOLBELT_JOB` value in your server's environment now reaches them unchanged, like any other variable.
- `apt-get install` runs once. When another apt run holds `/var/cache/apt/archives/lock`, the job fails at once with apt's own message, where the engine used to make up to 3 attempts, 3 seconds apart. A held frontend lock is still waited on for up to 60 seconds.
- When the engine cannot read `/proc`, or the `/proc/<pid>/stat` of a process that has not exited, it no longer counts the command's group as ended. It waits out the grace, sends the group SIGKILL, and the command fails with the read error. When it cannot watch the command's first process (a `waitid` error other than `ECHILD`), it ends the group the same way instead of leaving it running.

Steps:

1. Remove any use of `toolbelt.MarkerEnv` and any check that reads `TOOLBELT_JOB` to tell the engine's processes apart.
2. If an `apt:` install fails because `/var/cache/apt/archives/lock` is held, install again once the other apt run has finished.

### From the release after v3.16.0-dev.31: verify checks every version of an aqua definition

No API changes, but `VerifyCatalog`, `toolcatalog verify` and a runtime refresh's check of `Refresh.Require` are stricter for a required `aqua:` entry. Each resolves the root and every version override of the entry's definition on Linux amd64 and arm64, under glibc and musl where an override names a `libc` variant, and fails the entry when any of them names a package type, archive format, template, checksum type, checksum algorithm or checksum file format the engine does not implement. The error names the override, such as `(version_overrides[2] on linux/arm64)`. An install of that version or platform would fail. The `tar.lz4`, `tar.sz` and `tar.br` formats and their short names are no longer recognised, because the engine cannot unpack them. The compiler lists a definition that fails this check as unavailable with the reason, and an overlay naming one fails the compile. The check reads override fields an earlier `toolcatalog` did not keep, such as an override's `type` and `error_message`, so a catalog compiled by an earlier `toolcatalog` fails entries that install, such as fd, eza and hyperfine.

An `aqua:` definition that declares no files now installs its binary under the last segment of the package's aqua name, as aqua does, such as `kubectl` rather than `kubernetes` and `cfssljson` rather than `cfssl`. The catalog carries that name only when compiled by this release's `toolcatalog`. A tool already installed keeps its recorded binary at its current version. An install of another version publishes the new name and removes the old link.

Steps:

1. Compile the catalog you ship with this release's `toolcatalog`, or take a published catalog compiled by it.
2. Run `toolcatalog verify` with your required list against that catalog, and fix or drop each overlay entry it names.
3. A required tool the compiler now lists as unavailable fails `verify` with its reason. Install it from another source, or drop it from the list. Until then, a runtime refresh whose fetched catalog fails the check keeps the last good catalog.
4. Remove an `aqua:` tool installed under its repository's name, such as kubectl, and add it again, so it is published under its command name.

### From the release after v3.16.0-dev.32: `Engine.Close` is replaced by `Shutdown(ctx)`

`Engine.Close()` is removed. `Engine.Shutdown(ctx context.Context) error` stops the engine. It stops admitting jobs, then stops the catalog schedule, an apt index refresh, the job worker and the install checks and apt reads of calls in flight, including the install checks of an `Inventory` call already running. It waits for a manifest write already begun. It returns nil once everything has stopped. When `ctx` ends while that cleanup is incomplete, it sends SIGKILL to the process group of each command the engine started that still runs, then returns `ctx.Err()`. The version lookup of an `Add` call, an `EnsureInstalled` call's included, is not stopped: it ends with that call's own `ctx`. A later call waits for the same cleanup. A job it cancels still reports `CancelShutdown`. An install check it stops is not kept. Once it has begun, `Inventory`, `Add`, `Patch`, `Remove`, `ReplaceManifest`, `SyncManifest` and `EnsureInstalled` return an error matching `ErrShuttingDown`, and the REST handler answers `GET {prefix}` with `503 shutting_down`.

Steps:

1. Replace `engine.Close()` with `engine.Shutdown(ctx)`, under a `ctx` that ends before your host's stop timeout, and check the error: `context.DeadlineExceeded` means `ctx` ended while the engine's cleanup was incomplete, and the engine sent SIGKILL to the commands it started that still ran.
2. Leave the stop room for apt where you can: a stopped `apt-get install` gets 2 minutes before SIGKILL. A host that stops sooner may leave dpkg interrupted, and the next apt install then fails with `ErrDpkgInterrupted` until an operator runs `dpkg --configure -a` as root.

### From the release after v3.16.0-dev.33: fewer helpers, and apt checks only root

- `toolbelt.ParseCatalogRefresh`, `toolbelt.RefreshEnv` and `toolbelt.RefreshEnvName` are removed. Reading an environment variable is your app's job. `New` now keeps a positive `Refresh.Interval` between `MinCatalogRefresh` (1h) and `MaxCatalogRefresh` (30d), as `ParseCatalogRefresh` did, so an interval below 1h passed directly now runs hourly. Zero or a negative interval still turns the schedule off while an on-demand refresh stays available.
- `pin.Config.Purge` and the `pin.Purge` type are removed, with the one-shot sweep of a previous installer's files and its marker file. Link publishing and `FormerLinkDirs` are unchanged.
- `Engine.Search`, `Engine.SearchUnavailable` and `Engine.SearchApt` are removed. `Engine.SearchWithCounts` returns the same three lists, as `Installable`, `Unavailable` and `Apt`, with their counts.
- The engine no longer probes whether the root filesystem is writable before an `apt:` install. On a read-only root, `AptUnavailableReason` is empty for a root server, and an `apt:` job fails at once with apt's own message instead of the reason `apt packages need a writable root filesystem`.

Steps:

1. Replace a `ParseCatalogRefresh` call with your own parse of the variable, for example with `time.ParseDuration`, and pass the result as `Refresh.Interval`. Pass `DefaultCatalogRefresh` when the variable is unset, and 0 for a value meaning off.
2. Delete the `Purge` field from your `pin.Config`. If a volume may still hold the files the sweep removed, remove them in your entrypoint.
3. Replace `Search`, `SearchUnavailable` and `SearchApt` with `SearchWithCounts` and read `Installable`, `Unavailable` or `Apt` from its result.

### From the release after v3.16.0-dev.34: downloaded catalogs carry no commands, and the engine keeps to its own files

- A catalog the engine downloads or reloads from its cache is refused when any entry, installable or unavailable, has the `manual` source or an `install`, `uninstall`, `probe` or `version_args` field. The last good catalog stays, and a refused cache at start falls back to the baked catalog. `toolcatalog verify` refuses such a `-catalog` file too. `toolbelt.VerifyPublished` is the check, and its error names the entry and the field. Your own overlays and manifest still carry these fields. The tool-catalog releases from v2026.07.22 to v2026.08.27 carried `manual` install scripts and probes for clangd, glab, java, jdtls, kotlin-language-server, rust and tea. A row added from one of those catalogs has its script copied into your `tools.json`, where it keeps running as your own.
- An absent `tools-state.json` still means nothing is installed. A state file the engine cannot read, a FIFO, a directory or a document of the wrong shape now fails each call that needs it with an error matching `ErrStateUnreadable`, and nothing is written over it. The engine used to treat it as empty and overwrite it, forgetting every install.
- A `probe` must be one command name. A manifest row or request whose `probe` is a path, such as `/usr/bin/x` or `../x`, is refused, and the error names `tools.<name>.probe`.
- Before it links an artifact, npm or pip tool into `bin/<name>`, the engine needs that entry absent or a link into its own `opt/`, `npm/` or `python/` tree. A link counts whether its target is absolute or relative. A file, a directory or a link elsewhere fails the install with an error naming it, and is left as it is. A removal checks each recorded name the same way first, and refuses the whole removal before touching anything. A removal leaves a recorded link that another tool has since pointed into its own install. Adding such a tool whose name a hand-installed binary already holds in `bin/` therefore fails, for example over one your users built with `go install` where `GOBIN` is that `bin/`. The check covers only the links the engine makes: go, cargo and `manual` installers write their binaries where their own tool puts them, and a removal of such a tool removes a regular file at a name it recorded.
- If a tool's uninstall fails, the job fails with the error. Remove the leftover files by hand or reinstall and remove again. This covers npm's, uv's and a `manual` script's uninstall, which used to be logged and ignored. The tool's recorded links and `opt/<name>` are still removed and its install record is dropped, so nothing retries it. A backend such as node is uninstalled after the npm tools removed or disabled with it. A failed uninstall during `Reconcile` fails its job without stopping the rest of the pass or the installs.
- A reinstall of the same version leaves the tool absent between two renames. When putting the previous directory back fails, the install's error includes that failure, and the next install of that version restores the kept copy first.
- `pin`: `URLTemplate` must be an https URL, and the download follows only https redirects. `New` refuses an http template. A redirect carries no `Referer`, so another origin never sees the pinned URL, and a request that has no response within 60 seconds fails, whatever `ctx` you pass.
- A GitHub `429` reply counts as a rate limit and fails with `ErrGitHubRateLimited` even when it names neither limit. Its reset is one minute after the refusal.
- An install check whose tool was killed by a signal fails as a tool that cannot run, and one that timed out is checked again next time instead of being remembered.
- While the baked catalog serves, a fetched catalog with an older or no valid `generated` timestamp leaves it in place.

Steps:

1. Handle `ErrStateUnreadable`: show it to your operator, who repairs `tools-state.json` or deletes it. Deleting it makes the engine forget every install. The next `Reconcile` reinstalls each entry whose install check fails, and a tool whose binary still answers in `bin/` counts as installed without a record, so the engine no longer removes or retires its files: remove those by hand, then `Reconcile`.
2. Replace a `probe` that is a path with the command's name in `bin/`.
3. Move any hand-installed binary out of the engine's `bin/` before you add an artifact, npm or pip tool of that name, or pick another directory for it.
4. Change an http `pin.Config.URLTemplate` to https.
5. Check `tools.json` rows for clangd, glab, java, jdtls, kotlin-language-server, rust and tea: an `install` script there may have come from a catalog in that range, or from your own overlay. Keep it if you want it, or remove the tool and add it again from today's catalog.
6. Fix or drop a catalog you publish that `toolcatalog verify` now refuses, moving its scripts into your own overlay.
