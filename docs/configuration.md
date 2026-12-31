# Configuration

This page lists every `Config` field, the helpers that fill `Config.Refresh`, and every field a manifest entry can carry. It is for a developer calling `toolbelt.New`.

## Config fields

`ConfigDir` and `ToolsDir` are required, and both are absolute paths. Every other field is optional.

| Field | Purpose |
| --- | --- |
| `ConfigDir` | The directory that holds `tools.json` and `tools-state.json`. Required |
| `ToolsDir` | The install tree: `bin/` (the one directory to put on `PATH`), `opt/<name>/<version>/`, `npm/`, `python/`, and `own/` for `Own`. Required |
| `CatalogPath` | The catalog baked into your image. With `Refresh` set, the engine may start from its refresh cache instead, by the start rule in [Runtime refresh](catalog.md#runtime-refresh) |
| `Refresh` | Runtime catalog refresh: the catalog URL, the schedule interval (0 = on demand only, and `New` moves a positive one outside `MinCatalogRefresh`, 1h, and `MaxCatalogRefresh`, 30d, to the nearer of the two and logs a warning, so refuse such a number where a person types it) and the names checked before each swap. `Engine.SetRefresh` changes the first two while the engine runs. Nil keeps the baked catalog |
| `CatalogOverlays` | Your overlay files, applied again to every catalog the engine loads, so the patches survive a refresh |
| `Own` | The tools your app itself cannot do without, by name, each at a version and with a digest your app fixes. See [The app's own tools](how-it-works.md#the-apps-own-tools) |
| `Seed` | The manifest written when none exists: by `New` on a fresh volume, and by `SyncManifest` when it adopts a removed `tools.json`. Nil writes an empty manifest |
| `System` | Binaries baked into your image, reported read-only in `Inventory` |
| `KeepVersions` | How many replaced versions stay under `opt/<name>/` for rollback, the most recently installed first. 0 means the default of 1, and a negative value keeps none |
| `OnJobChanged` | Receives every job state change, one call at a time, outside the job queue's lock. It may read the engine and cancel a job, never start or wait for one. Nil is silent. See [Jobs](how-it-works.md#jobs) and [Job output](security-model.md#job-output) |
| `OnJobOutput` | Receives a running job's output lines in batches. Must not block. Nil is silent. See [Job output](security-model.md#job-output) |
| `GitHub`, `GitLab` | The client that answers the engine's github.com or gitlab.com API reads: a release source's latest release and assets, an aqua package's latest release or tag, the release of a file whose definition states no checksum, and the newest releases of a tool with `prereleases`. A `*forgeapi.Client` that carries your credential satisfies `ForgeReader`, and so does an adapter of your own. `Proxy` does not reach it, so the client's own connection decides its proxy. Nil opens one anonymous forgeapi client for that instance, on its first read. See [Security](security-model.md#network) |
| `InstallerEnv` | Names more environment variables that package managers, `manual` scripts and install checks see, besides [the fixed list](security-model.md#processes-the-engine-starts). Name a variable here when a registry or a script needs it |
| `Proxy` | Chooses the outbound proxy for the engine's own fetches: the catalog refresh, downloads and version lookups. It has the `http.Transport.Proxy` shape, which `httpclient.ProxyFunc` returns, so an app builds it once from `HTTP_PROXY`, `HTTPS_PROXY` and `NO_PROXY` with `envx.Proxy(httpclient.ProxyFunc)`. Nil dials direct. It must decide on the URL alone and be safe for concurrent use. For every fetch but the anonymous GitHub and GitLab reads, the engine resolves and address-checks the destination itself. It asks the proxy for a tunnel to that IP address, so the proxy must accept a `CONNECT` to an address. An `https://` proxy is verified against the system roots. The function is asked once per new connection, with only `scheme://host:port/`. For the anonymous GitHub and GitLab reads, it is asked when that client opens, with `https://api.github.com:443/` or `https://gitlab.com:443/`. It is asked again at the next read only when the open failed. That tunnel names the host, and a proxy that needs a login cannot serve it. When the proxy fails one of the engine's own fetches, the job's error says why in a fixed sentence, such as `fetch catalog failed. The proxy could not be reached`. That error never names the proxy's address, since a caller of the REST handler must not learn it. Installers read the proxy variables from the environment they inherit, so a failure an installer prints can name the proxy, as [Job output](security-model.md#job-output) says |
| `Logger` | The `slog` logger. Nil uses `slog.Default()`. The engine holds none of its locks while a line reaches it, so a handler may call `Inventory`, `Jobs`, `SearchWithCounts` and `CatalogInfo`. One that calls `Shutdown`, `Wait` or `EnsureInstalled` may wait on the call that logged. A handler must not hold a lock its own `Handle` takes while it calls the engine, since the call's own lines can reach it before the call returns. A line can also reach it from another goroutine that is delivering lines at that moment |

Without a catalog, an entry with complete install data can still install. An entry that relies on the catalog for its source or definition fails with an error that names the missing knowledge.

An overlay file is a JSON object with `entries`, keyed by tool name. A word it does not know is a mistake, which leaves the whole file out, except `_comment`, at the top or in an entry, and `upstream` in an entry, which is for a program that raises versions, such as Renovate. An overlay patch carries display fields and `essential`, which makes the engine refuse to remove that tool. A `version` in it holds the tool at that version: every update goes there, even from a newer one, until your next image names another. Use it where a second tool cannot work with the newest release. Write one exact version: a word such as `latest`, or a short `6`, is installed once and then never updated. It does not hold a `manual` or `apt:` tool, or an entry with another source than the catalog's. An entry the user has pinned stays where it is until they update that one tool, and then goes to the held version. The inventory shows the overlay's `description` for a held tool, so say there why it is held. `lsp_command` in it names the command that starts the tool as a language server, such as `["pyright-langserver", "--stdio"]`. After an install, update or reconcile job, the engine starts each such server and asks it to initialize, as an editor does. It does this in a job of its own, of the kind `check-servers`, so nothing that waits for the install waits for the answer. It asks each once after a start, and again after it, or a tool it needs directly, was installed anew. One that answers with an error, or ends, gets `server_error` on its inventory row, in its own words. The tool stays installed and no job fails. The servers of one job have 30 seconds together. One that says nothing until then gets no verdict, and another such job asks those that had no turn. A tool from `apt:` is not asked, because its command is not in `bin/`. An entry an overlay adds must embed any aqua definition inline, because there is no registry checkout to read at run time.

### The two folders

`New` creates `ConfigDir`, `ToolsDir` and the directories it needs below `ToolsDir`: `bin/`, `opt/`, `npm/`, `npm/bin`, `npm/lib`, `npm/lib/node_modules`, `python/`, `python/bin`, `python/tools` and `python/interpreters`. The account your server runs as needs the right to create, rename and delete in both. `New` returns an error when it cannot write to `ConfigDir`. It does not try a `ToolsDir` whose directories exist already, so a missing right there fails the next install.

The engine asks the filesystem to keep its own files, `tools.json` and `tools-state.json`, readable by the server's account alone. If the filesystem does not do that, `New` warns once: `another account can read tools.json, whose commands can hold a secret`. When your server changes the account it runs as, give both folders to the new one.

The engine does not decide who else may write there. If another account can write to `ConfigDir` or `ToolsDir`, to a directory above one or to one of the directories named here, `New` starts all the same and logs one warning: `another account can write to this directory, so it can replace a program this server runs`. The line names the directory, such as `ToolsDir` or `bin`, the account, such as `group 568`, and where its right is: `the directory itself`, `a directory above it`, `a link on its path` or, when a link leads there, `a directory on its path`. When `ToolsDir` is below `ConfigDir`, one line about `ConfigDir` stands for both. Root and the account the server runs as are not named.

You can move `ToolsDir` while your server is stopped. At the next `New`, the links in `bin/` lead to the new place, and nothing is downloaded again. A tool from PyPI names the whole path in its own files, so the next reconcile installs it anew. If your server puts `ToolsDir/bin` on `PATH`, change that as well. Move the folder and do not copy it: while a link still leads to a file in the old one, the engine leaves it alone and refuses to update that tool.

When the engine cannot find out who can write there, it warns with `who else can write to this directory could not be found out` and the reason, and starts. To refuse such a folder instead, create both folders, then ask `filesafe.Trust.CheckCustody` from [filesafe](https://github.com/cplieger/go/tree/dev/core/filesafe) about each before `New`.

[Two servers can share the folders](how-it-works.md#two-servers-on-one-folder), since each locks a file there while it changes something. When a file cannot be locked, the engine warns once with `this file cannot be locked, so two servers that share its folder do not wait for each other`, says why, and works without the lock. That happens on a filesystem without locks, and when the file belongs to an account your server ran as before.

A filesystem that keeps its own permissions, such as a network share, works as long as it lets the server run a file. When it does not, as on a mount with `noexec`, the install of a downloaded tool fails and says so.

`New` refuses to start with an error that matches `ErrRootIntegrity` in these cases:

- one of the directories above exists as something else, such as a file, or is a symlink that reaches nothing
- the engine cannot inspect it
- a directory below `ToolsDir` is a symlink that leads out of `ToolsDir`, since an install or a cleanup would then change files elsewhere

It checks this before it writes anything. `ConfigDir` and `ToolsDir` may be symlinks. So may `bin`, `opt`, `npm` and `python`, each as a whole and to a place inside `ToolsDir`. A symlink deeper down, such as at `npm/bin`, breaks the relative links npm makes. `errors.As` gives a `*RootIntegrityError` that names each directory and why. One folder that is both is named once, as `ToolsDir`. A directory is named `ConfigDir`, `ToolsDir` or by its path below `ToolsDir`, such as `npm/lib`, never by an absolute path.

## Catalog refresh helpers

- `DefaultCatalogURL` is the latest-download URL of the published catalog.
- `ParseRequireList(raw)` reads a list of tool names for `Refresh.Require`, one per line. Lines starting with `#` and blank lines are skipped.

## Manifest entry fields

An entry's name, its key in `tools.json`, is one path segment of 1 to 80 ASCII letters, digits, `.`, `-`, `_`, `+` or `@`, and never `.` or `..`. It names the tool's directory under `opt/` and the tool in the REST routes, so it never holds a slash. An npm scoped package keeps its scope in `source`, as in `"biome": {"source": "npm:@biomejs/biome"}`. Every field except the name is optional, and the catalog fills in the rest.

| Field | Purpose |
| --- | --- |
| `source` | Where the tool comes from, such as `aqua:cli/cli` or `npm:typescript` |
| `version` | The version to install. Empty means the one an overlay holds the tool at, or else the latest. A hand edit of an installed entry's version applies at its next install or reconcile, and lasts until the next update unless `pin` is set. An unpinned `apt:` entry installs apt's candidate and takes its version |
| `pin` | Keep this version. Updates skip the entry. A pinned `apt:` entry installs exactly its version, downgrading if needed, and also holds the package |
| `disabled` | Make the entry a template that installs nothing |
| `requires` | Other tools this one needs, installed first. A name with no enabled entry is added from the catalog or enabled at the entry's next install or reconcile, including after a hand edit |
| `python` | For a `pip:` entry, the Python version uv builds the tool on, such as `3.14`. Empty takes the newest. A change through `Patch` reinstalls an enabled tool, and a hand edit applies at its next install or reconcile |
| `allow_scripts` | For an `npm:` entry, `true` lets its packages run their install scripts. Without it none runs. A change through `Patch` reinstalls an enabled tool, and a hand edit applies at its next install or reconcile. See [Install scripts of npm packages](security-model.md#install-scripts-of-npm-packages) |
| `prereleases` | `true` lets updates take a version its maker marks as not finished, when it is the highest there is. `false` keeps them to releases, even when a prerelease with a higher number is installed. Without the field, a tool that is on a prerelease goes on to newer ones, and any other gets releases. A new tool starts on a prerelease only if its maker has published nothing else. `true` does not apply to `apt:` and `manual` entries. See [Which version an update takes](how-it-works.md#which-version-an-update-takes) |
| `version_args` | The arguments that make the tool print its version, for example `["--version"]`. The install check then compares the printed version. When unset, an entry the catalog completes takes the catalog's, and otherwise the check runs `--version` and only requires an answer. An update that ends the command with an error is refused when the installed version does not. An argument may not contain a NUL byte |
| `install`, `uninstall` | The bash scripts for a `manual` source |
| `probe` | The command name, in `bin/`, the install check runs to tell the tool is installed. One name, never a path. Empty means the tool name |

Beside `tools`, `min_release_age_days` in `tools.json` makes new versions wait that many days, 0 to 365, before an update of all tools or a first installation takes them. Without it nothing waits. [Which version an update takes](how-it-works.md#which-version-an-update-takes) has the rules.

A `_comment` array at the top of `tools.json` survives the engine's rewrites. Any other word the engine does not know, such as a misspelled one, is passed over and lost at its next write. The engine log names its place once for each edit: `tools.json holds a word the engine does not know, which it passes over`.

## The default seed

`DefaultSeed()` returns four disabled templates, the language servers `gopls`, `typescript-language-server`, `pyright` and `rust-analyzer`. A template downloads nothing until it is enabled. Install knowledge comes from the catalog at that moment, so the seed never goes stale.

Language runtimes such as `node` and `go`, and required packages such as `typescript`, are left out of the seed. The engine adds a missing dependency when it installs, and a seeded row would only be a second place for its version to drift.
