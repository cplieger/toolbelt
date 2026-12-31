# toolbelt

[![Go Reference](https://pkg.go.dev/badge/github.com/cplieger/toolbelt/v3.svg)](https://pkg.go.dev/github.com/cplieger/toolbelt/v3) [![Go version](https://img.shields.io/github/go-mod/go-version/cplieger/toolbelt)](https://github.com/cplieger/toolbelt/blob/main/go.mod) [![Mutation](https://img.shields.io/endpoint?url=https://raw.githubusercontent.com/cplieger/toolbelt/badges/mutation.json)](https://github.com/cplieger/toolbelt/issues?q=label%3Agremlins-tracker)

This README may describe changes that are not released yet. For the newest stable release, follow the [README on the `main` branch](https://github.com/cplieger/toolbelt/blob/main/README.md).

toolbelt lets your Go server install, update and remove the developer tools its users ask for, on a persistent volume, while it runs.

It replaces the image rebuild or install script a web IDE or agent sandbox would otherwise need for every new CLI, language server or runtime. It runs on Linux amd64 and arm64 and is licensed under Apache-2.0. At run time it depends on `expr-lang/expr`, `hashicorp/go-version`, `golang.org/x/mod` and small libraries by the same author.

## Why use it

toolbelt is built for a containerized dev environment whose users add tools from a settings page, a config file or an agent.

- A JSON manifest records each tool, its version and whether it is pinned or disabled. The engine installs what is missing, uninstalls what is disabled and never touches files it did not install.
- A catalog of about 900 tools gives each tool's source, version and dependencies, so users add tools by name.
- It installs from eight sources: `aqua:`, `release:`, `apt:`, `npm:`, `pip:`, `cargo:`, `go:` and `manual`, which runs your own bash script. It adds the runtime a source needs, such as `node` for `npm:`.
- Installs run one at a time, as jobs you can watch, wait on and cancel, through Go or a REST handler.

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
    Refresh: &toolbelt.CatalogRefresh{         // optional: newer catalogs at run time
        URL:      toolbelt.DefaultCatalogURL,
        Interval: 24 * time.Hour, // 0 = on demand only
    },
    GitHub: githubClient, // optional: a *forgeapi.Client that carries your token
})
if err != nil {
    log.Fatal(err)
}
defer func() {
    // End the stop a few seconds before your host's stop timeout. When ctx ends
    // first, the engine kills the commands that still run.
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

// Add a tool by name. The catalog supplies its source, version and dependencies.
job, err := engine.Add(ctx, &toolbelt.AddRequest{Name: "gopls"})
```

Installed tools are linked into `bin/` under `ToolsDir`, so put that directory on the `PATH` of whatever runs them. `DefaultSeed` lists four language servers as disabled templates, which download nothing until somebody enables them.

- To serve the engine over HTTP, mount `httpapi.Handler`. It has no authentication, so mount it behind yours. [The REST handler](docs/http-api.md) lists its routes and what each one can refuse with. For a page where people install and update tools, take [`@cplieger/ui/tools`](https://github.com/cplieger/ui/blob/dev/docs/screens/tools.md), which calls these routes from a browser. It is in `@cplieger/ui` from version 1.3 on.
- To use your GitHub token, pass `GitHub`. Without it, the engine reads GitHub anonymously, and GitHub allows 60 of those requests an hour per IP address. The engine does not use a `gh auth login` session or a `GH_TOKEN` variable. `GitLab` does the same for gitlab.com.
- For a program your app cannot do without, fix the version and digest in `Own`. It is kept apart from the tools of a person, as [The app's own tools](docs/how-it-works.md#the-apps-own-tools) describes.

## API

- `New` and `Shutdown` start and stop an engine.
- `Inventory`, `SearchWithCounts`, `CatalogInfo`, `Settings` and `ManifestProblem` read, and `Installed` answers for a tool of your own.
- `Add`, `Patch`, `Install`, `Update`, `Remove`, `Reconcile`, `ReconcileAndUpdate` and `EnsureInstalled` change tools, each through a job.
- `RefreshCatalog` fetches the newest catalog, and `SetRefresh` changes from where and how often. `CheckCatalogURL` checks an address first.
- `Jobs`, `Wait` and `CancelJob`, or the callbacks in `Config`, follow a job.
- `ParseManifest`, `ReplaceManifest`, `SyncManifest`, `WriteManifest` and `SetSettings` check or change `tools.json` as a whole. See [Editing tools.json](docs/how-it-works.md#editing-toolsjson).
- Exported `Err` values match with `errors.Is`. `ForgeRateLimitOf` reads a GitHub or GitLab rate limit from one.
- Beside the engine, `httpapi` serves it over HTTP, `cmd/toolcatalog` compiles and checks a catalog, and `pin` installs and runs one release at a fixed version and SHA-256.

The full reference is on [pkg.go.dev](https://pkg.go.dev/github.com/cplieger/toolbelt/v3).

## What it guarantees

- An uninstall removes only the files the engine recorded when it installed the tool. A binary of the same name that it did not install stays.
- A download installs only when it matches the checksum that its publisher, or else GitHub, states. A tool without one installs unverified, and its state says so.
- A tool counts as installed only when its program runs and answers. A program that is damaged, built for another processor or at the wrong version is installed again.
- A new version replaces the old one only after it passed that check. npm, uv, cargo and go install over the version in use, so when the new one fails, the engine installs the old one again. apt replaces a version its own way.
- Adding a tool first installs every tool it depends on. A removal that would break an enabled tool is refused and names it.

[Security](docs/security-model.md) has the details and the exceptions, and covers downloads, archives and the programs the engine runs.

## Unsupported by design

- Removing a Debian package. Removing an `apt:` entry leaves the package installed, because other packages may need it.
- A script that finds its helper files next to its own path without resolving the link, such as adr-tools. An artifact, npm or pip command in `bin/` is a symbolic link, so such a script fails its install check.
- A process that changes the data directory without an engine. Send a CLI or an agent through your server.
- Authentication in the REST handler. Mount it behind your own middleware, which decides who may call it. The handler itself refuses a write that a page of another site sends.

## Documentation

- [How toolbelt works](docs/how-it-works.md) explains the manifest, the tool lifecycle, dependencies and every engine call.
- [Configuration](docs/configuration.md) lists every `Config` field and manifest field.
- [The catalog](docs/catalog.md) covers runtime refresh and the `toolcatalog` compiler.
- [The REST handler](docs/http-api.md) lists the routes, the refusal codes and the cache policy.
- [Security](docs/security-model.md) describes what the engine checks and what it trusts.
- [Log lines](docs/logs.md) lists the name of each line of toolbelt's own, for an alert or a search.
- [Installing a pinned release with pin](docs/pin.md) covers the `pin` package.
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
