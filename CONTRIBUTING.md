# Contributing to toolbelt

The [shared rules](https://github.com/cplieger/.github/blob/main/CONTRIBUTING.md) for commits, releases, synced files and checks apply here.

## Rules

- Engines of any version may read the catalog [tool-catalog](https://github.com/cplieger/tool-catalog) publishes, from an image or a runtime fetch. A format change may add a field or top-level key. Renaming, removing or redefining one makes older engines misread or refuse the catalog.
- Import rules keep toolbelt's layers apart. Only `httpapi` links an HTTP server library (httpserver, httpwire or sse), and only `cmd/toolcatalog` links the TOML and YAML parsers, directly or through a dependency, though `go.mod` lists httpserver and both parsers. An import elsewhere adds that library to every program that links that package: the engine root and `pin` are linked by programs that serve no HTTP, `cmd/toolcatalog` among them, and the root, `pin` and `httpapi` by programs that need no TOML or YAML parser. `layering_test.go` checks both rules with `importrules`.
- toolbelt is one module, because a part becomes its own module only when the split keeps a substantial amount of code out of some program's build, outside programs included since toolbelt is published for general use. None is kept out today: a program that imports only the engine root or `pin` already compiles no `httpapi`, httpserver or parser package, which `layering_test.go` holds. On 13 Dec 2026 marotte and web-terminal-kiro import the root, `pin` and `httpapi` together and run `cmd/toolcatalog` as a Go tool, tool-catalog runs `cmd/toolcatalog` as a pinned tool, and no outside importer has named a need. Check this again when a new program adopts toolbelt.
- An engine call that writes the manifest and queues a job for it reserves the job inside `MutateManifest` and publishes it after the write, through `commitJob`, as `Add`, `Patch` and `Remove` do. A queue refusal then aborts the write, so the manifest never records a state no job will bring about and there is no undo write to erase another call's edit, and the worker never starts the job against the old manifest. Never undo a manifest write after the fact. A reconcile is the exception: it reads the manifest when it starts and only shutdown refuses one, so `ReplaceManifest` and `SyncManifest` enqueue it after their write.
- The manifest store answers an absent or unreadable `tools.json` from the applied manifest, the one it last wrote or adopted, and only `initFiles`, `commitManifestLocked` and `SyncManifest` move that record. A read that moved it, or answered an empty manifest, would let a reconcile run during a rename-away save remove every installed tool.
- An `apt:` row's dpkg hold is set only by `holdToPin`, the last step of every job that installs the row, which reads the pin from the manifest as it stands then. A pin change queues such a job, and `Reconcile` counts a hold that differs from the pin as not converged. An `apt-mark` call anywhere else, or one fed a pin read earlier, can finish after a later pin's job, and dpkg's hold then disagrees with the manifest.
- A version source that lists several versions picks through `latestTag`, or `highestModuleVersion` for the Go module proxy, which skip prereleases unless the recorded version is one. A highest-version comparison of its own would offer a prerelease such as `v27.0.0-alpha.0` as every user's update.
- A cached answer is keyed on every input that decides it: a probe verdict on the declared `version_args`, the probed file's identity and a `pip:` tool's resolved interpreter's identity (`fileIdentity`: device, inode and ctime besides path, mode, size and mtime, since a replacement can keep those four), a latest version on the prerelease line and the aqua definition's `type`, `version_source`, `version_filter` and `version_prefix`. A missing key part keeps serving the old answer after that input changes.
- A directory under `ToolsDir` that holds code the engine runs joins `managedDirs`, and the install that writes into it creates it with `ensureManagedDirs`. A directory left out may be a symlink that leads out of `ToolsDir`, and `New` does not refuse it.
- A new sentinel error that an `httpapi` route returns needs a case in `writeEngineError`, or the route answers 400 `bad_request`. Add it under "Replies and refusals" in `docs/http-api.md` and to the README's API list too.
- `converged` compares every manifest input an install decides on with the state record or the live check: the version, `python`, the dependency edges and an `apt:` row's pin, its version when pinned, and dpkg's version against the record a failed install left. A new install-deciding field needs a `Patch` transition, a `converged` comparison and a red `Reconcile` test, or `Reconcile` reports converged while the manifest asks for something else.

## Checks

CI runs `cmd/toolcatalog`'s unit tests but never compiles a catalog from the mise and aqua registries.

After you change the compiler or the catalog types it shares with the engine, run the tool-catalog dry run on your working tree. From a [tool-catalog](https://github.com/cplieger/tool-catalog) checkout next to this one:

```sh
TOOLCATALOG_VERSION=v3.0.0 TOOLCATALOG_RUN='go run -C ../toolbelt ./cmd/toolcatalog' DRY_RUN=1 bash scripts/publish.sh
```

It downloads the pinned mise and aqua registries, compiles them, checks the engine's required tools and writes `./tool-catalog.json`. `TOOLCATALOG_VERSION` only labels the result. It needs `curl`, `jq` and `tar`.

## Releases

`cmd/toolcatalog` releases with the module under the same tag, and its commits take the `toolcatalog` scope, as in `fix(toolcatalog):`. A compiler change reaches the published catalog only once tool-catalog's pinned `TOOLCATALOG_VERSION` moves to that tag.
