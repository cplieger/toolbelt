# Configuration

This page lists every `Config` field, the helpers that fill `Config.Refresh`, and every field a manifest entry can carry. It is for a developer calling `toolbelt.New`.

## Config fields

`ConfigDir` and `ToolsDir` are required. Every other field is optional.

| Field | Purpose |
| --- | --- |
| `ConfigDir` | The directory that holds `tools.json` and `tools-state.json`. Required |
| `ToolsDir` | The install tree: `bin/` (the one directory to put on `PATH`), `opt/<name>/<version>/`, `npm/` and `python/`. Required |
| `CatalogPath` | The catalog baked into your image. With `Refresh` set, the engine may start from its refresh cache instead, by the start rule in [Runtime refresh](catalog.md#runtime-refresh) |
| `Refresh` | Runtime catalog refresh: the catalog URL, the schedule interval (0 = on demand only; `New` keeps a positive one between `MinCatalogRefresh`, 1h, and `MaxCatalogRefresh`, 30d) and the names checked before each swap. Nil keeps the baked catalog |
| `CatalogOverlays` | Your overlay files, applied again to every catalog the engine loads, so the patches survive a refresh |
| `Seed` | The manifest written when none exists: by `New` on a fresh volume, and by `SyncManifest` when it adopts a removed `tools.json`. Nil writes an empty manifest |
| `System` | Binaries baked into your image, reported read-only in `Inventory` |
| `KeepVersions` | How many replaced versions stay under `opt/<name>/` for rollback, the most recently installed first. 0 means the default of 1, and a negative value keeps none |
| `VerifyRootIntegrity` | Refuse to start over an unsafe tools tree. Off by default. See below |
| `TrustedUIDs` | Users whose ownership of, or write access to, a checked directory the root integrity check accepts, beside root and the account the engine runs as: an account you know is already privileged on the host. A negative entry makes `New` fail |
| `OnJobChanged` | Receives every job state change, one call at a time, outside the job queue's lock. It may read the engine and cancel a job, never start or wait for one. Nil is silent. See [Jobs](how-it-works.md#jobs) and [Job output](security-model.md#job-output) |
| `OnJobOutput` | Receives a running job's output lines in batches. Must not block. Nil is silent. See [Job output](security-model.md#job-output) |
| `GitHub`, `GitLab` | The client that answers the engine's github.com or gitlab.com API reads: a release source's latest release and assets, and an aqua package's latest release or tag. A `*forgeapi.Client` that carries your credential satisfies `ForgeReader`, and so does an adapter of your own; `Proxy` does not reach it, so the client's own connection decides its proxy. Nil opens one anonymous forgeapi client for that instance, on its first read. See [Security](security-model.md#network) |
| `InstallerEnv` | Names more environment variables that package managers, `manual` scripts and install checks see, besides [the fixed list](security-model.md#processes-the-engine-starts). Name a variable here when a registry or a script needs it |
| `Proxy` | Chooses the outbound proxy for the engine's own fetches: the catalog refresh, downloads and version lookups. It has the `http.Transport.Proxy` shape, which `httpclient.ProxyFunc` returns, so an app builds it once from `HTTP_PROXY`, `HTTPS_PROXY` and `NO_PROXY` with `envx.Proxy(httpclient.ProxyFunc)`. Nil dials direct. It must decide on the URL alone and be safe for concurrent use. For every fetch but the anonymous GitHub and GitLab reads, the engine resolves and address-checks the destination itself. It asks the proxy for a tunnel to that IP address, so the proxy must accept a `CONNECT` to an address. An `https://` proxy is verified against the system roots. The function is asked once per new connection, with only `scheme://host:port/`. For the anonymous GitHub and GitLab reads, it is asked when that client opens, with `https://api.github.com:443/` or `https://gitlab.com:443/`. It is asked again at the next read only when the open failed. That tunnel names the host, and a proxy that needs a login cannot serve it. When the proxy fails one of the engine's own fetches, the job's error gives a fixed reason only, such as `fetch catalog failed at the outbound proxy: auth_required`. That error never names the proxy's address, since a caller of the REST handler must not learn it. Installers read the proxy variables from the environment they inherit, so a failure an installer prints can name the proxy, as [Job output](security-model.md#job-output) says |
| `Logger` | The `slog` logger. Nil uses `slog.Default()`. The engine holds none of its locks while a line reaches it, so a handler may call `Inventory`, `Jobs`, `SearchWithCounts` and `CatalogInfo`. One that calls `Shutdown`, `Wait` or `EnsureInstalled` may wait on the call that logged. A handler must not hold a lock its own `Handle` takes while it calls the engine, since the call's own lines can reach it before the call returns. A line can also reach it from another goroutine that is delivering lines at that moment |

Without a catalog, an entry with complete install data can still install. An entry that relies on the catalog for its source or definition fails with an error that names the missing knowledge.

An overlay patch carries display fields and `essential`, which makes the engine refuse to remove that tool. An entry an overlay adds must embed any aqua definition inline, because there is no registry checkout to read at run time.

### Root integrity check

With `VerifyRootIntegrity` set, `New` refuses to start when `ConfigDir`, `ToolsDir` or one of `bin/`, `opt/`, `npm/`, `npm/bin`, `npm/lib`, `npm/lib/node_modules`, `python/`, `python/bin`, `python/tools` and `python/interpreters` fails a check. It checks the paths that exist first, and creates nothing under `ToolsDir` when one fails. Then it creates every listed directory under `ToolsDir` and checks again, so each one is judged from the first start. Every listed path must:

- be a directory and not a symlink, that the engine can inspect;
- belong to root, to the account the engine runs as or to a user in `TrustedUIDs`, and so must every directory the system passes through to reach it, each symlink's target and every `..` included;
- be writable by nobody else, by its mode or by a POSIX.1e or NFSv4 access-control list, and so must every directory above it. A sticky directory above it, such as `/tmp`, may be writable by others, unless its list lets another account take it or rewrite the list. Each user in `TrustedUIDs` counts as root. No group does, group 0 included, so a directory above the tree that its group can write, such as a `root:root 0775` one, needs `chmod g-w`;
- for `ToolsDir`'s managed subdirectories, resolve inside the tools tree. `ConfigDir` may live outside it.

The second check runs after `New` has created `ConfigDir`, `ToolsDir` and the managed directories, so a root it created and the filesystem stored as writable by another account refuses to start as well, leaving what it created in place.

The check only reports. It changes no mode, owner or list, and creates or repairs nothing. It judges those directories, not the files beneath them.

The error matches `ErrRootIntegrity` with `errors.Is`, and `errors.As` gives a `*RootIntegrityError` naming each directory that failed and the first reason it failed. A finding's `Path` names `ConfigDir` and `ToolsDir` by those words and a directory beneath `ToolsDir` by its path relative to it, such as `npm/lib`. It never holds an absolute path, and the findings are sorted by it. The error's text names each directory the same way.

Each root is judged by its path once cleaned, so a symlink at the end of the cleaned path is refused however the path is written. For example, `/data/tools/` and `/data/tools/.` are both judged as `/data/tools`. When `ConfigDir` cleans to the same path as `ToolsDir`, that directory is judged once and named `ToolsDir`. Two different paths that reach one directory are each judged, since each passes through its own directories.

A reason names no path. A custody reason locates the refused directory by its depth, the number of components below `/` of the directory the check had reached with every symlink followed. An example is `fails the custody check: filesafe: not under this process's exclusive control: the directory at depth 2, mode 0775, can be modified by gid 1001`. When the refused owner or writer is a user and `TrustedUIDs` is empty, the reason ends with a hint that names no setting. The hint reads `If that user is already privileged on this host, declare the user as trusted`. A failure in a directory above the tree is reported on every path beneath it. Turn it on when the tools tree lives on a volume someone else controls and your server runs privileged.

## Catalog refresh helpers

- `DefaultCatalogURL` is the latest-download URL of the published catalog.
- `ParseRequireList(raw)` reads a list of tool names for `Refresh.Require`, one per line. Lines starting with `#` and blank lines are skipped.

## Manifest entry fields

An entry's name, its key in `tools.json`, is one path segment of 1 to 80 ASCII letters, digits, `.`, `-`, `_`, `+` or `@`, and never `.` or `..`. It names the tool's directory under `opt/` and the tool in the REST routes, so it never holds a slash. An npm scoped package keeps its scope in `source`, as in `"biome": {"source": "npm:@biomejs/biome"}`. Every field except the name is optional, and the catalog fills in the rest.

| Field | Purpose |
| --- | --- |
| `source` | Where the tool comes from, such as `aqua:cli/cli` or `npm:typescript` |
| `version` | The version to install. Empty means the latest. A hand edit of an installed entry's version applies at its next install or reconcile. An unpinned `apt:` entry installs apt's candidate and takes its version |
| `pin` | Keep this version. Updates skip the entry. A pinned `apt:` entry installs exactly its version, downgrading if needed, and also holds the package |
| `disabled` | Make the entry a template that installs nothing |
| `requires` | Other tools this one needs, installed first. A name with no enabled entry is added from the catalog or enabled at the entry's next install or reconcile, including after a hand edit |
| `python` | For a `pip:` entry, the Python version uv builds the tool on, such as `3.14`. Empty takes the newest. A change through `Patch` reinstalls an enabled tool, and a hand edit applies at its next install or reconcile |
| `version_args` | The arguments that make the tool print its version, for example `["--version"]`. The install check then compares the printed version. When unset, an entry the catalog completes takes the catalog's, and otherwise the check runs `--version` and only requires an answer. An argument may not contain a NUL byte |
| `install`, `uninstall` | The bash scripts for a `manual` source |
| `probe` | The command name, in `bin/`, the install check runs to tell the tool is installed. One name, never a path. Empty means the tool name |

A `_comment` array at the top of `tools.json` survives the engine's rewrites.

## The default seed

`DefaultSeed()` returns four disabled templates, the language servers `gopls`, `typescript-language-server`, `pyright` and `rust-analyzer`. A template downloads nothing until it is enabled. Install knowledge comes from the catalog at that moment, so the seed never goes stale.

Language runtimes such as `node` and `go`, and required packages such as `typescript`, are left out of the seed. The engine adds a missing dependency when it installs, and a seeded row would only be a second place for its version to drift.
