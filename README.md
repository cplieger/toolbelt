# toolbelt

[![Go Reference](https://pkg.go.dev/badge/github.com/cplieger/toolbelt/v3.svg)](https://pkg.go.dev/github.com/cplieger/toolbelt/v3) [![Go version](https://img.shields.io/github/go-mod/go-version/cplieger/toolbelt)](https://github.com/cplieger/toolbelt/blob/main/go.mod) [![Mutation](https://img.shields.io/endpoint?url=https://raw.githubusercontent.com/cplieger/toolbelt/badges/mutation.json)](https://github.com/cplieger/toolbelt/issues?q=label%3Agremlins-tracker)

This README may describe changes that are not released yet. For the newest stable release, follow the [README on the `main` branch](https://github.com/cplieger/toolbelt/blob/main/README.md).

toolbelt lets your Go server install, update and remove the developer tools its users ask for, on a persistent volume, while it runs.

It replaces the image rebuild or install script a web IDE or agent sandbox would otherwise need for every new CLI, language server or runtime. It runs on Linux amd64 and arm64 and is licensed under Apache-2.0. At run time it depends on `expr-lang/expr`, `hashicorp/go-version`, `golang.org/x/mod` and eight libraries by the same author.

## Why use it

toolbelt is built for a containerized dev environment whose users add tools from a settings page, a config file or an agent.

- A JSON manifest records each tool, its version and whether it is pinned or disabled. The engine installs what is missing, uninstalls what is disabled and never touches files it did not install.
- A catalog of about 900 tools, compiled from the mise and aqua registries, gives each tool's source, version and dependencies, so users add tools by name.
- It installs from eight sources, `aqua:`, `release:`, `apt:`, `npm:`, `pip:`, `cargo:`, `go:` and `manual`, and adds the runtime a language source needs, such as `node` for `npm:`. A `manual` entry runs your own bash script, with the trust of a manifest edit.
- Installs run one at a time as jobs you can watch, wait on and cancel, through Go or a REST handler.

Consider [aqua](https://github.com/aquaproj/aqua) if you want a command-line tool that pins versions per project for teams and CI, kept current by Renovate.

## Install

```sh
go get github.com/cplieger/toolbelt/v3@latest
```

## Usage

```go
engine, err := toolbelt.New(&toolbelt.Config{
    ConfigDir:   "/config",                    // tools.json and tools-state.json
    ToolsDir:    "/config/tools",              // bin/, opt/, own/, npm/, python/
    CatalogPath: "/opt/app/tool-catalog.json", // the catalog baked into your image
    Seed:        toolbelt.DefaultSeed(),       // four disabled templates
    Refresh: &toolbelt.CatalogRefresh{         // optional: runtime catalog refresh
        URL:      toolbelt.DefaultCatalogURL,
        Interval: 24 * time.Hour, // 0 = on demand only
        Require:  []string{"node", "rust-analyzer"},
    },
    // Optional: githubClient, a *forgeapi.Client opened with your
    // token, raises GitHub's limit on version checks. Nil reads
    // anonymously.
    GitHub: githubClient,
})
if err != nil {
    log.Fatal(err)
}
defer func() {
    // End the stop a few seconds before your host's stop timeout
    // (Docker's default is 10 s). When ctx ends before the engine's
    // cleanup does, the engine sends SIGKILL to the commands it started
    // that still run and returns ctx.Err().
    ctx, cancel := context.WithTimeout(context.Background(), 8*time.Second)
    defer cancel()
    if err := engine.Shutdown(ctx); err != nil {
        log.Printf("toolbelt shutdown: %v", err)
    }
}()

// At boot, install what the manifest asks for and wait for it.
// enqueued is false when the manifest is empty and nothing is installed.
if job, enqueued, _ := engine.Reconcile(toolbelt.ReconcileMissing); enqueued {
    _, _ = engine.Wait(ctx, job.ID)
}

// Then queue a catalog refresh. New never fetches at construction.
_, _ = engine.RefreshCatalog()

// Add a tool by name. The catalog supplies its source, version and dependencies.
job, err := engine.Add(ctx, &toolbelt.AddRequest{Name: "gopls"})

// Disable it. The binary is uninstalled and the entry stays as a template.
disabled := true
job, err = engine.Patch("gopls", toolbelt.PatchRequest{Disabled: &disabled})
```

`DefaultSeed` writes four disabled templates on a fresh volume: `gopls`, `typescript-language-server`, `pyright` and `rust-analyzer`. None of them downloads until it is enabled. Installed tools are linked into `bin/` under `ToolsDir`, so put that directory on the `PATH` of whatever runs them. The engine refuses to replace a `bin/` entry it did not link there when it publishes an artifact, npm or pip tool; go, cargo and `manual` installers write their binaries where their own tool puts them. [Runtime refresh](docs/catalog.md#runtime-refresh) explains when the engine fetches the published catalog and which catalog it uses. To serve the engine over HTTP, mount `httpapi.Mount it behind your own authentication, since the handler has none. [The REST handler](docs/http-api.md) lists its routes, and [REST refusals](#rest-refusals) lists what each one can refuse with.

Without `GitHub`, the engine reads GitHub through an anonymous [forgeapi](https://github.com/cplieger/forgeapi) client of its own, and GitHub allows 60 of those requests an hour per IP address. The engine does not use a `gh auth login` session or a `GH_TOKEN` variable, so pass a `*forgeapi.Client` that carries your token, or an adapter of your own, to keep authenticated GitHub reads. `GitLab` does the same for gitlab.com.

## API

- `New` and `Shutdown` start and stop an engine. `Inventory` and `SearchWithCounts` read the manifest, the install state and the catalog.
- `Add`, `Patch`, `Install`, `Update`, `Remove`, `RemoveWithDependents` and `Reconcile` change the manifest or the disk, each through a job. `ReconcileAndUpdate` is a full reconcile that returns both its jobs. `EnsureInstalled` installs a tool and waits for it.
- `ParseManifest` checks a `tools.json` document the way the engine reads it, so you can refuse a bad one before writing it.
- `ReplaceManifest` writes a whole `tools.json` a person edited, under the engine's store lock, and queues a reconcile. It refuses a document that drops an essential tool, and, when you pass the digest of the file the person read, a save over a changed one. `WriteManifest` writes one while no engine runs on that directory.
- `SyncManifest` applies a `tools.json` another process changed. A consumer that polls the file calls it with what it read; see [How toolbelt works](docs/how-it-works.md#editing-toolsjson).
- `Jobs`, `Wait` and `CancelJob` follow the job queue. `RefreshCatalog` and `CatalogInfo` refresh and describe the catalog.
- `ErrNotFound`, `ErrExists`, `ErrDisabled`, `ErrHasDependents`, `ErrEssential`, `ErrManifestInvalid`, `ErrManifestStale`, `ErrUnknownJob`, `ErrRefreshNotConfigured`, `ErrRootIntegrity`, `ErrQueueFull`, `ErrShuttingDown`, `ErrAptUnavailable`, `ErrDpkgInterrupted`, `ErrUpstream` and `ErrUpstreamRefused` match with `errors.Is`. An `ErrEssential` refusal is an `*EssentialError` naming the tool and, for a cascade, the essential tool that needs it. A failed job's `Err()` returns its error. `ForgeRateLimitOf` reads a GitHub or GitLab rate limit from an error. A job such a limit failed carries the code `forge_rate_limited`, an apt job where apt cannot work carries `tool_apt_unavailable`, and an apt job apt refused because an earlier dpkg run was interrupted carries `tool_dpkg_interrupted`.
- `httpapi.Handler` serves the engine over HTTP, and `cmd/toolcatalog` compiles and checks a catalog.
- `pin` installs and runs one release at a pinned version and SHA-256.

The full reference is on [pkg.go.dev](https://pkg.go.dev/github.com/cplieger/toolbelt/v3).

## REST refusals

Each route of `httpapi.Handler` refuses with these statuses and codes, which a client branches on. A `4xx` or `503` refusal changes nothing. Beyond each row:

- `POST {prefix}`, `PATCH`, `POST /update` and `POST /reconcile` decode one JSON value: an empty or `null` body, an unknown member, a member named twice, text that is not Unicode, and malformed or trailing JSON are `400 bad_request`, and a body over 64 KiB is `413 tool_body_too_large`.
- `POST {prefix}`, `PATCH` and `DELETE` answer `400 tool_manifest_invalid` while `tools.json` on disk is a document the engine refuses, such as a hand edit with a typo. `POST /{name}/install` and `POST /reconcile` answer the same once `SyncManifest` has adopted an invalid `tools.json`. The message names the parse error; fix the file, or replace it through `ReplaceManifest`.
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
| `DELETE {prefix}/{name}` | `404 not_found`, `409 tool_has_dependents` without `force`, `409 tool_essential`, `500 internal_error`, `503 tool_queue_full` |
| `POST {prefix}/jobs/{id}/cancel` | `404 not_found` |
| `POST {prefix}/reconcile` | `400 bad_request` for a mode other than `missing` or `full`, `400 tool_manifest_invalid` once `SyncManifest` has adopted an invalid `tools.json`, `500 internal_error` |

`500` means the engine's own files could not be read or written; its text is fixed and the operating-system reason goes to your access log. [The REST handler](docs/http-api.md#replies-and-refusals) describes each code's extra fields and its `Retry-After`.

## What it guarantees

- Uninstalls remove only the files the engine recorded when it installed the tool. A binary of the same name that it did not install stays.
- A download whose aqua registry definition declares a checksum installs only when that checksum matches. For a file of a GitHub release without one, the checksum GitHub computed stands in. A tool with neither installs unverified, and its state says so.
- A tool whose recorded binary is executable counts as installed only when that binary runs and answers. A recorded binary that is present but not an executable file, such as a regular file without an execute bit, counts as installed by its presence, and the engine logs a warning. A Debian package counts as installed when dpkg reports it, whether or not it ships a binary, and an npm package with no recorded binary whose `package.json` declares none by npm's own rules, when that `package.json` carries the recorded version. An install that this check does not count as installed fails, and the error carries the check's reason, such as the missing library that kept a binary from starting. A binary that runs but answers its `version_args` with another version is one such failure, so a wrong `version_args` shows as the install's error.
- A downloaded version is written in full, flushed to disk and passes its install check before it replaces the old one. When the download or that check fails, the previous version stays in use. An entry whose `probe` names another tool's command is checked only after the switch. A package manager (npm, uv, cargo, go) installs over the version in use, so when the new one fails its check, the engine installs the old one again in the same job. apt replaces a version its own way.
- A downloaded catalog replaces the current one only after it passes the checks [Runtime refresh](docs/catalog.md#runtime-refresh) lists. A failed download or check keeps the current one.
- Asking for a tool also installs every tool it depends on, first. A removal that would break an enabled tool is refused and names it.

[Security](docs/security-model.md) covers checksums, downloads, archives and the binaries the engine runs.

## Unsupported by design

- Removing a Debian package. Removing an `apt:` entry leaves the package installed, because other packages may need it.
- A script that finds its helper files next to its own path without resolving the link, such as adr-tools. An artifact, npm or pip command in `bin/` is a symbolic link, so such a script fails its install check.
- Two processes sharing one data directory. Run one engine per directory and send other processes through your server.
- Authentication in the REST handler. Mount it behind your own middleware, which decides who may call it. The handler itself refuses a write that a page of another site sends.

## Documentation

- [How toolbelt works](docs/how-it-works.md) explains the manifest, the tool lifecycle, dependencies and every engine call.
- [Configuration](docs/configuration.md) lists every `Config` field and manifest field.
- [The catalog](docs/catalog.md) covers runtime refresh and the `toolcatalog` compiler.
- [The REST handler](docs/http-api.md) lists the routes, the refusal codes and the cache policy.
- [Security](docs/security-model.md) describes what the engine checks and what it trusts.
- [Installing a pinned release with pin](docs/pin.md) covers the `pin` package: what a start does, who else can write to the folder, retention and links.
- [Migrating](docs/migrating.md) lists the changes that need something from your code, with the steps to take.

## Credits

- The catalog is compiled from the [mise registry](https://github.com/jdx/mise) and the [aqua registry](https://github.com/aquaproj/aqua-registry). The `aqua:` source reads aqua's package definitions directly, templates, expressions, overrides and checksum formats included.
- The `release:` source picks a release asset in the order [ubi](https://github.com/houseabsolute/ubi) uses, a GitHub and GitLab release installer.
- [tool-catalog](https://github.com/cplieger/tool-catalog), by the same author, publishes the compiled catalog that `DefaultCatalogURL` points at.

## Contributing

See [CONTRIBUTING.md](CONTRIBUTING.md).

## Disclaimer

This project is built with care and follows security best practices, but it is intended for personal / self-hosted use. No guarantees of fitness for production environments. Use at your own risk.

This project was built with AI assistance. The human maintainer defines architecture, supervises implementation, and makes all final decisions.

## License

Apache-2.0. See [LICENSE](LICENSE).

Third-party attributions are in [THIRD_PARTY_NOTICES.md](THIRD_PARTY_NOTICES.md).
