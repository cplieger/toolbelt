# The catalog

This page covers what the catalog holds, how the engine refreshes it while running, and the `toolcatalog` command that compiles and checks it. It is for a developer who bakes a catalog into an image or points the engine at a published one.

## What it holds

The catalog is one JSON file that tells the engine how to install each tool by name. For each tool it holds the source, download templates, checksum location and dependencies. The published catalog holds about 900 tools that run on Linux, compiled from the mise and aqua registries. It also lists the tools it knows and cannot install, each with the reason, so a search can say why a tool is missing. It carries both registries' MIT license texts and a `generated` timestamp.

The compiler takes the first of a tool's mise backends that the engine can install from. An aqua package becomes an `aqua:` entry when it downloads an artifact. Those are aqua's `github_release`, `http`, `github_content` and `github_archive` types. A `go_install` package becomes a `go:` entry and a `cargo` package a `cargo:` entry, when one package path or crate covers every version.

The compiler skips an aqua package of any other type. It also skips a definition with a version or platform that names something the engine does not implement, such as a checksum algorithm or archive format. It skips one with no version that installs on Linux too. A tool with no backend left is listed as unavailable, with the first reason found, such as `aqua type go_build (needs a source build)`.

The compiler lists a tool that installs on at least one supported Linux architecture, so an amd64-only definition stays an entry. `verify -require` checks that every required tool installs on both amd64 and arm64, and names the missing architecture, as [the toolcatalog command](#the-toolcatalog-command) describes.

An aqua definition that builds a GitHub URL needs a `repo_owner` and a `repo_name` that are each one GitHub name. Such a name holds only ASCII letters, digits, `.`, `-` and `_`, is not `.` or `..`, and does not start with `-`. The engine refuses a version lookup or a download that would put another value into a GitHub URL.

The compiler checks these names in downloads only, with the install check it runs on every registry definition. It skips a registry definition whose download needs another value, and an overlay that names such a definition fails the compile. It does not check a definition an overlay embeds, beyond its structure, or the names a version lookup reads. `verify -require` runs the download check on the tools it requires.

The engine publishes an artifact, npm or pip command as a symbolic link in `bin/`. Aqua and mise instead run the file at its real path. A script that finds its helper files next to its own path without resolving the link, such as adr-tools, looks for them in `bin/`. Its install check then fails.

## Runtime refresh

The catalog changes on its own schedule, separate from your image. With `Config.Refresh` set, `RefreshCatalog` and the REST handler's refresh route queue a fetch of the published catalog. A positive `Refresh.Interval` also queues one on a schedule. `SetRefresh` gives a running engine another URL and another interval, for an app with a settings page. The next fetch asks the new URL. Until then, `CatalogInfo` still has the last error of the old one. A URL that is not HTTPS on port 443 with a public host is refused, and `CheckCatalogURL` says so before your settings page saves one. Both look up no name, so a fetch still fails when the name leads to a private address.

The engine never fetches at construction. Call `RefreshCatalog` once your boot work is queued, so the refresh does not run ahead of it.

Each fetched catalog is parsed and checked first. A newer catalog can hold a kind of source that this engine does not know. Such an entry counts as one that cannot be installed, with a reason that says so, and the rest of the file is used. `CatalogInfo` counts these entries in `Skipped`, and the engine log names the first one. Any other mistake refuses the whole file, such as a malformed name or source. So does an entry with the `manual` source or a nonempty `install`, `uninstall`, `probe`, `version_args` or `lsp_command`. Commands come only from the baked catalog, your manifest and your overlays, never from a downloaded catalog or its cache. `VerifyPublished` is that command check.

The refresh keeps the live catalog in two cases. In the first, the download matches both the file the live catalog was prepared from and the file in the cache. In the second, the baked catalog serves and is newer than the download, by the start rule below. Neither case applies your overlays again, but the first does not hold while an overlay file is left out. Any other download goes through these steps before it is used:

1. It must hold at least 400 installable entries, before any overlay.
2. Your `Config.CatalogOverlays` are applied, in order, to a copy of it. The copy's `essential` marks are cleared first, since only your baked catalog and overlays mark a tool essential. A display patch for a tool the file lacks is skipped with a warning. An overlay file that cannot be read, or that has a mistake in it, is left out as a whole, and the engine log names the file and the mistake. The other files still count. The refresh job says so too. The next refresh after you repair the file applies it, or a restart while the baked catalog is the newer one. Until then, the tools it marks `essential` can be removed, and a name in `Refresh.Require` that only this file defines fails step 3.
3. Every name in `Refresh.Require` must resolve, by its name or an alias, to an entry the engine can install. `toolcatalog verify` runs the same check after its own overlays.
4. The fetched file is saved under `ConfigDir` as `tool-catalog.cached.json`.
5. The prepared copy replaces the live catalog in one step.

When the fetch or a check fails, the last good catalog stays and the refresh job fails with the error. When the save in step 4 fails, step 5 still runs and the job succeeds. Only the job output and the engine log warn. A later refresh whose download passes the checks tries the save again. One fetch, retries included, is limited to 2 minutes and 16 MiB.

At start, the engine reads the baked catalog at `Config.CatalogPath`. It takes an empty one when that file is missing or cannot be read or parsed. It applies your overlays to a copy, as step 2 describes.

With `Config.Refresh` set, the engine loads the cached catalog instead, unless the baked one has a newer `generated` timestamp. A valid timestamp counts as newer than a missing or invalid one, and a tie goes to the cache. The engine also keeps the baked one when the cached one is missing, cannot be read or parsed, or fails the checks above.

`CatalogInfo()` reports each registry's tag in `refs` and the commit it named in `commits`. It also reports the `generated` timestamp, the entry count, the last refresh error and whether a refresh schedule is set. The error is the one the latest refresh returned. A refresh that ends with no error clears it and sets the fetch time. That includes a refresh that keeps the live catalog or fails only its save.

The source field says where the live catalog came from: `baked`, `cached`, `remote` or `none`. It is `none` when the baked file had no entries and no cache or download was taken, even if your overlays add entries.

## The toolcatalog command

`cmd/toolcatalog` compiles a catalog and checks it against a list of required tools. It versions with the engine in one module, so a file follows the schema of the release that compiled it. An engine checks the file it reads by the rules of its own release, as [Runtime refresh](#runtime-refresh) says. [tool-catalog](https://github.com/cplieger/tool-catalog) runs it on every registry release and publishes the file that `DefaultCatalogURL` points at. An image can run `verify` against its own required list at build time.

Importing the library does not pull the compiler's TOML and YAML parsers into your build or binary, thanks to Go's module graph pruning. They add a few lines to your `go.sum` only.

```sh
go run github.com/cplieger/toolbelt/v3/cmd/toolcatalog@latest \
    -mise mise-checkout/registry -aqua aqua-registry-checkout/pkgs \
    -overlay overlays.json -refs mise=<tag>@<commit>,aqua=<tag>@<commit> -out tool-catalog.json

go run github.com/cplieger/toolbelt/v3/cmd/toolcatalog@latest \
    verify -catalog tool-catalog.json -require required-tools.txt

go run github.com/cplieger/toolbelt/v3/cmd/toolcatalog@latest \
    try -catalog tool-catalog.json -part 1 -parts 28 -out tries.json
```

Compiling requires `-mise <dir>` and `-aqua <dir>`. It also takes any number of `-overlay <file>`, plus `-refs name=<tag>@<commit>,...` and `-out <file>`, which defaults to `tool-catalog.json`. The compiler has no curated tool set of its own. Your bundled tools reach the catalog through `-overlay`, or at run time through `Config.CatalogOverlays`.

`-refs` gives each registry's tag, written into `refs`, and the commit it named, written into `commits` as 4 to 64 hex digits. The compiler trims whitespace around each pair. A malformed pair, a repeated name or whitespace inside a pair stops the compile. The engine refuses a catalog whose commit is not such hex or names no ref.

The compiler reads each registry's `LICENSE` from the directory above the one you name. It stops when one is missing, so the MIT notice travels with every copy.

`verify` takes `-catalog <file>`, which defaults to `tool-catalog.json`, the required `-require <file>` and any number of `-overlay <file>`. It first checks the `-catalog` file as the engine loads one, and refuses it when it carries a command that [Runtime refresh](#runtime-refresh) refuses in a download. An overlay may carry one. Then it applies the overlays and checks the required names.

It fails when a required name is missing from the catalog. It also fails when a required entry cannot install on Linux amd64 and arm64, for example with no source or a template it cannot read.

For an `aqua:` entry, `verify` resolves the root definition and every version override a version can select, on both architectures. Each resolution applies the first platform override that matches. Where a platform override names a `libc` variant, it resolves under glibc and musl. It uses the code an install uses, without fetching anything.

It fails when one of these resolutions names a package type, archive format, template, checksum type, checksum algorithm or checksum file format the engine does not implement. It also fails on a `version_prefix` that forms no version an install accepts. The error names the override, such as `(version_overrides[2] on linux/arm64)`. It also fails when no version of the definition installs on one of the two architectures, and names that architecture.

`verify` skips a version range upstream fences off with `no_asset`, `error_message` or `supported_envs`. It also skips a version or platform override that switches to a package type the `aqua:` source does not install, such as an old `go_install` range. Registry changes then show up when you publish or build an image, not in a boot job.

`try` installs tools of the catalog for real. Each one gets an empty folder of its own, which `try` deletes afterwards. The file that `-out` names, `tries.json` by default, then says for each tool which version came, how it was checked and why it failed. `-parts` cuts the catalog into that many parts and `-part` chooses one of them, so a daily run can go through the catalog in a month. `-also` takes more names, separated by commas.

`try` runs the programs that it installs, so give it a machine that you throw away, such as a CI job without rights. For more than a few tools it needs a GitHub token in `GITHUB_TOKEN`, and one that can only read is enough. `-for`, such as `-for 200m`, says how long it may begin new tools. When that time is up, or a request limit is reached, `try` reports the tools that are left as not tried.

Overlays merge with `ApplyOverlay`, as at run time. Three checks differ. `verify` fails on an overlay file with a mistake, where the engine leaves the file out. It fails on a display patch for a tool the catalog lacks, where the engine skips it with a warning. It also skips the 400-entry floor that the compiler and the engine apply. Pin the command to the toolbelt version your server uses with `@vX.Y.Z`.

The command names a file you passed by its file name alone, without the directory you gave it in. It names an operating-system failure by its reason. A missing overlay, for example, reads `toolcatalog: overlay overlays.json: no such file or directory`.
