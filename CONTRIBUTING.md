# Contributing to toolbelt

The [shared rules](https://github.com/cplieger/.github/blob/main/CONTRIBUTING.md) for commits, releases, synced files and checks apply here.

## Rules

- The catalog's format only grows. Engines of any version read the catalog that [tool-catalog](https://github.com/cplieger/tool-catalog) publishes. A change may add a field or a top-level key. Renaming, removing or redefining one breaks older engines.
- Layers stay apart. Only `httpapi` links an HTTP server library, and only `cmd/toolcatalog` links the TOML and YAML parsers. An import elsewhere adds that library to every program that uses the engine. `layering_test.go` checks this.
- A call that writes the manifest reserves its job first. It does so inside `MutateManifest` and publishes the job after the write, through `commitJob`. A full queue then aborts the write. Never undo a manifest write after the fact: that can erase another call's edit. A reconcile reads the manifest when it starts, so `ReplaceManifest` and `SyncManifest` queue it after their write.
- Only three functions move the applied manifest: `initFiles`, `commitManifestLocked` and `SyncManifest`. If a read moved it, a reconcile during an editor's save could remove every installed tool.
- Only `holdToPin` sets dpkg's hold. An `apt-mark` call elsewhere can finish after a later pin's job and leave dpkg and the manifest in disagreement.
- A version is picked through `latestTag`, or `highestModuleVersion` for Go modules. A comparison of its own would offer a prerelease as everybody's update.
- A cached answer is keyed on every input that decides it. A missing part keeps the old answer after that input changes.
- A folder under `ToolsDir` that holds programs joins `managedDirs`. Otherwise it can be a link out of `ToolsDir`, and `New` does not refuse it.
- A new exported error that a route returns needs a case in `writeEngineError`, or the route answers `400 bad_request`. List it in `docs/http-api.md`.
- A field that is added to an answer the page of tools reads, or changed or removed there, stops the typecheck in `web/`. After such a change, run `go run ./codegen` in `internal/testserver`. Then give the reason in `web/src/fields.node.test.ts` why the page does not read the field, or have `@cplieger/ui/tools` read the new form first. The details of a refusal and the answers to a write are not compared there.
- A new field that decides an install needs three things: a transition in `Patch`, a comparison in `converged`, and a `Reconcile` test that fails without it. Otherwise `Reconcile` reports that all is well while the manifest asks for something else.

## Checks

CI runs `cmd/toolcatalog`'s unit tests but never compiles a catalog from the mise and aqua registries.

After you change the compiler or the catalog types it shares with the engine, run the tool-catalog dry run on your working tree. From a [tool-catalog](https://github.com/cplieger/tool-catalog) checkout next to this one:

```sh
TOOLCATALOG_VERSION=v3.0.0 TOOLCATALOG_RUN='go run -C ../toolbelt ./cmd/toolcatalog' DRY_RUN=1 bash scripts/publish.sh
```

It downloads the pinned mise and aqua registries, compiles them, checks the engine's required tools and writes `./tool-catalog.json`. `TOOLCATALOG_VERSION` only labels the result. It needs `curl`, `jq` and `tar`.

`web/` holds tests only and is never published. They run the page of `@cplieger/ui/tools` against the engine as it stands:

```sh
cd web
npm ci
(cd ../internal/testserver && go build -o /tmp/toolbelt-testserver .)
SSE_FIXTURE=/tmp/toolbelt-testserver npm test
npm run typecheck && npm run lint:eslint && npm run lint:prettier
```

When the build of `internal/testserver` asks for updates to its `go.mod`, run `go mod tidy` there.

A change that breaks the page goes into `@cplieger/ui` first, so that it reads both forms. Then raise the version in `web/package.json` together with the change here.

## Releases

`cmd/toolcatalog` releases with the module under the same tag, and its commits take the `toolcatalog` scope, as in `fix(toolcatalog):`. A compiler change reaches the published catalog only once tool-catalog's pinned `TOOLCATALOG_VERSION` moves to that tag.
