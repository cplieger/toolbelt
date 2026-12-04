# Migrating

This page lists each change that needs something from your code or your operators, with the steps to take. Each entry names the first pre-release that carries it.

## Upgrading to v3.16.0

### From v3.16.0-dev.8: refusal bodies are the v2 error envelope

The module moved to `github.com/cplieger/go/httpserver/v2` and `github.com/cplieger/go/scheduler/v2`. Every refusal body the REST handler sends now carries `code`, `message`, `remediation` and `request_id`, and `request_id` matches the `X-Request-ID` response header. The refusal text moved from `error` to `message`. The `has_dependents` and `github_rate_limited` bodies embed the same envelope and add their own `dependents` and `rate_limit` fields. In Go, `httpapi.DependentsResponse` and `httpapi.RateLimitResponse` embed `httpserver.ErrorResponse` in place of their own `Error` and `Code` fields.

Steps:

1. Show a refusal from `message` instead of `error`.
2. Branch on `code`, which is unchanged.
3. Code that builds or reads `DependentsResponse` or `RateLimitResponse` in Go reads `Message` and `Code` through the embedded `httpserver.ErrorResponse`.

### From v3.16.0-dev.13: `Handler` and `Routes` take options

`httpapi.Handler(e, prefix)` became `Handler(e, prefix, opts ...Option)` and `httpapi.Routes()` became `Routes(opts ...Option)`. A call compiles unchanged. A variable, field or parameter typed `func(*toolbelt.Engine, string) http.Handler` or `func() []httpapi.Route` no longer accepts them.

Steps:

1. Change such a type to `func(*toolbelt.Engine, string, ...httpapi.Option) http.Handler` or `func(...httpapi.Option) []httpapi.Route`, or wrap the call in a function literal of the old type.
2. An app with its own error catalog may pass `httpapi.WithErrors(catalog.Responder())` so the plain refusals go through it, and add `httpapi.CodeSpecs()` to the catalog. Without it, the package's own writer answers, now with each code's remediation filled.

### From the release after v3.16.0-dev.26: the engine owns every process it starts

No API changes, but behaviour does:

- Each command the engine runs, whether a package manager, a `manual` script, apt, dpkg or an install check, starts in its own session. When the command exits, or its job is cancelled, the engine ends every process left in that session's process group, with SIGTERM and then SIGKILL. A process a `manual` install script leaves in its own process group is ended with its job. A process that calls `setsid` leaves the group and is not ended, so a script must not leave one behind. A script that needs a long-running service must leave it to your server or the container's init.
- A stopped install command gets 2 minutes between SIGTERM and SIGKILL. A query that changes nothing, such as `dpkg-query` or `apt-cache policy`, and an install check get 2 seconds.
- Every process the engine starts carries the environment variable `TOOLBELT_JOB` (`toolbelt.MarkerEnv`), naming the engine and the job. A value inherited from your server's environment is replaced.
- An output line longer than 4 KiB, whether a command printed it or the engine wrote it, is cut to 4 KiB ending with the note `[line cut at 4096 bytes]`, and the rest of that line is dropped. A job keeps its last 500 output lines within 256 KiB. One `Config.OnJobOutput` batch carries at most 256 KiB, and a batch that dropped lines ends with a line counting them, within the 256 KiB.
- An apt job that apt refused because an earlier dpkg run was interrupted fails with `ErrDpkgInterrupted` and carries `error_code: dpkg_interrupted`. The engine never repairs dpkg itself.

Steps:

1. When a job reports `dpkg_interrupted`, run `dpkg --configure -a` as root in the container, then install again.
2. Move anything a `manual` script started in the background and expected to keep running out of the script.
