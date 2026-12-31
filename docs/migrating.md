# Migrating

This page lists each change that needs something from your code or your operators, with the steps to take, newest first. To see the steps between two pins, read the sections added between their tags: `git diff v3.16.0-dev.110..v3.16.0-dev.119 -- docs/migrating.md`, with your old and new tags.

## Each log line has a fixed name

The message of a log line was a sentence. Now it is a name, such as `tools.job.failed`, and a sentence for a person stands in the field `detail`. [Log lines](logs.md) lists them all.

Two fields have another name:

- `job` is `job_id`.
- `error` is `reason`, as most lines had it already.

Steps:

1. If an alert, a search or a test looks for one of the sentences on the left, look for the name instead.
2. If it reads `job` or `error`, read the new field.

| Before | Now |
| --- | --- |
| `toolbelt: apt package index loaded` | `tools.apt_index.loaded` |
| `toolbelt: apt package index unavailable, falling back to the conservative name check` | `tools.apt_index.unavailable` |
| `toolbelt: apt package index refresh failed` | `tools.apt_index.refresh_failed` |
| `toolbelt: apt-get update failed, parsing whatever index is on disk` | `tools.apt_index.update_failed` |
| `toolbelt: apt packages are unavailable` | `tools.apt.unavailable` |
| `toolbelt: tools.json cannot be used, so the last good one counts until it is repaired` | `tools.list.edit_unusable` |
| `toolbelt: tools.json can be used again` | `tools.list.usable` |
| `toolbelt: tools.json cannot be used, so nothing is installed, changed or removed until it is repaired` | `tools.list.unusable` |
| `toolbelt: tools.json is gone with all else in its folder, so the list from before stays in use` | `tools.list.folder_gone` |
| `toolbelt: catalog unavailable` | `tools.catalog.unavailable` |
| `toolbelt: catalog loaded` | `tools.catalog.loaded` |
| `toolbelt: the catalog has entries this engine is too old to install; the rest is used` | `tools.catalog.entries_skipped` |
| `toolbelt: the time between two catalog refreshes is outside its range, so the nearest one allowed is used` | `tools.catalog.interval_moved` |
| `toolbelt: refresh cache unreadable, falling back to baked catalog` | `tools.catalog_cache.unusable` |
| `toolbelt: baked catalog newer than refresh cache, using baked` | `tools.catalog_cache.outdated` |
| `toolbelt: refresh cache unusable, falling back to baked catalog` | `tools.catalog_cache.unusable` |
| `toolbelt: catalog loaded from refresh cache` | `tools.catalog_cache.loaded` |
| `toolbelt: a catalog overlay was left out` | `tools.overlay.left_out` |
| `toolbelt: overlay patches unknown tool, skipping` | `tools.overlay.tool_unknown` |
| `toolbelt: overlay holds a tool at a version its source does not have, not holding it` | `tools.overlay.version_ignored` |
| `toolbelt: catalog refreshed` | `tools.catalog.refreshed` |
| `toolbelt: refresh cache not persisted` | `tools.catalog_cache.not_saved` |
| `toolbelt: refresh cache not durable` | `tools.catalog_cache.not_durable` |
| `toolbelt: scheduled catalog refresh not enqueued` | `tools.catalog.refresh_not_queued` |
| `toolbelt: search: manifest unreadable, results unfiltered` | `tools.search.not_filtered` |
| `toolbelt: reconcile update pass not enqueued` | `tools.update.not_queued` |
| `toolbelt: planning error not recorded` | `tools.failure.not_recorded` |
| `toolbelt: blocked reason not recorded` | `tools.failure.not_recorded` |
| `toolbelt: manifest version failure not recorded` | `tools.failure.not_recorded` |
| `toolbelt: apt hold failure not recorded` | `tools.failure.not_recorded` |
| `toolbelt: resolve error not recorded` | `tools.failure.not_recorded` |
| `toolbelt: verification failure not recorded` | `tools.failure.not_recorded` |
| `toolbelt: a forge repository moved; read at its new home, so update the catalog entry` | `tools.repository.moved` |
| `toolbelt: a download that was cut short stays on disk` | `tools.download.not_removed` |
| `toolbelt: installing UNVERIFIED artifact: the definition declares no checksum source` | `tools.artifact.unverified` |
| `toolbelt: REFUSING install: declared checksum not verified` | `tools.artifact.refused` |
| `toolbelt: could not record the install time of a version directory` | `tools.version.time_not_recorded` |
| `this file cannot be locked, so two servers that share its folder do not wait for each other` | `tools.lock.unavailable` |
| `who else can write to this directory could not be found out; an account that can may replace a program this server runs` | `tools.folder.writers_unknown` |
| `another account can write to this directory, so it can replace a program this server runs` | `tools.folder.writable_by_others` |
| `toolbelt: job cancelled` | `tools.job.cancelled` |
| `toolbelt: job timed out` | `tools.job.timed_out` |
| `toolbelt: job failed` | `tools.job.failed` |
| `toolbelt: a kept version does not work either` | `tools.kept_version.unusable` |
| `toolbelt: the language servers are not asked` | `tools.server_check.not_queued` |
| `toolbelt: a language server could not be asked` | `tools.server_check.failed` |
| `toolbelt: a language server did not answer in time, which says nothing about it` | `tools.server_check.timed_out` |
| `toolbelt: an installed language server cannot serve; its row and the job's output say why` | `tools.server.unusable` |
| `toolbelt: the temporary folder of a language server's check stayed` | `tools.server_check.folder_not_removed` |
| `toolbelt: tools.json holds a word the engine does not know, which it passes over` | `tools.list.word_unknown` |
| `toolbelt: manifest write not durable` | `tools.list.not_durable` |
| `toolbelt: config dir accepted a probe write but its teardown failed` | `tools.folder.test_file_not_removed` |
| `toolbelt: reconcile after a manifest change not enqueued` | `tools.reconcile.not_queued` |
| `toolbelt: a command of an own tool is not in bin/` | `tools.link.not_created` |
| `toolbelt: install probe failed; tool will be reinstalled` | `tools.check.failed` |
| `toolbelt: install NOT verified by execution, presence only` | `tools.check.presence_only` |
| `toolbelt: install probe passed` | `tools.check.passed` |
| `toolbelt: install check failed; version not installed` | `tools.version.refused` |
| `toolbelt: a link in bin/ still leads to the folder the tools were in before` | `tools.link.not_moved` |
| `toolbelt: the links in bin/ may lead to the old folder again after a crash` | `tools.link.not_durable` |
| `toolbelt: ToolsDir was moved, and the links in bin/ lead to it again` | `tools.link.moved` |
| `toolbelt: REFUSING to start: a managed root is no directory or leads outside the tools folder` | `tools.folder.refused` |
| `toolbelt: GitHub could not be asked who built a download` | `tools.signature.unknown` |
| `toolbelt: the version that stays in use was not written to tools.json` | `tools.list.version_not_recorded` |
| `toolbelt: a refused version was not recorded` | `tools.refusal.not_recorded` |
| `toolbelt: install error not recorded` | `tools.failure.not_recorded` |
| `another account can read tools.json, whose commands can hold a secret` | `tools.list.readable_by_others` |
| `toolbelt: installing a version although its source does not say since when it is out` | `tools.version.age_unknown` |
| `installing` | `pin.install.started` |
| `installed` | `pin.install.done` |
| `archive SHA-256 verified against the pinned digest` | `pin.archive.verified` |
| `moved a directory away from the pinned version's name: it is no complete version and holds more than an interrupted removal leaves` | `pin.folder.moved_aside` |
| `failed to sweep stale temps beside the state record` | `pin.state.sweep_failed` |
| `could not inspect or reclaim some stale temps beside the state record` | `pin.state.sweep_failed` |
| `failed to open the root to publish the convenience symlinks` | `pin.link.folder_unusable` |
| `not retracting the convenience symlinks in the former link dirs: the link dir could not be opened or examined, so a former link dir that resolves to it cannot be told apart` | `pin.old_link.cleanup_skipped` |
| `not publishing the convenience symlinks: the link dir could not be created or opened` | `pin.link.folder_unusable` |
| `not publishing the convenience symlinks: the link dir could not be examined` | `pin.link.folder_unusable` |
| `failed to sync the link dir after republishing the convenience symlinks` | `pin.link.not_durable` |
| `not retracting the convenience symlinks in a former link dir: it could not be opened, so it may resolve to the link dir` | `pin.old_link.kept` |
| `not retracting the convenience symlinks in a former link dir: it could not be examined, so it may resolve to the link dir` | `pin.old_link.kept` |
| `not retracting the convenience symlinks in a former link dir that resolves to LinkDir` | `pin.old_link.same_folder` |
| `failed to sync a former link dir after retracting its convenience symlinks` | `pin.old_link.not_durable` |
| `failed to stage a convenience symlink` | `pin.link.failed` |
| `failed to publish a convenience symlink; the link keeps its previous target or stays absent, the primary path is unaffected` | `pin.link.failed` |
| `published a convenience symlink` | `pin.link.created` |
| `not publishing a convenience symlink: an entry at its name could not be examined` | `pin.link.failed` |
| `not publishing a convenience symlink: another owner of the link dir holds an entry at its name` | `pin.link.name_taken` |
| `not publishing a convenience symlink: its stale staged link could not be removed` | `pin.link.failed` |
| `failed to list a link dir to retract stale convenience symlinks` | `pin.old_link.kept` |
| `not retracting a convenience symlink: it could not be examined; it may dangle` | `pin.old_link.kept` |
| `failed to retract a convenience symlink; it may dangle` | `pin.old_link.not_removed` |
| `retracted a convenience symlink` | `pin.old_link.removed` |
| `not reinstalling the pinned version: its directory could not be inspected, and an install replaces it` | `pin.install.skipped` |
| `waited for another server that worked on this package in the same folder` | `pin.lock.waited` |
| `install failed; keeping any previously complete version` | `pin.install.failed` |
| `failed to open the installation root to record the activation` | `pin.version.time_not_recorded` |
| `failed to record the activation time; retention may keep an older predecessor` | `pin.version.time_not_recorded` |
| `retrying the install after a failure` | `pin.install.retry_scheduled` |
| `no usable version is installed and the bounded install retries are exhausted; the installation can still be repaired in place and picked up by a rescan` | `pin.install.given_up` |
| `a best-effort assertion failed; a dependent feature may misbehave` | `pin.setting.failed` |
| `failed to assert a required assertion; withholding readiness because a guarantee the install depends on does not hold` | `pin.setting.refused` |
| `serving a previously installed version; the pinned version could not be installed or inspected` | `pin.version.other_used` |
| `version active` | `pin.version.active` |
| `no usable version is installed; readiness stays withheld until one is` | `pin.version.missing` |
| `failed to encode the state record` | `pin.state.not_saved` |
| `failed to persist the state record; it is diagnostic only, so readiness is unaffected` | `pin.state.not_saved` |
| `not counting a version directory towards retention: it would not survive selection's version probe` | `pin.version.not_counted` |
| `pruning a version directory: its artifact reports a different version than the directory and sentinel claim, so the install was replaced or tampered with` | `pin.version.mismatched` |
| `not activating, replacing or deleting a version directory: it could not be inspected` | `pin.version.not_checked` |
| `excluding a version directory: its artifact did not answer the version probe` | `pin.version.no_answer` |
| `removing a version directory: its artifact reports a different version than the directory and sentinel claim, so the install was replaced or tampered with` | `pin.version.mismatched` |
| `skipping the retention prune: the installation root could not be listed` | `pin.cleanup.skipped` |
| `pruned superseded versions` | `pin.cleanup.done` |
| `failed to sync the installation root after pruning` | `pin.cleanup.not_durable` |
| `not removing a directory that is no complete version: it holds more than an interrupted removal leaves` | `pin.folder.kept` |
| `removed incomplete install directories` | `pin.cleanup.unfinished_removed` |
| `failed to open the installation root for pruning` | `pin.cleanup.skipped` |
| `failed to remove an install directory` | `pin.cleanup.failed` |
| `toolbelt: a new version waits for a person: it` and more words | `tools.version.waits_for_person` |
| `toolbelt: a callback of the app panicked` | `tools.callback.panicked` |
| the text of `Config.Notice`, in `pin` | `pin.install.notice`, with the text in the field `notice` |

## Two servers can share the folders

Two engines on one `ConfigDir` or `ToolsDir` could each undo what the other did. The start of one deleted what the other was downloading, and a tool added in one could be gone after a save in the other. Now each locks what it does there, and the other waits. [Two servers on one folder](how-it-works.md#two-servers-on-one-folder) has the rules. `pin` does the same in its folder.

`v3.16.0-dev.243` refused the second engine instead. `ErrInUse` and `InUseError` of that version are gone.

Steps:

1. If you wrote code for `ErrInUse`, delete it.
2. If your app watches `ConfigDir`, leave `tools.json.lock` out.
3. If your app locks one of these folders itself, lock the folder or a file of another name than `toolbelt.lock` and `tools.json.lock`.

`New` also logs a warning now when it moves `Refresh.Interval` into its range. Before, it did so without a word.

## A tool on a prerelease goes on to newer ones again

Since `v3.16.0-dev.212`, an update moved a tool on a prerelease to the newest release, unless its entry had `"prereleases": true`. Now such a tool goes on to newer prereleases without the field, on every source that has them. A tool on a release gets releases, as before.

- A tool whose maker has published only prereleases can be added without a version again on npm, PyPI and crates.io, and now on the other sources too.
- `"prereleases": false` is new. It keeps a tool to releases, and `PATCH` with `false` writes it.
- In Go, `Tool.Prereleases` and `AddRequest.Prereleases` are a `*bool`, where nil means that nobody said anything. `ToolInfo.Prereleases` and the row in the list stay a bool, and say what an update does.

Steps:

1. If your Go code sets one of the two, write `new(true)` or `new(false)`. Leave it out to let the version decide.
2. If a tool of yours is on a prerelease and shall go back to releases, switch `prereleases` off for it.

## A failed download or lookup says why in a sentence

The error of a failed request ended in a word such as `refused` or `dns_failed`. Now it ends in a sentence of [httpclient](https://github.com/cplieger/go/tree/dev/httpclient), the same that the other apps show. This holds for a job's error, for the `message` of an API reply and for `LastError` of `pin`.

| Before | Now |
| --- | --- |
| `nodejs.org request failed: timeout` | `nodejs.org request failed. No answer came in time` |
| `download: HTTP 403` | `download: HTTP 403. The server does not allow this` |
| `fetch catalog failed at the outbound proxy: dial_failed` | `fetch catalog failed. The proxy could not be reached` |
| `fetching the archive from example.com refused: bad_port` | `fetching the archive from example.com failed. The address uses a port that is not allowed` |

The error codes stay the same, and so does what `errors.Is` and `errors.As` find. In the log, the lines `install failed` of `pin` and `toolbelt: job failed` of the engine have the short word as `cause`. A failure at a proxy begins with `proxy_`, such as `proxy_dial_failed`. A name that could not be looked up is `dns`.

1. If a test of yours, or a log query on `pin`'s `reason`, looks for one of the old words, look for the new sentence or for `cause`.

## Archives are unpacked by a library of its own

The engine and `pin` unpack with [`github.com/cplieger/go/unpack`](https://github.com/cplieger/go/tree/dev/unpack) now. The rules for names, links and permissions stay the same, and so do the limits of 16 GiB and 250,000 entries, or 3 GiB and 20,000 for `pin`. What differs:

- A zip archive with too many entries is refused before its list is read into memory.
- `xz` and `zstd` get at most 1 GiB of memory for their dictionary, and 64 MiB beside it.
- A tar archive that ends without its two closing blocks is refused, since it can have been cut off.
- The texts of a failed unpack are other ones, such as `unpack: corrupt tar.xz stream`, and what `xz` or `zstd` printed is no longer in them. A refused entry keeps its form, such as `unpack: entry 12: the name leaves the destination`.

Steps:

1. If your code, a test or an alert matches the text of a failed unpack, match the new one. In an error of `pin`, a crossed limit is a `*unpack.LimitError`, which `errors.As` finds.
2. If your app installs an archive of its own with `Config.Own` or `pin`, unpack it once with the new version. `unpack: the tar ends without its closing blocks` means that its end is missing. A dictionary over 1 GiB reads as `unpack: corrupt tar.xz stream`. Pack such an archive again with `tar` and `xz -9` or less.

## The small Go libraries come from one module, core

toolbelt takes `errcode`, `filesafe`, `jsonx`, `masked`, `pathinside`, `slogx`, `systembin`, `textsafe` and `urlform` from `github.com/cplieger/go/core`, where each was a module of its own. Nothing the engine or the routes do changes. `httpapi.CodeSpecs()` also states the waits of `tool_queue_full` and `tool_shutting_down` now, in `RetryAfter`.

Steps:

1. Take the newest version of every other library of `cplieger/go` that your app uses, in the same change. `httpwire` up to `v1.0.0-dev.119`, for example, is written for the old `errcode` and does not compile beside this toolbelt.
2. Give `Config.GitHub` and `Config.GitLab` a client of the `forgeapi` version that toolbelt requires. Its sign-in takes a `masked.Secret` from `github.com/cplieger/go/core/masked`.
3. Where your app keeps its own list of error codes, or a function you give to `httpapi.WithErrors` names `errcode.Code`, import `errcode` from `core`. `httpapi.CodeSpecs()` returns its types.
4. Where your code compares an error of toolbelt or `pin` with a value or a type of `filesafe` or `jsonx`, such as `filesafe.ErrNotRegular` or `*jsonx.Error`, import that from `core` too. The old import still compiles, but it never matches.

[core's page](https://github.com/cplieger/go/blob/dev/core/docs/migrating.md) has the new paths.

## The number of days a version waits is a Count

`Settings.MinReleaseAgeDays` and `httpapi.SettingsRequest.MinReleaseAgeDays` are a `toolbelt.Count` and no longer an `int`, so the TypeScript types can be written from them. The JSON is the same.

Steps:

1. Where your Go code gives `Settings` an `int` variable, write `toolbelt.Count(days)`, and `int(settings.MinReleaseAgeDays)` where it needs an `int`. `SettingsRequest` takes a pointer: after `count := toolbelt.Count(days)`, give it `&count`.
2. If your page has its own code for the tools, look at [`@cplieger/ui/tools`](https://github.com/cplieger/ui/blob/dev/docs/screens/tools.md), which can take its place. It needs `@cplieger/ui` 1.3.0-dev.147 or later, which npm has under the tag `dev`.

## A yes to removing other tools names them, and the waiting jobs are listed

Removing or disabling a tool that others need took a yes to all of them, whichever they were by then. Now the yes names the tools. If another one needs the tool in the meantime, nothing is removed and the call answers with all of them.

- `RemoveWithDependents(name)` is gone, and `Remove(name, with...)` takes the names. `PatchRequest.Force` is a list of names, where it was a bool.
- `DELETE {prefix}/{name}` takes the names in `force`, separated by commas, and `PATCH` a list. When another tool needs this one, `force=1` is refused with 409, as a yes to nobody. A bool in `force` of a `PATCH` is refused with 400, `false` too.
- `Jobs()` returns the active job, those that wait and the ended ones, and `GET {prefix}/jobs` has them in `waiting`. With `?output=<id>` only that job carries its output.

Steps:

1. Leave `force` out of the first call. After a 409 `tool_has_dependents`, show the `dependents` it names, and send back those the person said yes to. A second one names the set of now, so ask again. A 409 `tool_essential` can also come second, when one of them is needed by your app: then say so, and send nothing more.
2. In Go, replace `RemoveWithDependents(name)` by `Remove(name, names...)` and `Force: true` by `Force: names`, with the names the person said yes to, and `active, recent := e.Jobs()` by `active, waiting, recent := e.Jobs()`.
3. If your page polls the jobs, add `?output=` with the id of the job whose output it shows, and with nothing when it shows none.

## The module requires httpclient v2.0.0-dev.42 and httpserver v3.0.0-dev.85

An app that pins an older version of these two is raised to them, and to scheduler `v3.0.0-dev.32`. Code that only calls toolbelt changes nothing.

Steps:

1. If your app opens a WebSocket or limits failed sign-ins with httpserver, follow the first three sections of [httpserver's page](https://github.com/cplieger/go/blob/dev/httpserver/docs/migrating.md). The first one closes a hole.
2. If your app takes keys out of texts with httpclient, or gives it a proxy function that reads more than scheme and host, follow the first two sections of [httpclient's page](https://github.com/cplieger/go/blob/dev/httpclient/docs/migrating.md).

## A tool that its publisher's build signed stays signed

For a file from a GitHub release, the engine asks GitHub whether the publisher's own build made it, and `ToolInfo.Provenance`, `provenance` on the row, says `attested` when it did. An update of all tools leaves out a new version without that signature when the version in use has one. [Checksums](security-model.md#checksums) has the rule.

Steps:

1. If your app shows tools to a person, you can show `attested` beside `verified`.
2. If your app passes a reader of its own in `Config.GitHub`, give it a method `ForgeClient() *forgeapi.Client` that answers the client it reads through now. Without it, the engine asks this one question anonymously.
3. To go back to an older version of your app after using it, first remove every `signed` and `signed_by` from `tools-state.json`. An older engine refuses a state file with fields it does not know.

## Language servers are asked in a job of their own

The engine asked an overlay's language servers whether they can serve at the end of an install, update or reconcile job, and a server that said nothing held the job for 30 seconds. Now the job ends when everything is installed. If there is a server to ask, a job of the new kind `check-servers` follows. It installs nothing.

Steps:

1. If your app has a word for each kind of job, add one for `check-servers`, or leave these jobs out.
2. If your app reads `server_error` when a job ends, read it again when this one ends.

## An app can fix a tool for itself

`Config.Own` holds the tools your app itself cannot do without, at a version and digest your app fixes. [The app's own tools](how-it-works.md#the-apps-own-tools) has the rules. It is meant to take the place of the `pin` package, which will go when no app uses it.

- `GET {prefix}` and `Inventory` have a new list, `own`, and a job can have the kind `own`. Both appear only when your app sets `Config.Own`.
- `New` makes one more folder, `own/`, under `ToolsDir`.

Steps, if your app uses `pin`:

1. Give the program in `Config.Own`, with the version and digests you gave to `pin.Config`. Name the variables of its `Env` in `Config.InstallerEnv`, and set them in your process.
2. Before the other tools start, call `EnsureInstalled` with its name. After a failure, call it again later, for example with `httpclient.JitteredBackoff` between the calls.
3. In place of `Path` and `Version`, use `Installed`. Say in your app when it names another version than yours. If your app goes on after an error of `New`, use `InstalledOwn` there.
4. Run what you had in `Assertions` yourself, before your app says that it is ready.
5. Tell people that they can delete `<name>-versions` under the tools folder. The engine takes over the link in `bin/`.

## More downloads are checked against a checksum

`toolcatalog compile` adds the checksum of eight publishers whose aqua definition names none, among them Node.js, Go and Docker. [Checksums](security-model.md#checksums) lists them. A version that has such a checksum reads `verified` in `checksum` after its next install, where it read `unverified`. When the publisher's checksum file cannot be read, or does not match, that install is refused.

Steps:

1. Change nothing for the published catalog: the additions arrive with it. If you compile a catalog into your image, build it with the `toolcatalog` of this version.

## Errors name the library, and a wrong setting is `ErrConfig`

- `New` answers a value your app got wrong in `Config`, such as a missing folder or a name that is none, with an error that matches the new `ErrConfig`.
- The text of each exported error now begins with `toolbelt:` and a space. What a person reads leaves it out: the REST answers, `last_error`, and a job's error and output are as before.
- With no logger, a line goes to `slog.Default()` as it is when the line is logged, where it was the one from when `New` ran. A panic in `OnJobChanged` or `OnJobOutput` is logged and ends that one call, where it ended your app.

Steps:

1. If your code or tests compare the text of such an error, use `errors.Is`.
2. If your app shows an error of a Go call to a person, cut the leading `toolbelt:` and its space off.

## A new kind of catalog entry no longer costs an older app the whole catalog

When the published catalog held an entry with a kind of source the engine did not know, the engine refused the whole file. Now it leaves out that entry, lists it under the tools it cannot install with the reason `its source <kind> needs a newer version of this app`, and uses the rest. `CatalogInfo.Skipped` and `skipped` count these entries. This helps versions from this one on.

Steps:

1. Change nothing. If your app shows the age of the catalog, you can show `skipped` beside it.

## A broken update of an npm, pip, cargo or go tool is taken back

These four package managers install over the version in use. When the new version did not pass its install check, the job failed and the broken version stayed. Now the engine installs the version before it again, in the same job, which still fails and says both.

- For every source but `apt:` and `manual`, a version that failed its check no longer stays on the row: `version` goes back to the one in use, with its `python`, and `last_error` says why.
- An update of all tools passes over such a version for a week. [Install checks](security-model.md#install-checks) has the rules.

Steps:

1. Change nothing. If your app tells a person about a failed update, the error now ends with the version that stays in use, or says that it could not be installed again.
2. To go back to an older version of your app, first remove every `source`, `refused` and `replaced` from `tools-state.json`. An older engine refuses a state file with fields it does not know.

## A broken tools.json no longer stops the engine at its start

`New` failed when `tools.json` had a syntax error or a value the engine refuses. Now it returns an engine that changes nothing and waits for the repair, as [A broken tools.json at the start](how-it-works.md#a-broken-toolsjson-at-the-start) describes. The new `Engine.ManifestProblem` says what is wrong with the file.

Steps:

1. If your app looks for `ErrManifestInvalid` in the error of `New`, look at `ManifestProblem` after `New` instead. Code that waits for the repair and then calls `New` again is no longer needed.
2. If your app has a health check or a page for the tools, show `ManifestProblem` there.

## New versions can wait a number of days

`min_release_age_days` in `tools.json` holds a new version back until it has been out that many days. It is off without the field, and then nothing changes. [Which version an update takes](how-it-works.md#which-version-an-update-takes) has the rules. In Go, the field is `Manifest.MinReleaseAgeDays`, read and written with `Engine.Settings` and `Engine.SetSettings`. Over the network, it is `GET` and `PUT {prefix}/settings`.

- A version check at crates.io works again. The site refuses the name Go's client gives itself, so every check of a `cargo:` tool failed.
- `Latest` on an inventory row is now the version an update of all tools would take. A version that waits is in `WaitingVersion` and `WaitingUntil`.

Steps:

1. If your app shows tools to a person, show `waiting_version` with `waiting_until` in the row, and offer the number of days on your settings page. Say there that an update of a tool by its name takes its newest version at once.
2. If you bind `httpapi.Routes()` with an access rule per route, add rules for `settings.get` and `settings.put`.
3. To go back to an older version of your app after using it, first remove every `seen` from `tools-state.json`. An older engine refuses a state file with fields it does not know. It also drops `min_release_age_days` from `tools.json`, so set the number again when you return.

## tools.json is read by the rules of encoding/json/v2

The engine reads `tools.json`, `tools-state.json`, the catalog and your overlays with a newer version of its JSON library, which stands on Go's own `encoding/json/v2`.

- **A name counts as it is written.** `"Pin": true` was read as `pin` before. Now it is a word the engine does not know: the log names its place, and `ReplaceManifest` and `WriteManifest` refuse it. The HTTP handler answers a body with such a name with `400 bad_request`.
- The texts of a refusal changed, such as `wrong type at byte 48 in tools[*].disabled: want boolean, got string`. The place is now the first byte of what was refused, counted without a byte order mark.

Steps:

1. This version brings forgeapi `v3.0.0-dev.119`, httpserver `v3.0.0-dev.81` and jsonx `v2.0.0-dev.3` with it. If your app uses httpwire, take `v1.0.0-dev.107` or later in the same step, and any other library that calls jsonx in a version made for it. Then follow httpserver's own page of changes.
2. If your overlay files, the tool lists your app writes or the bodies it sends to the handler have a name with another letter case than in [Configuration](configuration.md), correct it.
3. If your code or tests compare these texts, change them. For `tools.json`, compare the error with `ErrManifestInvalid` instead. `jsonx.ErrDuplicateKey`, which a repeated name in an overlay matched, is gone: read the kind from the error's `*jsonx.Error`.

## A tool follows prereleases only when it says so

Until now, a tool whose installed version was a prerelease followed prereleases from then on, and nothing showed it. Now the entry's `prereleases` decides, off by default: `Tool.Prereleases`, `AddRequest.Prereleases`, `PatchRequest.Prereleases` and `prereleases` on the inventory row. With it, npm, PyPI, crates.io and GitHub releases give a prerelease that is above the newest release, which they did not before.

- Without it, the next update moves an installed prerelease to the newest release, even a lower one. A later version changed this: see the section above on tools that are on a prerelease.
- A tool whose maker has published only prereleases stays where it is, and an update no longer fails for it. On npm, PyPI and crates.io, such a tool was updated before.
- A counter in a prerelease counts as a number: `2.0.0rc10` is above `2.0.0rc9`.
- The refusal of a lookup that finds only prereleases now ends with `set prereleases on the tool to take them`.

Steps:

1. If your users follow prereleases of a tool, tell them to set `"prereleases": true` on it in `tools.json`, before the first update by the new version. A pinned tool needs nothing.
2. If your app shows tools to a person, offer a switch for it, which `PATCH {prefix}/{name}` takes.

## An update that crashes on its start no longer replaces the installed version

A downloaded version is started once before it replaces the installed one. Most crashes passed that check. A tool without `version_args` only had to answer, and a crash is an answer too. With `version_args`, a crash report that printed the version somewhere, such as in a path, was enough. Now the installed version is asked the same: if it answers without an error and the new one ends with one, the update is refused and the installed version stays. A tool that says it does not know the argument is still accepted.

Steps:

1. Change nothing. If an update keeps failing with `the installed version ends it without an error` and you know that the new version works, set `version_args` on the tool to a command that prints its version. If it has none, remove the tool and add it again: a first installation is compared with nothing.

## The engine names a language server that cannot serve

An overlay entry can say how its language server is started, in `lsp_command`. The engine then asks the server to initialize, once after a start and again after it, or a tool it needs, was installed anew. If the server cannot serve, `ToolInfo.ServerError` and `server_error` on the row say why, as [Configuration](configuration.md#config-fields) describes. A tool that only answers `--version` looked healthy before.

- A pinned entry of a tool your overlay holds at a version is now offered that version, and updating that one tool goes there. Before, both named the newest release.
- For a held tool, the inventory shows the overlay's `description`.

Steps:

1. Add `lsp_command` beside `lsp` to each language server in your overlay, such as `["typescript-language-server", "--stdio"]` or `["gopls"]`. Start your app once and look for `an installed language server cannot serve` in its log.
2. If your app shows tools to a person, show `server_error` beside the tool, to those who may see `last_error`: it holds the server's own words.

## A misspelled word in tools.json is named in the log

The engine passes over a word it does not know in a hand-edited `tools.json`, as before. Its log now names the place, once for each edit: `tools.json holds a word the engine does not know, which it passes over`.

Steps:

1. Change nothing. If the line appears, look at that place in the file: a misspelled `pin`, for example, does not pin. Only the first such word is named. If the engine wrote the file in the meantime, the word is gone from it already.

## A registry's answer without a version is the registry's fault

When npm, PyPI or crates.io answers for a package it knows and names no version, or the release list of Node.js or Go names none, `POST {prefix}` now answers `502 tool_upstream_failed`, and the error matches `ErrUpstream`. It used to answer `400 bad_request`, which blames the caller. A package the registry does not know stays `400`.

Steps:

1. If your app shows a different text for the two codes, change nothing. If it treats `400` from this route as a typing mistake, it is right more often now.

## An app can hold a tool at a version

`version` on an overlay entry now holds the tool there, for every source but `manual` and `apt:`. An install without a version takes it, as before, and every update goes to it too, even when the installed version is newer. An overlay patch without a `source` may carry it as well. A user who wants another version sets it with `pin` on their own entry.

`typescript-language-server` needs this. It cannot work with TypeScript 7, which has not shipped `lib/tsserver.js` since July 2026, and it ends at its start with `Could not find a valid TypeScript installation`.

Steps:

1. If your overlay has a `typescript` entry for `typescript-language-server`, add `"version": "6.0.3"` to it. Existing installations move to it at their next update. The `tsc` command outside a project is then version 6 too, so say it in your release note.
2. If an overlay entry of yours that is neither `manual` nor `apt:` has a `version` already, check that you want the tool held there, at one exact version. A word such as `latest`, or a short `6`, is installed once and then never updated.
3. Check each `version` in your overlays, `manual` entries included, and in a catalog you compile yourself. One that no source would take, such as `^6` or `21 LTS`, is now a mistake: it leaves the whole overlay file out, and a baked catalog reads as empty.

## Each overlay file counts by itself, and a misspelled word in one is an error

One bad file in `Config.CatalogOverlays` no longer turns off the others. The engine leaves that file out, logs an error with its name and the mistake, and starts or refreshes with the rest. Before, one bad file turned off all of them at a start and refused every refresh.

- A word the overlay format does not know is now a mistake, where it was ignored. `_comment` stays free text, at the top of the file and in an entry, and `upstream` in an entry stays free for a program that raises versions, such as Renovate.
- `null`, or a file without `entries`, is a mistake too.
- `ApplyOverlay` leaves the catalog as it was when it returns an error.
- An overlay may have 16 MiB everywhere. Before, a file over 8 MiB was read and then refused.
- A write to `tools.json` or the state file that the engine could not read again, such as one over 8 MiB, is refused.

Steps:

1. Start your app once with the new version and read its log for `a catalog overlay was left out`. The files that marotte and web-terminal-kiro ship have no such word.
2. If your app watches the log for `catalog overlays not applied`, watch for the new line.

## npm tools install without their packages' scripts

An `npm:` tool now installs with `--ignore-scripts`. Before, npm ran the install scripts of the tool and of every package below it, with the rights of your server. `allow_scripts` on an entry turns them on for that tool, as [Install scripts of npm packages](security-model.md#install-scripts-of-npm-packages) describes. A tool that is installed already stays as it is until its next install or update.

Of the 35 npm tools in the published catalog, eight have such a script and one, `amp`, does not work without it.

Steps:

1. If your app shows tools to a person, show `skipped_scripts` beside the tool and offer a switch for `allow_scripts`, which `PATCH {prefix}/{name}` takes.
2. If your users have `amp` or an npm tool of their own that downloads its program while it installs, tell them to set `allow_scripts` on it before its next update.
3. To go back to an older version of your app, first remove every `allow_scripts` from `tools.json` and `tools-state.json`, and every `skipped_scripts` from `tools-state.json`. An older engine refuses a state file with either word and then shows no tools.

## The engine uses folders that others can write to, and warns

`New` no longer refuses a `ConfigDir` or `ToolsDir` another account can write to. It starts and logs one warning that names the account, as [The two folders](configuration.md#the-two-folders) describes. `Config.VerifyRootIntegrity` and `Config.TrustedUIDs` are gone.

- What is left of the root check always runs. It refuses a managed directory that is no directory, that cannot be inspected or that leads out of `ToolsDir`. `ConfigDir` and `ToolsDir` may be symlinks, and so may `bin`, `opt`, `npm` and `python` to a place inside `ToolsDir`.
- An install no longer fails on a filesystem that keeps its own permissions, such as a network share, unless the file it installed cannot be run there.
- A `RootIntegrityFinding.Reason` reads `leads outside the tools folder`, where it read `resolves outside the tool tree`. No reason speaks of custody any more.

Steps:

1. Delete the two fields from your `toolbelt.Config`, and the setting your app offered for the trusted accounts.
2. If your app starts without tools when the error matches `ErrRootIntegrity`, keep that code. If its message tells the operator to change an owner, a permission or your setting, drop that advice, since none of them is a cause any more.
3. If your app must refuse a folder another account can write to, create both folders, then ask `filesafe.Trust.CheckCustody` about each before `New`.
4. If your app changes the permissions of these folders at its start so that the check passes, delete that. It can take away a right the operator gave on purpose.

## pin uses a folder that others can write to, and warns

pin no longer refuses an installation folder another account can write to. It installs and runs the program there and logs one warning that names the account, as [Who else can write to the folder](pin.md#who-else-can-write-to-the-folder) describes. `Config.TrustedUIDs`, `Config.Untrusted` and `ParseIdentities` are gone.

- No error of a `Manager` matches `filesafe.ErrNoCustody` any more.
- A link directory another account can write gets its link.
- A directory below `<Name>-versions` that is no complete version is removed only when it is what an interrupted removal leaves, as [Versions on disk](pin.md#versions-on-disk) describes. Any other is kept, and moved aside when it has the pinned version's name.
- `Untrusted`, which reinstalled the program at every start, has no replacement.

Steps:

1. Delete the two fields from your `pin.Config`, and the call to `ParseIdentities`.
2. If your app must refuse such a folder, create it, then ask `filesafe.Trust.CheckCustody` before `New` and before each `Ensure` and `Rescan`. pin itself used to ask more often: again after the download, and for each version directory and link directory it used.
3. If your app changes the folder's permissions at its start so that pin accepts it, delete that. It can take away a right the operator gave on purpose.

## An installer sees a list of variables, not all of them

A package manager, a `manual` script, an install check and apt now see a fixed list of your server's environment variables, as [Processes the engine starts](security-model.md#processes-the-engine-starts) names them. Before, they saw all of them, your server's tokens included. apt sees a shorter list, and nothing you name.

Steps:

1. If a registry you use or a `manual` script reads another variable, name it in `Config.InstallerEnv`.
2. If your app sets a variable only so that an installer finds its folder, such as one for a package manager the list does not know, name it there too.
3. Install each tool your app marks essential once with the new version, on an empty volume.

## The REST handler refuses a write from another site

`httpapi.Handler` and the handlers of `httpapi.Routes` now refuse a write that a page of another site sends, with `403 cross_origin_refused`. Requests from your own page and from programs pass, as [Mounting it](http-api.md#mounting-it) describes. Each write in `Routes` lists the code.

Steps:

1. If your app already checks the origin of every write in front of these routes, pass `httpapi.WithOwnOriginCheck()`, so that one check decides.
2. If your app shows error codes, `cross_origin_refused` is httpserver's, with its own remediation. A catalog built from httpserver's `CodeSpecs` has it already.

## ReplaceManifest compares a digest

`Engine.ReplaceManifest` now takes the SHA-256 of the file the caller read, `*[sha256.Size]byte`, where it took a function. The engine compares the digest under its lock, so none of your code runs there. If a regular `tools.json` has another digest, the call writes nothing and returns a `*StaleManifestError` that matches `ErrManifestStale` and holds the bytes on disk in `Current`. An absent or non-regular path is not compared and goes on to the write, as before.

Steps:

1. Where you passed a function that compares a digest, pass the digest: `sum := sha256.Sum256(read)`, then `e.ReplaceManifest(content, &sum)`.
2. Where you passed `nil`, change nothing.
3. Where your function returned an error of its own, build it from the `*StaleManifestError` you get with `errors.As`.

## SearchWithCounts returns an error

`Engine.SearchWithCounts` now returns `(SearchCounts, error)`. A search made once `Shutdown` has begun returns an error matching `ErrShuttingDown` and an empty result, and it reads nothing. That is its only error. A search already running when `Shutdown` begins returns its result, and `Shutdown` waits for it. A search request that reaches the engine once it is shutting down gets `503 tool_shutting_down` with `Retry-After: 30` from `GET {prefix}/search`, as `GET {prefix}` answers.

Steps:

1. Change each `sc := e.SearchWithCounts(q)` to `sc, err := e.SearchWithCounts(q)`. When `errors.Is(err, toolbelt.ErrShuttingDown)`, the engine is stopping: drop the search, as you drop an `Inventory` that returns it.
2. In an `OnJobChanged` callback that searches, check the error the same way: a search made while `Shutdown` delivers the changes of the jobs it cancels returns it.
3. In an HTTP client of the search route, read `503 tool_shutting_down` as you read the one from `GET {prefix}`, and retry no sooner than its `Retry-After`.

## Each root is judged by its cleaned path

`VerifyRootIntegrity` now judges `ConfigDir` and `ToolsDir` by their paths once cleaned. When `ConfigDir` cleans to the same path as `ToolsDir`, such as `/data/tools` and `/data/tools/`, the check judges that directory once and names its finding `ToolsDir`. It used to report the directory twice with the same reason, once for each setting. Two different paths that reach one directory, such as one through a symlinked parent, are still judged apart.

A root that ends in `/` or `/.` is now refused when it is a symlink. Such an ending used to make the check judge the directory the link points to.

Steps:

1. If your code removes a repeated finding when `ConfigDir` and `ToolsDir` clean to the same path, delete that code, and match the one finding named `ToolsDir`.
2. With `VerifyRootIntegrity` set, if a root you pass ends in `/` or `/.` and is a symlink, point the setting at the real directory. `New` now refuses it, as it already refused the same path without that ending.

## Errors name no absolute path

The engine's errors, install-check reasons and job messages no longer name a file by its absolute path. They name the step that failed and the file by its path relative to `ToolsDir`, `ConfigDir` or the pin root, then the operating system's reason. The engine installs, refuses and removes the same things as before.

- An install step that fails on a file reads as the step, such as `create the download directory: no space left on device`, `publish jq 1.8.1: not a directory` or `create opt/jq: permission denied`. These texts used to quote the system call and its absolute path, such as `rename /data/tools/opt/jq/.1.8.1.staging /data/tools/opt/jq/1.8.1: not a directory`. The steps are these:
  - downloading: `create the download directory`, `create the download file`, `write artifact`, `open the download`, `inspect the download`, `open the extraction directory`.
  - managed directories: `create <dir>`, `create the parent of <dir>`, `inspect <dir>`, `clear <dir>`.
  - publishing a version: `clear the backup of <tool> <version>`, `move the installed <tool> <version> aside`, `publish <tool> <version>`, `restore the previous version directory`.
  - flushing to disk: `walk the tree`, `open the file to sync it`, `fsync`, `resolve the directory` and `sync the directory`. They follow `flush staged install of <tool> <version>:`, `commit install of <tool> <version>:` or `commit bin link <name>:`. A flush that is not durable reads `commit not durable: fsync failed` with no directory.
  - removing: `remove bin/<name>`, `remove opt/<tool>`.
- A command that fails to start reads `<command> failed: start: <reason>`. It used to quote `fork/exec` and the program's absolute path, and so did an install check that could not start its binary.
- An install check names its binary by its `bin/` entry. Its reasons read `cannot resolve bin/jq: <reason>`, `cannot stat the file bin/jq resolves to: <reason>`, `bin/jq does not resolve to an executable file`, `probe target bin/jq unusable: <reason>` and `cannot execute bin/jq: start: <reason>`. A `pip:` tool's interpreter check reads `venv interpreter python/tools/<venv>/bin/python is missing`, `venv interpreter home named in python/tools/<venv>/pyvenv.cfg is missing` or `venv interpreter is outside python/interpreters`. An npm package check reads `the package.json of <package> cannot be read: <reason>`. Each reaches `last_error` when it fails an install.
- `New` refuses a config directory it cannot write with `ConfigDir is not writable (<phase> failed): <reason>`, and a probe that cannot start with `probe ConfigDir: <reason>`. The first used to name the directory. A catalog, cache or overlay path that cannot be made absolute reads `resolve the path: <reason>`.
- A process group the engine cannot prove ended names its processes by their numbers, such as `read the stat of process 1234: permission denied`.
- A `tools-state.json` whose recorded bin name is not one path component is refused naming the field and index, such as `tools[*].pm_bins[1] is not one path component`. It read `a recorded bin name is not one path component`. The uninstall check names it the same way, as `recorded bins[1] of jq is not named by one path component`, where it read `recorded bin 1 of jq`.
- The job output lines `could not prune <tool>/<version>: <reason>` and `could not remove <tool>'s old command <name>: <reason>` give the reason alone.
- `RootIntegrityFinding.Path` names `ConfigDir` and `ToolsDir` by those words and a directory beneath `ToolsDir` by its path relative to it, such as `npm/lib`. It used to hold the absolute path. The findings are sorted by these names, and the error's text names each finding the same way.
- A failure on a file under an error your code reads from `Job.Err`, `EnsureInstalled`, `ReplaceManifest`, `WriteManifest`, `SyncManifest` or a `pin` method still matches its errno and its sentinels with `errors.Is`. `errors.As` still finds the `syscall.Errno` of the failure the text names, when it has one, but no longer a `*fs.PathError`, an `*os.LinkError`, an `*os.SyscallError` or a filesafe refusal of a name. `filesafe.FailedName` finds no name. Such a refusal, such as `filesafe: target is a symlink`, keeps its own text. An install check's reason reaches the error as text, as before.

Steps:

1. If your code, a test or an alert matches one of these errors by its text, match the new text instead, since the start of a text can change too, such as `rename` to `publish`. A match on its errno or its sentinel with `errors.Is` still holds.
2. If your code read a path through `errors.As` or `filesafe.FailedName` on an error from the engine or `pin`, use the path you passed, or the relative name in the text.
3. If your code reads `RootIntegrityFinding.Path`, join a relative one to your `ToolsDir` to get the directory, and read `ConfigDir` and `ToolsDir` as your own settings.
4. A `last_error` that an earlier version stored can still name an absolute path until the tool's next install job clears or replaces it. Run an install of that tool, and check that the old text is gone. An install that finds the tool already installed clears it too.

## A forge list that cannot say where it goes on fails the read

The module now takes `github.com/cplieger/forgeapi/v3` `v3.0.0-dev.94`. A forge list whose answer cannot say where the list goes on now fails that read as an upstream failure, matching `ErrUpstream`, where forgeapi used to end the list quietly. One example is a GitLab release list whose paging headers are missing or disagree. A version check or an install that reads such a list fails, and a later run reads the list again.

Steps:

1. Expect a version check or a `release:` install to fail, rather than settle on a short list, when a forge or a proxy in front of it drops the list's paging headers.

## The module builds for Linux only

The `pin` package's files no longer carry a `//go:build linux` constraint, which left out every one of them in a build for another system. Every package of the module is built and tested for Linux only. The API on Linux is unchanged.

Steps:

1. Build your app for Linux amd64 or arm64.

## Errors name a refused value by where it failed

An error that refuses a value from the catalog, a registry, a release, an archive or a caller no longer quotes the value. It names the field or the position the value failed at. The engine refuses and accepts the same values as before, except that `AquaPackage.ResolveSpec` now refuses a version outside the release tag grammar first.

- A definition field the engine does not implement is named by its path, with the override that set it, such as `aqua: version_overrides[0].checksum.algorithm is not supported`. That covers `type`, `format` and the checksum's `type`, `algorithm` and `file_format`. Before, the error quoted the value, as in `aqua: format "dmg" is not supported` and `aqua: unsupported checksum algorithm "crc32"`. The reasons `toolcatalog` writes for unavailable entries change the same way.
- `AquaPackage.ResolveSpec` refuses a version outside the release tag grammar with `aqua: version is not a release tag, ...`, where a refusal could quote the version. Pass it the upstream tag, with any version prefix. `AquaPackage.Verify` refuses an architecture other than amd64 or arm64 as `aqua: goarches[0] is not amd64 or arm64`. `Engine.Wait` returns `ErrUnknownJob` alone, without the id.
- An install whose artifact format or checksum algorithm the engine cannot handle reads `unsupported archive format` or `checksum.algorithm is not supported`. A declared path that is absolute or leaves the install tree reads `absolute path not allowed` or `path escapes install dir`. None quotes the value.
- A declared file is always named by its index in the definition's `files`, such as `declared file files[0] missing after extract: no such file or directory`. A file whose path came from the artifact's name was already named that way. Any other was named by its path from the definition, and the cause could quote a server path. The cause now follows with every operating-system error reduced to its reason. A declared name that is not one path component reads `declared file files[0] is not named by one path component`. When `bin/<name>` belongs to something else, the error reads `declared file files[0] could not be linked: bin/<name> is not a link into this engine's opt, npm or python tree; move it away first`.
- An archive refusal names the entry by its number in the archive, such as `unpack: entry 12: the name leaves the destination`. Before, it named the entry, its parent or its link target. A failure to write a single-file artifact reads `unpack: the file: ...`. A pin install that fails to unpack its archive carries the same texts. The check of the whole unpacked tree names no entry and reads one of these:
  - `unpack: a symlink in the unpacked tree has a target that is not a canonical relative path inside the destination`
  - `unpack: a symlink in the unpacked tree does not resolve inside the destination`
- A recorded bin name that is not one path component reads `recorded bin 1 of <tool> is not named by one path component`. A version that does not encode as one path component reads `refusing to install <tool>: the version does not encode as one path component`.
- A release that offers no asset for this system counts the files instead of listing their names. The release page lists them. The three texts are these:
  - `no installable asset among 5 files`
  - `every installable asset of the 5 files names another OS`
  - `no asset for linux/arm64 among the 3 candidates`

Steps:

1. If your code, a test or an alert matches one of these errors by the value it quoted, match the new text. A match on the start of the text, such as `aqua:` or `unpack:`, still holds.
2. If you call `AquaPackage.ResolveSpec` with a version you did not check, expect the version refusal.

## A tool name refusal says how to fix the name

A refused tool name now gets the full rule, and most refusals add what to do with an npm scope. The refused name is still never quoted, and no name accepted before is refused.

- The rule reads `one path segment of 1 to 80 ASCII letters, digits or '.', '-', '_', '+', '@', and not '.' or '..'`. It used to say `at most 80 letters`.
- A name that defines a tool adds `(keep an npm scope in the source, as in npm:@scope/name)`. That is a `tools.json` key, an `Add` name, and the key or `name` of a catalog or overlay entry that carries a `source`.
- A name that refers to a tool adds `(name the tool by its key, not by its npm package)`. That is an `Update` name, a name in an entry's `requires`, a catalog backend provider and a name in `Refresh.Require` or `toolcatalog verify`.
- The key or `name` of an entry with no `source`, such as an unavailable entry or a display patch, a name in an entry's `aliases` and a `System` binary name get the rule alone.
- `Add` used to say only `invalid tool name`. It now reads `invalid tool name: a name must be` and then the rule, and `POST {prefix}` answers `400 bad_request` with that text. A `requires`, `aliases` or required name used to carry no rule.

Steps:

1. If your code or a test matches a tool name refusal by its whole text, by the old rule such as `at most 80 letters`, or by its end, match the new text. A match on `invalid tool name` or `is not a valid tool name` still holds where that text appeared before.

## File writes log on the configured logger

The lines filesafe logs while toolbelt writes its own files, whose messages start with `filesafe`, now go to the logger you configured.

- The engine's writes of `tools.json`, the state file and the catalog cache, and its check that the config directory is writable, log to `Config.Logger`. In pin, the write of its state record and the sweep of stale temps beside it log to `pin.Config.Logger`. They logged to `slog.Default()` whatever the logger held.
- With a nil logger, these lines and the lines of pin's archive download checks go to `slog.Default()` as it was when `New` ran, like every other line of the engine or pin. Before, they went to the default at the time of the write or the download. `WriteManifest` has no logger and logs to `slog.Default()` as it is when called.

Steps:

1. With a logger set, read the `filesafe` lines from that logger. Update a log query or an alert that read them from `slog.Default()`.

## Release sources take GitLab subgroups

A `release:` source names the repository's full path on its forge, and a release read at a moved repository's new home downloads from there.

- `release:gitlab/<group path>/<project>` accepts a project in a subgroup, such as `release:gitlab/group/subgroup/project`. A `release:github/` source still names an owner and a repository.
- When a release is read at the new home a move names, the engine builds the download URLs of its asset and its checksum file from that home. Before, they named the old path.
- A GitLab release link whose name is not one file name, such as `bin/tool`, is no longer an asset the engine can choose.
- Every release source refused for its path now reads `release source must be release:github/<owner>/<repo> or release:gitlab/<group path>/<project>, each part letters, digits, '.', '-' or '_'`. Before, a refused source read one of three other texts. A source that names another host reads `unknown release host, want github or gitlab`, whatever its path, where one with more or fewer than three parts read the old shape text.
- An engine before this change refuses a whole catalog that holds a GitLab subgroup source, and keeps its last good catalog. A catalog compiled by this version holds one when the backend it picks for an entry is a GitLab project in a subgroup.

Steps:

1. If your code matches the refusal text of a `release:` source, match the new text.
2. Update the engine before it reads a catalog that holds a GitLab subgroup source.

## pin keeps a version directory it could not prove incomplete

A start no longer removes a version directory on a read it cannot vouch for, and no longer keeps former links that no directory protects.

- A version directory that is gone, or replaced at its name, while pin reads it is no longer removed as an interrupted install. For that operation it counts as one pin could not inspect, so it is neither activated, replaced nor removed, and the next operation reads it again. A versions directory that is gone at its listing is an error too, where it read as empty.
- When that directory is the pinned version's, including one pin has just installed, `Ensure` returns that failure and installs nothing over it, while a usable older version serves. `errors.Is` matches the system's error, such as `fs.ErrNotExist`.
- After an install, `Ensure` succeeds only when the version it installed is the one selected next. Otherwise it returns the pin's inspection failure, or an error saying the pin was not selected, and a usable older version serves when the selection finds one.
- An incomplete version directory another account can write is kept, because that account could have removed its `.complete` file. pin warns at each start, with the custody check's reason. When it is the pinned version's directory, an install still replaces it.
- When `LinkDir` does not exist and cannot be created, the links pin published in `FormerLinkDirs` are now removed, each former directory checked on its own. Before, they were kept with a warning. A `LinkDir` that exists and is refused, or that cannot be examined, still keeps them.
- `New` refuses a `LinkDir` or a `FormerLinkDirs` entry inside `<Name>-versions`. Before, the next start removed such a directory and its link as an incomplete version.

Steps:

1. Move a `LinkDir` or `FormerLinkDirs` entry that lies in `<Name>-versions` out of it, including one that reaches it through a symlink.
2. When a warning says pin is not removing an incomplete version directory that is not provably private, the operator removes that directory, or removes the other account's access so that the next start removes it.

## The module requires httpclient v2.0.0-dev.24

The module now requires httpclient/v2 `v2.0.0-dev.24` and forgeapi `v3.0.0-dev.92`. Minimal version selection raises an app that pins anything older to these versions. Code that only calls toolbelt changes nothing.

Steps:

1. If your app calls httpclient itself, follow httpclient's migrating section "Each failed attempt is read once, and every answer comes from that read".
2. In that code, use `errors.As` instead of a type assertion on a `LogSafeError` result or a `GetBytes` status error.
3. Use `errors.Is` instead of `==` on a reduced error.

## The GitHub and GitLab reads go through forgeapi

The engine's GitHub and GitLab API reads, a release source's latest release and asset listing and an aqua package's latest release or tag, now go through [forgeapi](https://github.com/cplieger/forgeapi) clients. Its own GitHub token transport and rate-limit gate are gone.

- `Config.GitHubToken` is removed. `Config.GitHub` and `Config.GitLab` take a `ForgeReader`, the four reads `LatestRelease`, `ListTags`, `ListReleases` and `ReleaseByTag`, which `*forgeapi.Client` satisfies. The engine never asserts a reader to another type. Every lookup calls the reader, and the engine keeps only the latest version it resolved, for `Inventory`, so an adapter may send each read through whichever client is current.
- A nil `Config.GitHub` or `Config.GitLab` makes the engine open one anonymous forgeapi client for github.com or gitlab.com on its first read and keep it. An open that fails fails that read only.
- `GitHubRateLimitError`, `ErrGitHubRateLimited`, `GitHubRateLimit` and `ErrorCodeGitHubRateLimited` are removed. `ForgeRateLimitOf(err) (ForgeRateLimit, bool)` reads the first `*forgeapi.Error` on the error's tree that is a rate limit, `KindRateLimited` or `CodeReserveHeld`, found as `errors.As` walks it, so a wrapping layer in an adapter changes nothing.
- The wire code `github_rate_limited` is now `forge_rate_limited`, which Go names `ErrorCodeForgeRateLimited`. `rate_limit`, on a failed job and on the `503`, is a `ForgeRateLimit` with `family`, `reset_at` in Unix milliseconds, `authenticated` and `secondary`. `family` is `github` or `gitlab`. `limit` is gone, since forgeapi's error carries no quota figure. A GitLab limit now gets the code, where it was an upstream failure.
- In Go, `Job.RateLimit` is now a `*ForgeRateLimit` and `httpapi.RateLimitDetail.RateLimit` a `ForgeRateLimit`.
- `authenticated` is false when the client that read sends no credential, forgeapi's `Error.Anonymous`, including an adapter's read through an anonymous client of its own. `reset_at` is an optional time to try again, set by [the field's rules](http-api.md#replies-and-refusals).
- forgeapi's holds replace the engine's gate. A GitHub secondary limit that names no wait is held a minute, doubled on each recurrence within the hour, up to an hour, where the gate held a minute each time. There is no one-minute floor. After a `429` that names nothing, or a reset the local clock has passed, the next read is sent.
- forgeapi also holds a read with no refusal behind it. It does so when the pool is spent, and when a client with a credential is down to the quota it saves for writes. After a request it sent went unanswered, it also holds a read that overlaps an attempt still in flight.
- Such a held read fails its job with `forge_rate_limited`, its client's `family` and `authenticated`, and `secondary` false. Its optional `reset_at` follows [the field's rules](http-api.md#replies-and-refusals), which give the pool's reset when the pool is spent and the reset is known.
- Through `Config.Proxy`, the engine's anonymous clients ask the proxy for a tunnel to `api.github.com:443` or `gitlab.com:443` by name, so the proxy resolves those two names. A proxy that needs a login cannot serve them. `Config.Proxy` is asked when that client opens, with `https://api.github.com:443/` or `https://gitlab.com:443/`, and again at the next read only when the open failed. A first read that overlaps another asks too, and both get the one client kept.
- A failure of the function, an empty URL or a URL with a login fails that read with a fixed reason. A URL forgeapi refuses fails it with forgeapi's own reason. Neither dials direct. Every other fetch keeps the checked-address tunnel and asks `Config.Proxy` per connection. `Config.Proxy` never reaches a reader your app passes, whose own connection decides its proxy.
- On an error the engine returned for a failed read, `ForgeRateLimitOf` gives the limit the engine read when the read failed, or none, and reads nothing under that error again. `errors.Unwrap` of a rate-limited read's error now gives your reader's error, where it gave a wrapper with the same text. Read the limit with `ForgeRateLimitOf`.
- A read's failure is classed by forgeapi's own word, by [the REST handler's rules](http-api.md#replies-and-refusals). `ErrUpstream` (`502 tool_upstream_failed`) marks a failure forgeapi calls retryable, and a timeout. It also marks a 2xx forgeapi could not decode (`validation`), and an answer that named another resource or carried paging data forgeapi refuses (`answer_mismatch`). `ErrUpstreamRefused` (`502 tool_upstream_refused`) marks a 5xx forgeapi does not call retryable. Any other failure carries neither and answers `400 bad_request`, apart from a rate limit's `503 forge_rate_limited`.
- The code, a job's `error_code` and its log line are the engine's class of the read. A toolbelt error your reader's own error holds, such as `ErrUpstream`, does not change them. `errors.Is` and `errors.As` still find it there, but the log line's `reason` no longer reads an operating system reason from it. The 2xx and `answer_mismatch` rules cover the forge's answers only, so a refusal from your client's credential source keeps forgeapi's `Retryable`.
- A 2xx answer over forgeapi's 8 MiB bound stays `400`, and an oversized 5xx is `502 tool_upstream_refused`. The engine's own bound on these reads was 4 MiB.
- The error's text names the forge and a `*forgeapi.Error`'s own text, such as `GitHub read: LatestRelease (status 404): ...`, where forgeapi redacts every secret the exchange carried. An adapter that builds a `*forgeapi.Error` of its own owns the text it puts in it. Any other error your reader returns reads as `GitHub read failed`, or as `timed out` when it is `context.DeadlineExceeded`, and `errors.As` still reaches it.
- A read that fails once its own context ended reads as `canceled` or `timed out`, whatever error your reader returned, with only the context's error under it. An error whose first `*forgeapi.Error`, as `errors.As` finds it, is nil, or that holds a nil `*forgeapi.Error` anywhere, reads as `failed` with nothing under it, and a move it names is not followed. The engine reads your reader's error once, when the read fails. An `As` method in it that answers by its target, or differently on a later call, answers your own `errors.As` as Go makes it.
- A repository that moved is read once more at the new home the forge names, while the read's context is live, with a warning naming both. The move is the one a list page names, or the one a `repo_ref_stale` error of any read names, a list's included. A context that ends while the warning is logged sends no read to the new home. The engine followed GitHub's redirect before. Another move, a move to another forge, or a new home the forge's path rules refuse fails the read.
- A tag or release list is read page by page, up to the engine's 20 pages of 100. The engine reads on past your client's own page budget, as long as that budget admits a page. The lookup fails when the forge does not end the list within 20 pages, or names no new page to continue from, such as a page the engine already read.
- The lookup also fails for a client whose budget admits no page, and for a page the forge marks as leaving rows out. One such page is GitHub withholding an organization's rows under single sign-on, whose remedy is authorizing the credential for it. The error names why.
- A GitHub client's first API request also reads `GET /versions`, and forgeapi repeats that probe on a later request only while it has not settled, such as after a throttled or cancelled attempt. A catalog refresh from an `api.github.com` URL no longer carries a token, and its rate limit is a plain HTTP failure.

Steps:

1. Replace `Config.GitHubToken`. Pass a `*forgeapi.Client` opened with your token, for example through `forgeapi.NewStaticSource`, or an adapter that routes each read through your current connection's client, as `Config.GitHub`. Leave it nil to read anonymously. Do the same for `Config.GitLab` to raise GitLab's limit.
2. Match `forge_rate_limited` (`toolbelt.ErrorCodeForgeRateLimited`) where you matched `github_rate_limited`, and read `rate_limit` as a `ForgeRateLimit`. Drop `limit`, and read `family` where you word the limit by forge. In Go, call `toolbelt.ForgeRateLimitOf(err)` where you used `errors.As` with `*GitHubRateLimitError` or `errors.Is` with `ErrGitHubRateLimited`.
3. A reporter that assumes the gate's one-minute floor, or drops a copy of the last refusal, logs one more line whenever a hold's end differs from the refusal's `reset_at`.
4. An operator whose proxy needs a login, or admits only checked addresses, passes a client of their own for the GitHub and GitLab reads.

## pin checks its link directories and keeps its state record in the versions directory

pin now reads or changes its link directories only once the custody check passed them, and keeps its state record out of `Root` itself.

- Before it reads or changes anything in `LinkDir` or a directory in `FormerLinkDirs`, pin checks that directory and every directory above it as it checks the versions directory. The link directory itself must not be writable by another account, even when it is sticky, and a directory above it only when it is sticky. A refused directory gets no link published and none removed, and a warning names it. Readiness is unaffected. Before, the links were published and removed in whatever directory under `Root` the name reached at each step.
- A missing `LinkDir` is created inside `Root` only, one directory at a time from the nearest existing directory above it, once that passes the check. A name planted on the way is refused, never followed. The links are then staged, renamed and removed through the checked directory itself, never through its name again.
- A directory in `<Root>/<Name>-versions` whose name is not a valid version, such as one holding `:`, is never a version, so it is not probed, activated or removed. A `.stage-` directory stays pin's own staging tree, removed at the next start. Before, such a directory's binary was probed with the directory on `PATH`.
- The state record moved from `<Root>/<Name>-state.json` to `<Root>/<Name>-versions/.state.json`, and the sweep of its stale temps, `.atomicfile-<digits>.tmp` files older than an hour, runs there. A failure to write it warns with the path `<Name>-versions/.state.json`. pin never read the record back, so nothing else depends on where it is.
- pin no longer writes the state record, or sweeps temps, directly in `Root`. An existing `<Root>/<Name>-state.json`, and a temp of that shape left in `Root`, stay where they are and are never updated again. pin no longer creates `Root` to write the record either. When the versions directory is gone at that point, the record is not written and pin warns.
- `New` refuses a `Root` or a `Name` that contains `:`, the PATH list separator, because the version directory built from them leads the `PATH` of every command pin runs.

Steps:

1. An operator deletes `<Root>/<Name>-state.json`, and any `.atomicfile-<digits>.tmp` file pin left in `Root`.
2. The operator reads the record at `<Root>/<Name>-versions/.state.json` from now on.
3. When a warning says the link dir, or a former link dir, could not be created, judged or opened, the operator reads its reason. A reason that starts with `filesafe: not under this process's exclusive control` is the custody check's and names the depth of what it refused. Fix what it names:
   - For `is owned by uid`, give the directory or symlink to root or the server's user. When that user is already as privileged as the server, declare it in `TrustedUIDs` instead.
   - For `can be modified by` or `is writable by`, remove that grant, even on a sticky link directory, or declare the user as above.
   - For `take its ownership or rewrite that list`, remove that entry from the sticky directory's access-control list.
   - For `could not be judged`, fix the access-control list, which pin could not read or decode.
   - Any other reason, the check's or the system's, is about the path itself, such as a component that is not a directory or a symlink that leaves `Root`. Fix the path.
4. A link directory other accounts could write before may hold entries they planted. Check its entries before running anything from it in a shell.
5. Move a `Root` that contains `:`. `Name` is also the binary's file name in the archive, so a release whose binary name contains `:` cannot be pinned.
6. A directory in the versions directory whose name is not a valid version, other than a `.stage-` directory, stays as it is, and pin never uses it. Remove it, or move it out of the versions directory to keep it. Renaming it in place does not make it usable, since its `.complete` file names the old name, and the next start removes it as incomplete.

## A staged pin binary runs only from the checked version directory

pin now runs nothing it staged before checking the directory it runs it from, and a first start checks the versions directory itself before anything else.

- An install moves the binary out of the unpacked archive into the new version directory before it runs it. That directory, and every directory above it, must pass the custody check first, and the binary must then be private to the process, or the install is refused. The probe and the `Required` assertions then run the binary there, with `PATH` led by that directory, which holds only the binary. Before, they ran it in the unpacked archive, beside the archive's other files.
- The install checks the versions directory again after the download, before it creates the staging tree. A staged version directory that fails the check refuses the install with `refusing to run the staged artifact, because the staged version directory fails the custody check: ...`, and a usable older version keeps serving. When the versions directory itself fails at either point, the operation ends at that refusal, as when the install's own check finds it.
- A first start creates `<Root>/<Name>-versions` at the start of `Ensure` or `Rescan`, once the nearest existing directory above it passes the check. It then checks the new directory itself before it lists, removes or writes anything. Before, `Ensure` created it at the install and `Rescan` not at all.
- It creates each missing directory itself, one at a time from that checked directory, so a name another account plants on the way is refused, never followed. The directories it creates stay when the new directory then fails the check. When the directory cannot be created, the operation ends with `creating the installation root: ...`, and no state file is written.
- A version directory whose binary is not in the listing the custody check reads, although the scan found it, is an inspection failure. It is kept and its binary is not run.
- A probe whose command never started, because the system refused to start it or its time limit passed first, is an inspection failure. The directory is kept, and when it is the pinned version, it is not installed again. `ENOEXEC`, the system's verdict that the file is not an executable, counts as a failed probe. A probe that started and failed, with a system error included, is a failed probe. Before, an expired time limit read as a failed probe, and any system error as a start failure.
- A probe or assertion that exits non-zero returns an `*exec.ExitError` whose `Stderr` is empty, because pin discards the binary's standard error, which can hold paths or secrets. Before, `Stderr` held its first and last bytes.

Steps:

1. Make each `Required` assertion and the probe rely only on the binary and the system, never on another file of the archive. Such an assertion now refuses the install. Before, it passed the staged check and then failed against the installed binary, which withheld readiness.
2. An operator told that the staged version directory fails the custody check reads the depth and the reason the error names.
3. When it names a writer, the operator removes that writer's grant, such as an inheritable access-list entry on the versions directory for another account.
4. Then the operator retries the install.

## A pin operation ends at a custody refusal and leaves what it cannot inspect

pin now acts only on what it could inspect, and a custody refusal ends the operation that finds it.

- A refusal the install's own check finds, after `Ensure` had picked an older version to fall back on, ends the operation. That version is not activated and no assertion runs against it. `Ensure` returns the refusal and no version is active. Before, the older version was activated.
- A first start no longer creates `<Root>/<Name>-versions` when the check refuses a directory above it.
- A version directory pin cannot inspect is no longer removed as incomplete, installed over or pruned. That is one whose `.complete` file, binary or file list cannot be read for a reason other than absence, or whose binary the system refuses to start with an errno other than `ENOEXEC`. When it is the pinned version, `Ensure` installs nothing, a usable older version serves, and `Ensure` returns the failure.
- A versions directory that cannot be listed is no longer read as empty. When nothing is usable, `Ensure` and `Rescan` return the inspection failure, where they returned `ErrNoVersion` or installed the pin again.
- An entry at `.<Name>.newlink` in `LinkDir` that is not a link this manager published is no longer removed, and the convenience link is not published while it is there.

Steps:

1. Code that reads `errors.Is(err, ErrNoVersion)` as "nothing usable" reads `Ready` instead. The error can now be an inspection failure, which names no path and matches the system's error, such as `errors.Is(err, syscall.EIO)`.
2. An operator told that a version directory could not be inspected repairs the volume, such as its permissions or the disk. Such a directory is never removed by pin itself.
3. Then the operator runs `Rescan`, or `Ensure` when no usable version is left to serve, since `Rescan` installs nothing.
4. An operator who finds the convenience link missing and a `.<Name>.newlink` entry beside it removes that entry.

## A custody refusal's hint names no setting

A custody refusal that names a user, while `TrustedUIDs` is empty, ends with filesafe's own hint, `If that user is already privileged on this host, declare the user as trusted`, where toolbelt added `in TrustedUIDs`. The refusal comes from pin, in the errors of `Ensure`, `EnsureWithRetry` and `Rescan` and in `LastError`. It also comes from the engine's root integrity check, in `RootIntegrityFinding.Reason`. `TrustedUIDs` is a field your app exposes to its operators under its own name, such as an environment variable, so the name toolbelt gave was one they could not set.

Steps:

1. If your app shows a pin custody refusal and wants to name the setting, name your own.
2. The engine's `RootIntegrityFinding.Reason` and pin's `LastError` are display text. An app that names its setting there words its own hint beside them. On engine startup, decide with `errors.Is(err, toolbelt.ErrRootIntegrity)` and the `Findings` of the `*toolbelt.RootIntegrityError`.
3. Code that matched `in TrustedUIDs` at the end of a refusal no longer matches. Decide on a pin refusal with `errors.Is(err, filesafe.ErrNoCustody)`, never on the text.

## Custody refusals name a depth, not a path

The custody check is now the one in `github.com/cplieger/go/filesafe`, and its refusals name no path. They locate the refused directory or link by its depth, the number of directories below `/` down to it, so `/srv/tools/kiro-cli-versions` with no symlink above it is depth 3. `TrustedUIDs` keeps its meaning as filesafe's `Trust.UIDs`. The texts change as this table shows.

| Where | Before | After |
| --- | --- | --- |
| pin, the installation root (`Ensure`, `EnsureWithRetry` and `Rescan` errors, `LastError`) | `the installation root is not under this process's exclusive control: /srv/tools/kiro-cli-versions, mode 0707, can be modified by everyone` | `the installation root fails the custody check: filesafe: not under this process's exclusive control: the directory at depth 3, mode 0707, can be modified by everyone` |
| pin, an artifact the install will not publish | `this package will not publish an artifact it executes that it cannot prove is private: it is writable by gid 1000` | `this package will not publish an artifact it executes that it cannot prove is private: filesafe: not under this process's exclusive control: the entry is writable by gid 1000` |
| pin, a staged version directory the install will not publish | `the installation root is not under this process's exclusive control: refusing to publish the staged version directory, which selection would never activate, because the directory itself is writable by gid 1000` | `refusing to publish the staged version directory, which selection would never activate, because the directory itself fails the custody check: filesafe: not under this process's exclusive control: the entry is writable by gid 1000` |
| The engine's root integrity check (`RootIntegrityFinding.Reason`) | `is not under this process's exclusive control: /tools, mode 0775, can be modified by gid 1001` | `fails the custody check: filesafe: not under this process's exclusive control: the directory at depth 1, mode 0775, can be modified by gid 1001` |
| The hint after a refused user, while `TrustedUIDs` is empty | `If that user is already privileged on this host, declare it in TrustedUIDs` | `If that user is already privileged on this host, declare the user as trusted in TrustedUIDs` |

The root integrity check's other reasons name no path either: `cannot be inspected` and `cannot be resolved` carry the system's reason only, and a managed directory that leaves the tools tree reads `resolves outside the tool tree`, where it named the target. Its `REFUSING to start` log line carries the same reasons. pin's log lines for a version directory that selection or retention excludes carry the refusal's text as `reason`.

Steps:

1. Decide on a pin custody refusal with `errors.Is(err, filesafe.ErrNoCustody)`, never on its text. `errors.As` gives the `*filesafe.CustodyError` with its `Kind`, `Depth`, `ID`, `Mode` and `Principal`.
2. If you show the refused directory, treat the depth as a pointer, not a name. Walk your configured path as an absolute path, component by component, following each symlink as the check does. `namei -l <absolute path>` lists that walk. Use the depth to find the directory or link the walk reaches there.
3. Confirm that entry with the writer and mode the refusal names before you change it, since the error no longer names it.
4. A `LastError` that pin recorded before the upgrade stays in its state file until pin writes the record again, at the next `Ensure` or `Rescan` that may write it.

## An install's filesystem failure names no server path

A filesystem failure during a pin install, and the engine's failure to unpack an archive, now reads as the step and the system's reason. Before, its text could quote the server path the system's own error named.

- A full volume while pin downloads its archive reads `writing the archive file: no space left on device`, where it read `reading the archive body failed`.
- A failed sync of the staged binary reads `syncing <name>: input/output error`, where it read `syncing <name>: fsync /srv/tools/<Name>-versions/.stage-1/v/<name>: input/output error`.
- A staged binary pin refuses is named by its path under `Root`.
- A probe answer that is not a version, such as a warning ending in a path, now counts as no answer. That version directory is skipped and kept, as for an empty answer, where pin removed it as a replaced install.
- `errors.Is` still matches the system error, such as `syscall.ENOSPC`. `errors.As` no longer reaches an `*fs.PathError`, `*os.LinkError` or `*os.SyscallError` under these errors.
- At this change, the custody check's refusals still named the directory and the writer. [Custody refusals name a depth, not a path](#custody-refusals-name-a-depth-not-a-path) changed that later.

Steps:

1. Decide on one of these errors with `errors.Is` against the system error, such as `syscall.ENOSPC`, never on its text.
2. If your code reads a path out of one of these errors with `errors.As`, it finds none now. Take the path from your own configuration.
3. A `LastError` that pin recorded before the upgrade stays in its state file until pin writes the record again, at the next `Ensure` or `Rescan` that may write it.

## OnJobChanged runs outside the job-queue lock

The job queue now runs on the `admit` queue of `github.com/cplieger/go/scheduler/v3`. `Config.OnJobChanged` is called outside the job queue's lock, one call at a time, in the order the changes happened, on the goroutine of the engine call or the worker step that delivers them. A slow callback delays that call and every later change. [Jobs](how-it-works.md#jobs) states the callback's contract in full.

- The callback may log, keep state, and call `Inventory`, `Jobs`, `SearchWithCounts`, `CatalogInfo` and `CancelJob`. It must not start or wait for a job, and [Jobs](how-it-works.md#jobs) lists the calls that do. `ReplaceManifest` and `SyncManifest` are among them, since they queue a reconcile, and so are `Wait` and `Shutdown`.
- Each call carries the job as it stood at that change, and a read from the callback can already show a later state. The return of any call that starts a job, or of `Wait` or `EnsureInstalled`, no longer means the callback has seen that job's change.
- A callback can run while your code holds a lock of its own that it took around the engine call, so the callback must not take that lock.
- `Shutdown` returns nil only after every job change queued so far has reached the callback, so you may close your event sink once it returns nil.
- At `Shutdown`, the queued jobs end cancelled at once, before the running job ends. A job that `Add`, `Patch` or `Remove` queues once the queue has stopped ends cancelled, with no `queued` change before it.
- The first stop to reach a running job decides how it ends. A job cancelled by `CancelJob` or `Shutdown` while it runs ends `cancelled`, even when its install then finishes. A job past the 30-minute timeout ends `failed` with `timed out after 30m0s`, even when its install then finishes. Before, a job whose install still succeeded ended `done`.
- A queued reconcile no longer takes one of the 8 places of the job queue. A job that arrives while a reconcile is queued is refused with `ErrQueueFull` and `tool_queue_full` once 8 other jobs wait, where 7 did before.

Job IDs, `OnJobOutput`, kinds, states, cancel causes, the cap of 8, the reconcile that joins a queued one, the history of 10 and the timeout's text are unchanged.

Steps:

1. If your callback hands work to a goroutine of its own only because it ran under the queue's lock, such as a recount through `Inventory`, you may call it from the callback.
2. Move every call that [Jobs](how-it-works.md#jobs) forbids out of your callback.
3. If your code needs a job's state as soon as `Wait` or a call that starts a job returns, read the job that call returned. `EnsureInstalled` returns no job.
4. If your code needs the callback's view of a job, wait for the callback to record it.
5. If your callback takes a lock your code holds around engine calls, stop taking it there.

## A failed proxy is named by its reason only

An error from a failed outbound proxy no longer names the proxy's host and port. A job's error and pin's `LastError` read, for example, `fetch catalog failed at the outbound proxy: dial_failed` and `fetching the archive failed at the outbound proxy: dial_failed`, where they read `fetch catalog failed: ssrf proxy 192.0.2.1:3128: dial_failed` and `fetching the archive failed: ssrf proxy 192.0.2.1:3128: dial_failed`. The address is the operator's own configuration, and a caller of the REST handler or of an app that shows `LastError` must not learn it. The reason and the codes are unchanged.

Steps:

1. If you match a proxy failure by its text, match the new text.
2. If your operators read the proxy's address from that error, they find it in your app's own proxy setting, such as `HTTPS_PROXY`.
3. A tool whose install failed at the proxy before the upgrade keeps that error, with the address, in its recorded state and its inventory `last_error` until the engine records the tool's next install result. To clear it at once, run a reconcile or install that tool again.

## A Go module lookup holds the proxy to its protocol

A `go:` lookup now reads the Go module proxy by one set of rules. They are the [proxy protocol](https://go.dev/ref/mod#goproxy-protocol), the module version rules, and what `go install <package>@<version>` needs of the picked version. Against the previous release, these answers change:

- A version list line is read by its first field only, as the go command reads it. A second field that is a version is no longer a candidate.
- A version list with a line that does not start with a version, such as a bare `+incompatible`, is `502 tool_upstream_failed`, where the line was skipped.
- An `@latest` answer whose `Version` or `Time` does not decode as the go command decodes them, such as a `Time` that Go's `time.Time` does not read from JSON, is `502 tool_upstream_failed`. The lookup reads no other field, and an absent or `null` `Time` is fine, as before.
- A `retract` directive the lookup cannot read, in the go.mod it reads for retractions, is `502 tool_upstream_failed`. That is an interval that does not parse, a bound that is not a version in canonical form, a low bound above the high one, or a token after the version. Before, the lookup read it as the go command's lax read does. It skipped such a directive, or applied the interval it could read and dropped the tokens after it.
- A picked version whose go.mod declares another module path, or has a `replace` or `exclude` directive, is `400 bad_request` at the lookup. Before, the lookup answered the version and the install failed on it with the go command's message.
- A picked version's go.mod that only a lax read accepts is `502 tool_upstream_failed`. Examples are a go.mod with a directive the go command does not know, and one that declares a path that is not a module path.
- A 2xx other than 200 from the proxy is `502 tool_upstream_failed`. Before, a 204 version list read as an empty list.
- A lookup that finds only prereleases for a tool not recorded at one, from any registry, now says `no release to pick, only prereleases`, where it said `only prereleases are published`, since a Go module's retractions can remove its only release. It is still `400 bad_request`.
- A lookup error no longer wraps the JSON decoder's error for any registry, since its text can quote the answer. It still matches `ErrUpstream`.

Steps:

1. If your client retries REST failures by code, nothing changes in your code.
2. If a `go:` tool's lookup now answers `400 bad_request` because its module declares another module path, find the command under the path the module declares. The `module` line of the picked version's go.mod on the proxy names that path. Record the command's full package path. For example, `go:example.com/old/cmd/tool` becomes `go:example.com/new/cmd/tool`, not `go:example.com/new`.
3. If the lookup answers `400 bad_request` because the picked version's go.mod has a `replace` or `exclude` directive, record a version whose go.mod has neither, since `go install` cannot build that version either.

## toolbelt decodes with jsonx/v2, and a request body's trailing data has its own text

toolbelt now decodes JSON with `github.com/cplieger/go/jsonx/v2` and requires `github.com/cplieger/go/httpserver/v3` at `v3.0.0-dev.59`, which names every refusal of a request body with a `*httpserver.DecodeRefusalError`.

- An error toolbelt returns from a decode, such as `ParseManifest`'s, an overlay's from `ApplyOverlay` or that of an unreadable `tools-state.json`, now wraps jsonx/v2's values. A check such as `errors.Is(err, jsonx.ErrDuplicateKey)` written against `github.com/cplieger/go/jsonx` still compiles and no longer matches. The error texts are unchanged.
- A request body with data after its JSON value, such as `{} {}` or `{}x`, answers `400 bad_request` with `the request body has data after its JSON value; send one JSON value and nothing after it`, where it answered `httpserver: unexpected data after JSON value`. Every other body refusal keeps its code and its text.
- Behind httpserver's `Logging`, the access line of a refused JSON body now carries its class as `reason`: `malformed`, `invalid_text`, `repeated_member`, `unknown_member`, `trailing_data`, `over_limit` or `value_refused`. An empty, blank or `null` body, a body over 64 KiB and a body the client cut short carry none, and so does a line that already holds eight added attributes.
- The module also requires filesafe `v1.3.0-dev.16`, httpclient/v2 `v2.0.0-dev.19` and apptest `v1.0.0-dev.19`. Minimal version selection raises an app that pins anything older to these versions.
- With httpclient `v2.0.0-dev.19`, the retry and exhaustion lines of the engine's requests name a failure by `cause` and `status`, where they carried `error`. Those lines are `httpclient: request failed, retrying`, `httpclient: retries exhausted`, `http request failed, will retry` and `http retries exhausted`. A timeout a transport wraps is retried as a timeout.

Steps:

1. If your code checks a toolbelt error against a jsonx value, import `github.com/cplieger/go/jsonx/v2` for that check, as jsonx's "Upgrading to v2" says.
2. httpserver/v3 `v3.0.0-dev.59` comes with this release by minimal version selection, even if your code never calls it. Take the steps in httpserver's docs/migrating.md between your pin and `v3.0.0-dev.59` for the parts your host uses, such as its listener, certificates and logging.
3. If your own code calls `httpserver.DecodeJSONInto` or checks its errors, take the steps of its section "DecodeJSONInto names each refusal with DecodeRefusalError" too. `httpserver.ErrTrailingData` and `httpserver.ErrUnknownField` are gone, so a build that names them fails.
4. If you match the trailing-data text, match the new text.
5. If an alert, a query or a test reads the `error` attribute of a request's retry or exhaustion line, read `cause` and `status` instead.

## New starts on a config directory whose new files others can reach

`New` no longer refuses a `ConfigDir` whose new files get a wider mode than the engine asks for, for example through an inherited ACL. toolbelt requires filesafe `v1.3.0-dev.11` or later since `v3.16.0-dev.156`. From that filesafe on, the write test `New` runs reports who else can reach the file in one warning and passes. A `ConfigDir` where that test cannot write the file or set its mode still fails `New`, naming the directory.

Steps:

1. If you relied on `New` to refuse such a directory, watch for that warning in your log and narrow the directory's ACL yourself.

## An aqua definition's repository names are checked

An aqua tool's GitHub lookup and download now refuse a `repo_owner` or `repo_name` that is not one GitHub name, as [What it holds](catalog.md#what-it-holds) defines it. The engine put such a value into its api.github.com, github.com and raw.githubusercontent.com URLs as it was.

- A version lookup that reads GitHub checks the definition's `repo_owner` and `repo_name` when it sets both, and otherwise the first two parts of the aqua ref. The `nodejs/node` and `golang/go` lookups read their projects' release indexes and check no repository field. An install of a pinned version runs no lookup.
- A download from a GitHub release, a repository file or a repository archive, and a checksum from a GitHub release, check the names of the variant the version selects. Each name a version override sets replaces the root's. `AquaPackage.ResolveSpec` and `AquaPackage.Verify` refuse the same way.
- The catalog compiler checks downloads only. Compiling the registries, it skips a definition whose download needs such a name, as it skips any definition it cannot install, so the tool takes its next backend or is listed as unavailable. An overlay that names such a registry definition fails the compile, and a definition an overlay embeds is checked for its structure only. `verify -require` runs the download check on the tools it requires. Nothing checks a lookup's names before the lookup, so an `http` definition with such names compiles and then fails its lookup.
- The refusal of a definition's names reads `aqua: repo_owner and repo_name must each be one GitHub name: ...`. It names both fields and quotes no value.

The published catalog has none. Every `repo_owner` and `repo_name` it sets is a GitHub name.

Other changes:

- A refusal a definition declares for a version names the version and no longer the repository: `aqua: version v1.2.3 ships no asset`, `aqua: version v1.2.3 is refused upstream: <message>` and `aqua: version v1.2.3 is not available for linux/arm64`, where they read `aqua: <owner>/<repo> v1.2.3 ...`.
- A lookup that walks an aqua package's tags no longer names the repository in its errors.
- An aqua ref longer than owner/repo whose definition sets no repository now reads the releases or tags of the ref's first two parts, as an install does. Before, the lookup read a path with the package name in it.

Steps:

1. If you build a catalog or overlay by hand or with your own tool, give each aqua definition `repo_owner` and `repo_name` values that are GitHub names. Nothing changes for the published catalog.
2. If you match an aqua error by the repository in its text, match the new texts.

## A TLS refusal is `400 bad_request`, a broken Go module proxy answer `502 tool_upstream_failed`

A version lookup now sorts more failures by whether a retry can clear them.

- A registry or download host that refuses the TLS handshake no longer matches `ErrUpstream`, as a certificate that fails verification already did not. Such a refusal is a fatal TLS alert or a plain-HTTP answer on the HTTPS port. `POST {prefix}` with no version answers it `400 bad_request`, where it answered `502 tool_upstream_failed`.
- The same failure on `EnsureInstalled`'s lookup, a catalog refresh or a download no longer matches `ErrUpstream` either. A handshake the host cuts off still matches it. A failure the outbound proxy reports is sorted by the proxy's reason, as before, even with a TLS alert in the chain.
- An answer from the Go module proxy that its protocol rules out now matches `ErrUpstream` and answers `502 tool_upstream_failed`. That covers an `@latest` whose `Version` is not a version of the module, and a go.mod the lookup reads that the proxy does not serve. It also covers a go.mod read for retractions that does not parse, and the picked version's go.mod when it does not parse or names no module. The lookup now reads the picked version's go.mod too.
- Before, a go.mod read for retractions that did not parse answered `400 bad_request`, and a missing one was skipped. A missing go.mod that decided the `+incompatible` versions answered `400 bad_request`. An empty `@latest` `Version` answered `400 bad_request`, and other `Version` text could be taken as the version.
- The lookup now also skips some lines of the Go module proxy's version list, which could be answered as the latest version before. They are a pseudo-version, a bare `+incompatible`, a major the module path does not carry, and `+incompatible` on a v0 or v1 version or on a path with a major suffix.
- For a tool that follows prereleases, a Go module with no tagged version whose `@latest` pseudo-version retracts itself now answers as a module whose every version is retracted, `400 bad_request`, where the pseudo-version was answered.
- An artifact download whose URL does not parse no longer matches `ErrUpstream`, since it was never sent.

Steps:

1. If your client retries REST failures by code, nothing changes in your code. `tool_upstream_failed` keeps its retry advice, and `bad_request` its own.
2. If you match `ErrUpstream` to offer a retry, report a TLS refusal and a URL that does not parse as a fault to fix, since neither matches it now.
3. An operator who sees a TLS refusal that persists fixes the path to the registry, since a retry cannot clear it. The cause can be a proxy that intercepts TLS, the `Config.Proxy` setting, or a host that serves plain HTTP.

## A proxy's 5xx no retry clears is `400 bad_request`

ssrf `v2.0.0-dev.12` reports an outbound proxy that answers the tunnel request with 501, 505, 506, 508, 510 or 511 as a refusal, not as a failure on the proxy's side. A version lookup that meets one now answers `400 bad_request`, as a proxy's 403 does, where it answered `502 tool_upstream_failed`. The same failure on `EnsureInstalled`'s lookup, a catalog refresh or a download no longer matches `ErrUpstream` either. Any other proxy 5xx, and every SOCKS5 reply, answers as before.

Steps:

1. Nothing changes in your code. An operator whose proxy answers one of these statuses fixes the proxy or `Config.Proxy`'s setting, since a retry cannot clear it.

## Bounded wire integers

The wire's integers now have types that state their range, 0 to 2^53-1, which a client generated for JavaScript needs because a larger number is not exact there. `UnixMillis` (an `int64`) is the type of `Job.CreatedAt`, `StartedAt` and `EndedAt`, `ToolInfo.InstalledAt` and `UpdatedAt`, `CatalogInfo.FetchedAt` and `GitHubRateLimit.ResetAt`. `Count` (an `int`) is the type of `CatalogInfo.Entries` and `Unavailable`, `GitHubRateLimit.Limit` and `httpapi.SearchResponse.Matched`. Each has a `Range() (lo, hi int64)` method. The JSON is unchanged.

Steps:

1. Convert where you assign or compare one of these fields: `time.UnixMilli(int64(j.CreatedAt))`, `int(info.Entries)`, or `toolbelt.UnixMillis(t.UnixMilli())` when you build one.
2. If you generate a client with wiregen, regenerate it, because the fields now carry their range.

## A tool name is one path segment

A tool name, its key in `tools.json`, no longer admits the npm scoped form `@scope/name`. It is one path segment, as [Manifest entry fields](configuration.md#manifest-entry-fields) defines it, so a REST route's `{name}` needs no encoded slash. The npm package keeps its scope in `source`.

- A `tools.json` whose key holds a slash is refused as invalid. The error matches `ErrManifestInvalid` and names the key's grammar. The engine installs and removes nothing from that file until it is fixed, while installed tools keep working.
- A catalog or overlay entry key and a `requires` name follow the same rule, so an overlay keyed by a scoped name is refused as well.
- A tool with no declared `probe` is checked by its name, where a scoped name was checked by the part after the slash.

Steps:

1. Before upgrading, remove each tool whose name holds a slash, with `Remove("@scope/name")` or `DELETE {prefix}/@scope%2Fname`, since a raw slash does not match the route. Removing first lets the engine clean up the old name's install.
2. Before upgrading, add each one back under a one-segment name with the same `source`, for example `"biome": {"source": "npm:@biomejs/biome"}`.
3. If you upgraded first, rename the key in `tools.json` to a one-segment name. The old name's row in `tools-state.json` then stays, and each reconcile reports it as an entry it leaves alone. An npm install leaves nothing else, since the renamed entry adopts the package and its links.
4. If the renamed tool has a release or `manual` source, delete the `opt/@scope/` directory it left by hand.
5. If you ship a catalog overlay, rename any scoped key the same way.
6. If your UI builds a tool name from an npm package, offer the part after the slash, or ask for a name.

## A 5xx no retry clears is `502 tool_upstream_refused`

`ErrUpstream` now follows httpclient's `IsRetryableStatus`. A registry or download host that answers 501, 505, 506, 508, 510, 511 or 600 and above, which no retry clears, now matches the new `ErrUpstreamRefused` instead of `ErrUpstream`. The REST handler answers it `502 tool_upstream_refused`, whose remediation promises no retry, where it answered `502 tool_upstream_failed`. `CodeSpecs()` gains the row. Every other upstream failure answers as before.

Steps:

1. If your UI words REST refusals by code, word `tool_upstream_refused` as a registry refusal that a retry will not fix. If you build your error catalog from `httpapi.CodeSpecs()`, the row arrives with the bump.
2. If you match `ErrUpstream` to offer a retry, match `ErrUpstreamRefused` too where you report the failure.

## Bounded reads and stricter documents

The engine now reads each of its files with a size bound, and a file past the bound, or one that is not a regular file, is refused without being read.

- A compiled catalog, the refresh cache or an overlay file larger than 16 MiB is refused as `file too large`, where it was read whole. A named pipe at one of those paths is refused at once, where the read waited for a writer. A refused baked catalog or cache leaves the engine on its other catalog, as any unreadable catalog does, and a refused overlay is logged as `catalog overlays not applied`.
- A `tools.json` larger than 8 MiB, which was already refused once read, is now refused unread as `tools.json on disk is invalid: read: filesafe: file too large: N bytes (max 8388608)`, where it read `parse: document longer than 8388608 bytes`. It still matches `ErrManifestInvalid`. `ReplaceManifest` with a check over such a file returns that refusal, where it called the check with the file's bytes.
- A `tools-state.json` larger than 8 MiB is refused as `ErrStateUnreadable`, where it was decoded whole.
- pin's `<Name>-state.json` record is staged under a random `.atomicfile-<digits>.tmp` name, where it was `.<Name>-state.json.tmp`, and is published at exactly 0600. A temp of that shape left in `Root` for more than an hour, by a process killed mid-write, is removed at the next state-record write.
- Some state-record writes now leave the record unwritten with the `failed to persist the state record` warning, where the write replaced the entry or went through. That is a write that meets a symlink or other non-regular entry at the record's name, a filesystem that stores a wider mode, or a directory flush that fails. Readiness is unaffected, as before.
- A compiled catalog, refresh cache or fetched catalog is refused when it repeats a member name in one object or nests deeper than 64 levels. So is one that holds more than 1,048,576 members and array elements in all. Before, the last repeat won and no count was checked. The refusal of a repeated name names the byte where it starts and quotes none of the document.
- At boot a refused catalog leaves the engine on its other catalog. A refused refresh fails and keeps the current one, with `parse catalog: a member name is repeated in one object: ...` for a repeated name. An unknown catalog member still decodes. The published catalog holds about 54,000 elements.
- A `tools-state.json` that repeats a member name, holds more than 100,000 elements or nests deeper than 64 is refused as `ErrStateUnreadable`. An unknown member, refused before as `does not decode`, now reads `object member names no struct field: the member name ending at byte N`, and data after the document reads `trailing data after top-level value`, where it read `data after the document`.
- pin's `New` matches the archive extension of the resolved URL on the name's own bytes, without regard to case, as the engine matches asset names. A last path segment that reads as an archive extension only once lowercased, such as `.zİp` with a dotted capital I, is now refused as naming no format, where it was unpacked as a zip.

Steps:

1. If you match the old `tools.json` size refusal text, match `ErrManifestInvalid` with `errors.Is` instead.
2. If you ship a catalog larger than 16 MiB, trim it. The published catalog is about 1.2 MB.
3. If you ship an overlay larger than 16 MiB, trim it, or split it into several files listed in `CatalogOverlays`.
4. If you build a catalog by hand or with your own tool, check it repeats no member name in one object.

## `New` creates the whole managed tree

`New` now creates every managed directory under `ToolsDir` at start: `bin/`, `opt/`, `npm/` with `npm/bin`, `npm/lib` and `npm/lib/node_modules`, and `python/` with `python/bin`, `python/tools` and `python/interpreters`. It creates each one owner-writable only and verifies the mode the filesystem stored, as it did for `bin/` alone. Before, all but `bin/` were created by the first install that needed them. A regular file or other non-directory at one of those paths now fails `New`, where it failed that install. With `VerifyRootIntegrity` set, the check now judges all of them from the first start.

Steps:

1. If your container's entrypoint creates these directories itself, delete a creation line only when nothing before the server starts still needs that directory to exist. `New` creates them inside the process, after the entrypoint has finished. An entrypoint step that refuses a missing path, or tightens its mode, before it starts the server still needs the directory, so keep both until you also remove that step. `New` with `VerifyRootIntegrity` judges each directory, but it changes no mode of one that already exists.

## `WithErrors` takes `httpserver.ErrorResponder`

`httpapi.WithErrors` now takes `httpserver.ErrorResponder` from `github.com/cplieger/go/httpserver/v3`, where it took an unnamed function type with the same signature. A function, a function literal, `httpserver.WriteError` and an `httpserver.ErrorResponder` value, such as httpwire's `Catalog.Responder()`, all still pass as they are.

Steps:

1. If you pass a value of your own named responder type, convert it: `httpapi.WithErrors(httpserver.ErrorResponder(mine))`.

## Request bodies accept noncharacters

A REST request body may now hold a Unicode noncharacter, such as U+FFFF or U+FDD0, raw or escaped, and it is stored as sent. Before, such a body answered `400 bad_request`. A noncharacter is valid Unicode text, and `tools.json` and overlays already accepted one, so a description the engine lists can now be sent back unchanged. Invalid UTF-8 and lone surrogates are still refused, and that refusal now reads `a string in the request body is not valid Unicode text; remove that character and resend`, without "or holds a noncharacter".

Steps:

1. If your UI strips noncharacters before sending a body, you can stop. Keep stripping lone surrogates, which are still refused.
2. If you match the old refusal text, match the new text, or show the refusal's `message` as sent. Do not match the `bad_request` code alone, which every body refusal shares.

## A repeated member is named by position

A `tools.json` that names one member twice is now refused as `parse: a member name is repeated in one object: the repeated name starts at byte N`, and an overlay as the same text without the `parse:` prefix, where they read `parse: a member name is repeated in one object` and `a member name is repeated in one object`. N is the byte offset of the second name's opening quote, counted after any leading byte-order mark, as the other positions are. The name is still not shown. A REST body that names a member twice still answers `400 bad_request` with the fixed body text.

Steps:

1. If you match the old text, match `ErrManifestInvalid` with `errors.Is` instead. An overlay refused for a repeated member matches `jsonx.ErrDuplicateKey`.

## An unknown `tools.json` member is named by position

`ReplaceManifest` and `WriteManifest` now refuse a member `Manifest` does not define as `parse: object member names no struct field: the member name ending at byte N`, where they answered `parse: a member is not a tools.json field`. The member's name is still not shown. When a document has several faults, an unknown member is now the one reported, ahead of a type error or a later syntax fault. The document is refused either way. A REST body follows the same order, and its unknown member still answers `400 bad_request` with the fixed body text.

Steps:

1. If you match the old text, match `ErrManifestInvalid` with `errors.Is` instead.

## pin's address check and `502 tool_upstream_failed`

pin's archive download now goes through the same address check as the engine's fetches, as [Archives](pin.md#archives) describes. An archive host on a private address or on a port other than 443 is refused, on every redirect too. Through `pin.Config.Proxy`, the proxy is asked for a tunnel to the checked IP address, not the name.

A refusal names the host in `URLTemplate` and the reason. A failed proxy now reads `fetching the archive failed: ssrf proxy <host>:<port>: <reason>`, where it read `fetching the archive failed at the proxy: <class>`. pin's ssrf log lines go to `Config.Logger`.

The engine exports `ErrUpstream`, which marks a failed request to a registry, a download host or the outbound proxy that a retry can clear. That is a registry's 5xx, 408 or 429, an answer that does not decode, or a proxy that cannot be reached, times out, closes the connection or answers a 5xx. A 4xx about the tool, an answer over the size cap, a refused TLS handshake, an address-check refusal and any other proxy answer do not carry it. Later sections change some of these, and [Replies and refusals](http-api.md#replies-and-refusals) gives the classes today.

The REST handler answers a `POST {prefix}` with no version whose latest-version lookup failed that way with `502 tool_upstream_failed`, where it answered `400 bad_request`. `CodeSpecs()` gains the row.

Steps:

1. If your app pins an archive on a private address or another port, such as a mirror on your network, it is refused now. Move the archive to a public https host on 443.
2. If your UI words REST refusals by code, word `tool_upstream_failed` as a temporary failure to retry, as you word `github_rate_limited`.

## `tools.json`, overlays and request bodies refuse a repeated key and text that is not Unicode

`ParseManifest`, the engine's reads of `tools.json` and every catalog overlay now refuse more documents. A tool name or overlay entry that appears twice is refused, as is a field such as `version` spelled twice, even when the second spelling differs only in case, such as `Version`. Two tool names that differ only in case, such as `jq` and `JQ`, are still two tools.

A string that is not valid UTF-8 or holds an unpaired surrogate escape is refused, as is anything after the document. So is a document over 8 MiB, over 100,000 members and elements, or nested deeper than 64 levels. Before, the last of two repeated rows won silently, and invalid text was replaced with U+FFFD. A syntax error now reads `parse: malformed JSON: last complete token ends at byte N`, where it read `parse: not valid JSON at offset N`.

Steps:

1. If your app writes `tools.json` for a person, merge a repeated tool into one row before saving, since `ReplaceManifest` and `WriteManifest` now refuse the document.
2. If you match a `tools.json` refusal's text, match `ErrManifestInvalid` with `errors.Is` instead. `ReplaceManifest` and `WriteManifest` now refuse an unknown member as `parse: a member is not a tools.json field`, without its name.
3. Tell your users that a file they edited by hand can now be refused. A refused `tools.json` fails `New` with an error matching `ErrManifestInvalid`, such as `parse: a member name is repeated in one object`. Show it so they can fix the file.
4. Handle a refused overlay apart from `tools.json`, since it does not match `ErrManifestInvalid`. When the engine starts with one, it applies no overlay at all and logs `toolbelt: catalog overlays not applied`. A catalog refresh that meets one fails and keeps the catalog it has. `ApplyOverlay` returns the reason.
5. A REST request body is held to the same rules, and also refuses a Unicode noncharacter, with `400 bad_request`. A body with text that is not Unicode answers `a string in the request body is not valid Unicode text or holds a noncharacter`, and one that names a member twice answers `the request body names one member twice`. A browser's `JSON.stringify` can send a lone surrogate or a noncharacter from pasted text, so show that message to the user.

## An explicit outbound proxy

`Config.Proxy` and `pin.Config.Proxy` take the proxy an app chose. The engine's own fetches and pin's archive download have always dialled direct, whatever `HTTP_PROXY` or `HTTPS_PROXY` held, and they still do unless you set the field. Installer children inherit the process environment as before.

Steps:

1. Behind a proxy, build the function once at start, `proxy, err := envx.Proxy(httpclient.ProxyFunc)`.
2. Refuse to start on `err`.
3. Pass `proxy` as `Config.Proxy` and `pin.Config.Proxy`. Nothing changes for an app that sets neither field.

## httpserver v3 and errcode on the REST surface

The engine now depends on `github.com/cplieger/go/httpserver/v3` and `github.com/cplieger/go/errcode` in place of `httpserver/v2`. The HTTP wire format, every code string and every status are unchanged.

In Go, httpapi's surface takes errcode's types. `WithErrors` takes a function with the signature `func(http.ResponseWriter, *http.Request, int, errcode.Code, string)`, so an httpserver v3 `ErrorResponder` and `httpserver.WriteError` pass as they are. `CodeSpecs` returns `map[errcode.Code]errcode.Spec`. The `Code` and embedded `ErrorResponse` of `DependentsResponse`, `EssentialResponse` and `RateLimitResponse` are `errcode.Code` and httpserver v3's `ErrorResponse`.

Steps:

1. If your error catalog comes from httpwire, move to httpwire v1.0.0-dev.29 in the same change, whose catalog takes `errcode` codes and httpserver v3. Follow httpwire's `docs/migrating.md` for its calls.
2. Add `CodeSpecs()` to that catalog.
3. Pass the catalog's responder to `WithErrors`.
4. Move your own `httpserver/v2` imports to `httpserver/v3`, following httpserver's `docs/migrating.md`.
5. Rewrite `httpserver.ErrorCode` as `errcode.Code` and `httpserver.CodeSpec` as `errcode.Spec` where you read those values.

## `Handler` answers an unrouted request in the envelope

`httpapi.Handler` used to answer a path no route matches with status 404 and the plain-text body `404 page not found`, and a method the path does not serve with status 405 and the plain-text body `Method Not Allowed`. Both are now the standard error envelope, with `code`, `message`, `remediation` and `request_id`, written through the `WithErrors` writer: `404 not_found`, and `405 method_not_allowed` with the same `Allow` header as before. A host that binds `Routes` itself is unaffected.

Steps:

1. Where a client matched the plain-text body of these two replies, read `code` from the JSON body instead.
2. With `WithErrors` set, add `method_not_allowed` to your error catalog if it lacks it. It is one of httpserver's own codes, so `httpserver.CodeSpecs()` already lists it.

## Request log lines name the origin and the operation

The engine now depends on `github.com/cplieger/go/httpclient/v2` and `github.com/cplieger/go/ssrf/v2`. Toolbelt's API is unchanged. Its request log lines and the error types under its request failures change:

- The retry, exhaustion and slow-response lines of a catalog refresh, a checksum download and a version lookup carry the request's scheme and host alone in `url`, with no path or query. They drop a default port. Those lines are `http request failed, will retry`, `http retries exhausted` and `slow upstream response`. An `operation` attribute names the call, one of `catalog refresh`, `checksum download`, `github api`, `gitlab api`, `registry lookup` or `version feed`.
- An artifact download logs `httpclient: request failed, retrying`, `httpclient: request succeeded after retry` and `httpclient: retries exhausted` with `operation` set to `artifact download`, where it logged `download failed, retrying`, `download succeeded after retry` and `download retries exhausted`.
- These request lines go to `Config.Logger`, where they went to `slog.Default()` whatever `Config.Logger` held. With `Config.Logger` nil nothing moves.
- A failed request's error text is unchanged. The error unwraps to httpclient v2's `*StatusError` and ssrf v2's `*Error`, so `errors.As` and `errors.Is` against the v1 types and sentinels no longer match.

Steps:

1. Update a log query that matched a request's path or the old download messages, and filter on `operation` instead.
2. With `Config.Logger` set, read the request lines from that logger.
3. Where your code matches the engine's errors against httpclient or ssrf types or sentinels, import `github.com/cplieger/go/httpclient/v2` and `github.com/cplieger/go/ssrf/v2`.

## Downloaded catalogs carry no commands, and the engine keeps to its own files

- A catalog the engine downloads or reloads from its cache is refused when any entry, installable or unavailable, has the `manual` source or an `install`, `uninstall`, `probe` or `version_args` field. The last good catalog stays, and a refused cache at start falls back to the baked catalog. `toolcatalog verify` refuses such a `-catalog` file too. `toolbelt.VerifyPublished` is the check, and its error names the entry and the field. Your own overlays and manifest still carry these fields.
- The tool-catalog releases from v2026.07.22 to v2026.08.27 carried `manual` install scripts and probes for clangd, glab, java, jdtls, kotlin-language-server, rust and tea. A row added from one of those catalogs has its script copied into your `tools.json`, where it keeps running as your own.
- An absent `tools-state.json` still means nothing is installed. A state file the engine cannot read now fails each call that needs it with an error matching `ErrStateUnreadable`, and nothing is written over it. That includes a FIFO, a directory and a document of the wrong shape. The engine used to treat it as empty and overwrite it, forgetting every install.
- A `probe` must be one command name. A manifest row or request whose `probe` is a path, such as `/usr/bin/x` or `../x`, is refused, and the error names `tools.<name>.probe`.
- Before it links an artifact, npm or pip tool into `bin/<name>`, the engine needs that entry absent or a link into its own `opt/`, `npm/` or `python/` tree. A link counts whether its target is absolute or relative. A file, a directory or a link elsewhere fails the install with an error naming it, and is left as it is.
- A removal checks each recorded name the same way first, and refuses the whole removal before touching anything. A removal leaves a recorded link that another tool has since pointed into its own install.
- Adding an artifact, npm or pip tool whose name a hand-installed binary already holds in `bin/` therefore fails, for example over one your users built with `go install` where `GOBIN` is that `bin/`. The check covers only the links the engine makes. Go, cargo and `manual` installers write their binaries where their own tool puts them, and a removal of such a tool removes a regular file at a name it recorded.
- If a tool's uninstall fails, the job fails with the error. Remove the leftover files by hand or reinstall and remove again. This covers npm's, uv's and a `manual` script's uninstall, which used to be logged and ignored. The tool's recorded links and `opt/<name>` are still removed and its install record is dropped, so nothing retries it.
- A backend such as node is uninstalled after the npm tools removed or disabled with it. A failed uninstall during `Reconcile` fails its job without stopping the rest of the pass or the installs.
- A reinstall of the same version leaves the tool absent between two renames. When putting the previous directory back fails, the install's error includes that failure, and the next install of that version restores the kept copy first.
- pin's `URLTemplate` must be an https URL, and the download follows only https redirects. `New` refuses an http template. A redirect carries no `Referer`, so another origin never sees the pinned URL, and a request that has no response within 60 seconds fails, whatever `ctx` you pass.
- A GitHub `429` reply counts as a rate limit and fails with `ErrGitHubRateLimited` even when it names neither limit. Its reset is one minute after the refusal.
- An install check whose tool was killed by a signal fails as a tool that cannot run, and one that timed out is checked again next time instead of being remembered.
- While the baked catalog serves, a fetched catalog with an older or no valid `generated` timestamp leaves it in place.

Steps:

1. Handle `ErrStateUnreadable` by showing it to your operator.
2. The operator repairs `tools-state.json` or deletes it. Deleting it makes the engine forget every install. The next `Reconcile` reinstalls each entry whose install check fails. A tool whose binary still answers in `bin/` counts as installed without a record, so the engine no longer removes or retires its files.
3. After a delete, the operator removes those files by hand, then runs `Reconcile`.
4. Replace a `probe` that is a path with the command's name in `bin/`.
5. Move any hand-installed binary out of the engine's `bin/` before you add an artifact, npm or pip tool of that name, or pick another directory for it.
6. Change an http `pin.Config.URLTemplate` to https.
7. Check `tools.json` rows for clangd, glab, java, jdtls, kotlin-language-server, rust and tea. An `install` script there may have come from a catalog in that range, or from your own overlay.
8. Keep such a script if you want it. Otherwise remove the tool and add it again from today's catalog.
9. Fix or drop a catalog you publish that `toolcatalog verify` now refuses, moving its scripts into your own overlay.

## The REST contract, update jobs and registry commits

The REST handler's codes, statuses and bodies change, a reconcile route is added, an update job fails when a version check fails, and a catalog records each registry's commit beside its tag.

Codes. Every code the package owns now starts with `tool_`. `github_rate_limited` is unchanged. In Go, `toolbelt.ErrorCodeDpkgInterrupted` keeps its name and takes the new value, and `toolbelt.ErrorCodeAptUnavailable` is new.

| Before | Now |
| --- | --- |
| `inventory_failed` | `tool_inventory_failed` |
| `has_dependents` | `tool_has_dependents` |
| `essential` | `tool_essential` |
| `disabled` | `tool_disabled` |
| `not_configured` | `tool_not_configured` |
| `queue_full` | `tool_queue_full` |
| `shutting_down` | `tool_shutting_down` |
| `dpkg_interrupted` (a job's `error_code`) | `tool_dpkg_interrupted` |

Statuses. Each route's refusals, before and now. A code in the "Now" column that is not in the "Before" column is new for that route.

| Route | Before | Now |
| --- | --- | --- |
| `GET {prefix}` | `500 inventory_failed` with the error text, `503 shutting_down` | `500 tool_inventory_failed` with fixed text, `503 tool_shutting_down` |
| `GET {prefix}/search`, `GET {prefix}/jobs`, `GET {prefix}/catalog` | none | none |
| `POST {prefix}/catalog/refresh` | `409 not_configured`, `503 queue_full`, `503 shutting_down` | `409 tool_not_configured`, `503 tool_queue_full`, `503 tool_shutting_down` |
| `POST {prefix}` | `400 bad_request` for any refusal below, `503 github_rate_limited`, `503 queue_full`, `503 shutting_down` | `400 bad_request`, `400 tool_manifest_invalid` for an invalid `tools.json` on disk, `409 tool_exists`, `409 tool_apt_unavailable`, `413 tool_body_too_large`, `500 internal_error`, `503 github_rate_limited`, `503 tool_queue_full`, `503 tool_shutting_down` |
| `PATCH {prefix}/{name}` | `400 bad_request`, `404 not_found`, `409 has_dependents`, `503 queue_full`, `503 shutting_down` | `400 bad_request`, `400 tool_manifest_invalid` for an invalid `tools.json` on disk, `404 not_found`, `409 tool_has_dependents`, `413 tool_body_too_large`, `500 internal_error`, `503 tool_queue_full`, `503 tool_shutting_down` |
| `POST {prefix}/{name}/install` | `400 bad_request` for a store failure, `404 not_found`, `409 disabled`, `503 queue_full`, `503 shutting_down` | `400 tool_manifest_invalid` once `SyncManifest` has adopted an invalid `tools.json`, `404 not_found`, `409 tool_disabled`, `500 internal_error`, `503 tool_queue_full`, `503 tool_shutting_down` |
| `POST {prefix}/update` | `400 bad_request`, `503 queue_full`, `503 shutting_down` | `400 bad_request`, a missing body included, `413 tool_body_too_large`, `503 tool_queue_full`, `503 tool_shutting_down` |
| `DELETE {prefix}/{name}` | `400 bad_request` for a store failure, `404 not_found`, `409 has_dependents`, `409 essential`, `503 queue_full`, `503 shutting_down` | `400 tool_manifest_invalid` for an invalid `tools.json` on disk, `404 not_found`, `409 tool_has_dependents`, `409 tool_essential`, `500 internal_error`, `503 tool_queue_full`, `503 tool_shutting_down` |
| `POST {prefix}/jobs/{id}/cancel` | `404 not_found` | `404 not_found` |
| `POST {prefix}/reconcile` | no route | `400 bad_request`, `400 tool_manifest_invalid` once `SyncManifest` has adopted an invalid `tools.json`, `413 tool_body_too_large`, `500 internal_error`, `503 tool_shutting_down` |

On `POST {prefix}`, `400 bad_request` now answers a body or field refusal, an unknown tool with no source, or a failed version lookup.

What else changes on the wire:

- A body is decoded strictly. An unknown member, such as a misspelled field or `{"name":["x"]}` sent to `POST {prefix}/update`, which takes `names`, is `400 bad_request` where it used to be ignored. A body over 64 KiB is `413 tool_body_too_large`, counted on the bytes read, where it used to be `400 bad_request`. Malformed or trailing JSON is still `400 bad_request`. A route that takes no body still ignores one.
- `POST {prefix}/update` needs a body: `{}` updates every unpinned, enabled tool, and `{"names": [...]}` names them. A request with no body or a `null` body used to mean every tool and is now `400 bad_request`.
- Adding a name the manifest already holds is `409 tool_exists`, before any version lookup, where it was `400 bad_request` or the lookup's own refusal. In Go, `Add` returns an error matching `toolbelt.ErrExists`.
- An `apt:` add with no version, where apt cannot work here, is `409 tool_apt_unavailable` with the reason as its message, where it was `400 bad_request`. An `apt:` job that fails for the same reason carries `error_code: tool_apt_unavailable`.
- While `tools.json` on disk is a document the engine refuses, such as a hand edit with a typo, `POST {prefix}`, `PATCH` and `DELETE` answer `400 tool_manifest_invalid`. That answer names the parse error but not the path, where they answered `400 bad_request` with the path. `POST {prefix}/{name}/install` and `POST {prefix}/reconcile` answer the same once `SyncManifest` has adopted that file. In Go, `Add`, `Patch` and `Remove` return an error matching `ErrManifestInvalid` whose text begins `tools.json on disk is invalid:`.
- Any other failure to read or write `tools.json` or the state file is `500 internal_error` with the message `internal error`, where a change used to answer `400 bad_request` with the error's text, which named host paths. `GET {prefix}` answers `500 tool_inventory_failed` with `the tool inventory could not be read`. The detail is added to the request's access log line through `httpserver.AddLogAttrs`, so serve the handler behind httpserver v2's `Logging` to keep it.
- `409 tool_essential` carries `tool`, the tool the request would remove, and `dependent` when the cascade would remove an essential tool that needs it. Like `tool_has_dependents` and `github_rate_limited`, it is always written by this package, `WithErrors` or not. In Go, the refusal is a `*toolbelt.EssentialError` with `Tool` and `Dependent`, and it still matches `ErrEssential`. Read those fields instead of parsing the message.
- `tool_queue_full` carries `Retry-After: 10` and `tool_shutting_down` `Retry-After: 30`. `github_rate_limited` carries the seconds until the limit's reset when GitHub named one.
- New route: `POST {prefix}/reconcile` with `{"mode": "missing"}` or `{"mode": "full"}` answers `202 {job}`, with a null job when the manifest and the state are empty, shutting down or not.
- `GET {prefix}/catalog` adds `commits`, which maps each registry name in `refs` to the commit its tag named. `refs` still maps each registry to its tag as a string, and `commits` is left out when the catalog records none.

What changes in Go:

- `httpapi.Route` gains `Name`, the route's `<area>.<verb>` name, and `Resend`, `converging` or `duplicating` on a write. `httpapi.Code` gains `Detail`, the type of the extra members a code's body carries, and `RetryAfter`.
- `httpapi.DependentsResponse` embeds `httpapi.DependentsDetail`, and `httpapi.RateLimitResponse` embeds `httpapi.RateLimitDetail`. The JSON is unchanged, but a composite literal names the detail struct: `httpapi.DependentsResponse{ErrorResponse: env, DependentsDetail: httpapi.DependentsDetail{Dependents: names}}`. `httpapi.EssentialResponse` and `httpapi.EssentialDetail` are new.
- A nil `httpapi.Option` is skipped, where it used to panic. The last `WithErrors` given wins, and `WithErrors(nil)` restores the default writer, where it used to leave an earlier `WithErrors` in place.
- `Engine.ReconcileAndUpdate` runs `Reconcile(ReconcileFull)` and returns both its jobs, with the update pass's refusal as its error, where `Reconcile` only logs that refusal. `Reconcile` and `ReconcileMissing` are unchanged.
- `Engine.ReplaceManifest` and `WriteManifest` refuse a document with a member `Manifest` does not define, such as a misspelled `tools` or `version` key, with an error matching `ErrManifestInvalid`. Before, they dropped the member and wrote the document. `ParseManifest` and the engine's reads of `tools.json` still ignore one, so a file such a call wrote as sent before this release still loads, and its next save must drop the member.
- The engine writes `tools.json`, `tools-state.json` and the catalog cache owner-only (`0600`), where they were `0644`, because a manual entry's commands can hold a secret. A process under another account that read them must run as the engine's account.
- `Wait` returns each caller its own copy of the job, so one caller changing it changes no other.
- An update job writes a newer version only while the tool's source, version, pin and disabled flag are what its version check read. A tool that is removed during the check, or whose source, version, pin or disabled flag changes during it, keeps the edit, is not updated and is not counted. An edit to another field does not stop the bump.
- The install that follows skips a tool removed or disabled since, where it added the tool back. A version an install resolves for an entry with none is written only onto the entry it read, the same way.
- A version check that fails for any reason no longer passes as up to date, the asset listing of a `release:` source's new version included. The job still checks and installs the other tools, then fails naming each tool whose check failed. A rate-limited check still sets `error_code: github_rate_limited` and `rate_limit`.
- `Catalog` and `CatalogInfo` gain `Commits`, a `map[string]string` keyed by the registry names in `Refs`, whose type is unchanged.
- `toolcatalog -refs` takes `name=<tag>@<commit>` pairs, writing the tag into `refs` and the commit into `commits`. A malformed or repeated pair, whitespace in it, an empty tag or a commit that is not 4 to 64 hex digits stops the compile, where it was dropped.
- A catalog whose `commits` holds a name missing from `refs`, or a commit that is not 4 to 64 hex digits, no longer loads. A catalog with no `commits`, such as every catalog published before this release, loads as before, and an older engine reading a catalog with `commits` ignores the field.

Skip v3.16.0-dev.35 and v3.16.0-dev.36. They changed each `refs` entry to an object, so they could not read any published catalog, the one baked into an image included, and an older engine could not read a catalog they compiled. The release after them keeps `refs` as strings and adds `commits`.

Steps:

1. Replace each old code your client branches on with its `tool_` name, a job's `dpkg_interrupted` included.
2. Branch on the new statuses: `409 tool_exists` on an add, `400 tool_manifest_invalid` on a change while `tools.json` on disk is invalid, `409 tool_apt_unavailable`, `413 tool_body_too_large` and `500 internal_error`.
3. Show `internal_error` as a fixed message, and read the detail from your server's log.
4. Send `{}` to `POST {prefix}/update` to update every tool.
5. Drop any member a route does not define from your request bodies.
6. Read `tool` and `dependent` from a `tool_essential` body, or `Tool` and `Dependent` from `*toolbelt.EssentialError` in Go, instead of parsing the message.
7. Pass `-refs name=<tag>@<commit>` to `toolcatalog`.
8. Read each registry's commit from `commits`.
9. Expect an update job to fail when a version check fails, and read the failed tools from its `error`.
10. Put the checks [Mounting it](http-api.md#mounting-it) names in front of the handler, since it applies none of them.

## Fewer helpers, and apt checks only root

- `toolbelt.ParseCatalogRefresh`, `toolbelt.RefreshEnv` and `toolbelt.RefreshEnvName` are removed. Reading an environment variable is your app's job. `New` now keeps a positive `Refresh.Interval` between `MinCatalogRefresh` (1h) and `MaxCatalogRefresh` (30d), as `ParseCatalogRefresh` did, so an interval below 1h passed directly now runs hourly. Zero or a negative interval still turns the schedule off while an on-demand refresh stays available.
- `pin.Config.Purge` and the `pin.Purge` type are removed, with the one-shot sweep of a previous installer's files and its marker file. Link publishing and `FormerLinkDirs` are unchanged.
- `Engine.Search`, `Engine.SearchUnavailable` and `Engine.SearchApt` are removed. `Engine.SearchWithCounts` returns the same three lists, as `Installable`, `Unavailable` and `Apt`, with their counts.
- The engine no longer probes whether the root filesystem is writable before an `apt:` install. On a read-only root, `AptUnavailableReason` is empty for a root server, and an `apt:` job fails at once with apt's own message instead of the reason `apt packages need a writable root filesystem`.

Steps:

1. Replace a `ParseCatalogRefresh` call with your own parse of the variable, for example with `time.ParseDuration`.
2. Pass the result as `Refresh.Interval`. Pass `DefaultCatalogRefresh` when the variable is unset, and 0 for a value meaning off.
3. Delete the `Purge` field from your `pin.Config`.
4. If a volume may still hold the files the sweep removed, remove them in your entrypoint.
5. Replace `Search`, `SearchUnavailable` and `SearchApt` with `SearchWithCounts` and read `Installable`, `Unavailable` or `Apt` from its result.

## `Engine.Close` is replaced by `Shutdown(ctx)`

`Engine.Close()` is removed. `Engine.Shutdown(ctx context.Context) error` stops the engine, as [Engine calls](how-it-works.md#engine-calls) describes. It stops admitting jobs, then stops the catalog schedule, an apt index refresh, the job worker and the install checks and apt reads of calls in flight. It waits for a manifest write already begun. The version lookup of an `Add` or `EnsureInstalled` call is not stopped and ends with that call's own `ctx`.

`Shutdown` returns nil once everything has stopped. When `ctx` ends while that cleanup is incomplete, it sends SIGKILL to the process group of each command the engine started that still runs, then returns `ctx.Err()`.

A job it cancels still reports `CancelShutdown`. Once it has begun, `Inventory`, `Add`, `Patch`, `Remove`, `ReplaceManifest`, `SyncManifest` and `EnsureInstalled` return an error matching `ErrShuttingDown`, and the REST handler answers `GET {prefix}` with `503 shutting_down`.

Steps:

1. Replace `engine.Close()` with `engine.Shutdown(ctx)`, under a `ctx` that ends before your host's stop timeout.
2. Check the error. `context.DeadlineExceeded` means `ctx` ended while the engine's cleanup was incomplete, and the engine sent SIGKILL to the commands it started that still ran.
3. Leave the stop room for apt where you can, since a stopped `apt-get install` gets 2 minutes before SIGKILL. A host that stops sooner may leave dpkg interrupted, and the next apt install then fails with `ErrDpkgInterrupted` until an operator runs `dpkg --configure -a` as root.

## Verify checks every version of an aqua definition

No API changes, but `VerifyCatalog`, `toolcatalog verify` and a runtime refresh's check of `Refresh.Require` are stricter for a required `aqua:` entry.

- Each resolves the root and every version override of the entry's definition on Linux amd64 and arm64, under glibc and musl where an override names a `libc` variant. It fails the entry when any of them names a package type, archive format, template, checksum type, checksum algorithm or checksum file format the engine does not implement. The error names the override, such as `(version_overrides[2] on linux/arm64)`. An install of that version or platform would fail.
- The `tar.lz4`, `tar.sz` and `tar.br` formats and their short names are no longer recognised, because the engine cannot unpack them.
- The compiler lists a definition that fails this check as unavailable with the reason, and an overlay naming one fails the compile.
- The check reads override fields an earlier `toolcatalog` did not keep, such as an override's `type` and `error_message`. A catalog compiled by an earlier `toolcatalog` therefore fails entries that install, such as fd, eza and hyperfine.

An `aqua:` definition that declares no files now installs its binary under the last segment of the package's aqua name, as aqua does, such as `kubectl` rather than `kubernetes` and `cfssljson` rather than `cfssl`. The catalog carries that name only when compiled by this release's `toolcatalog`. A tool already installed keeps its recorded binary at its current version. An install of another version publishes the new name and removes the old link.

Steps:

1. Compile the catalog you ship with this release's `toolcatalog`, or take a published catalog compiled by it.
2. Run `toolcatalog verify` with your required list against that catalog.
3. Fix or drop each overlay entry it names.
4. A required tool the compiler now lists as unavailable fails `verify` with its reason. Drop it from the required list, and install it from another source if you still need it. Until then, a runtime refresh whose fetched catalog fails the check keeps the last good catalog.
5. Remove an `aqua:` tool installed under its repository's name, such as kubectl.
6. Add it again, so it is published under its command name.

## No `TOOLBELT_JOB` marker and no apt lock retry

- The `toolbelt.MarkerEnv` constant is removed, and the commands the engine runs no longer carry `TOOLBELT_JOB`. A `TOOLBELT_JOB` value in your server's environment now reaches them unchanged, like any other variable.
- `apt-get install` runs once. When another apt run holds `/var/cache/apt/archives/lock`, the job fails at once with apt's own message, where the engine used to make up to 3 attempts, 3 seconds apart. A held frontend lock is still waited on for up to 60 seconds.
- When the engine cannot read `/proc`, or the `/proc/<pid>/stat` of a process that has not exited, it no longer counts the command's group as ended. It waits out the grace, sends the group SIGKILL, and the command fails with the read error. When it cannot watch the command's first process, with a `waitid` error other than `ECHILD`, it ends the group the same way instead of leaving it running.

Steps:

1. Remove any use of `toolbelt.MarkerEnv` and any check that reads `TOOLBELT_JOB` to tell the engine's processes apart.
2. If an `apt:` install fails because `/var/cache/apt/archives/lock` is held, install again once the other apt run has finished.

## The engine owns every process it starts

No API changes, but behaviour does. [Processes the engine starts](security-model.md#processes-the-engine-starts) and [Jobs](how-it-works.md#jobs) give the rules in full.

- Each command the engine runs, whether a package manager, a `manual` script, apt, dpkg or an install check, starts in its own session and process group. The exception is the `xz` and `zstd` processes that decompress a download, which stay in your server's process group. When the command exits, or its job is cancelled, the engine ends every process left in the command's original process group, with SIGTERM and then SIGKILL. A cancelled `apt-get install` is stopped another way, below.
- A process a `manual` install script leaves in that group is ended with its job. A process that leaves the group, with `setsid` or `setpgid`, is not ended, so a script must not leave one behind.
- A cancelled `apt-get install` gets SIGINT, to `apt-get` alone, then SIGTERM to its whole group once apt-get has exited, and SIGKILL to the whole group 2 minutes after the cancel. The SIGKILL can still interrupt an unpack, and the next apt install then fails with `ErrDpkgInterrupted`.
- A process in the group that switched to another user ID cannot be signalled. Its command then fails, once the grace runs out, with an error naming it.
- A stopped install command gets 2 minutes between its stop signal and SIGKILL. A query that changes nothing, such as `dpkg-query` or `apt-cache policy`, and an install check get 2 seconds.
- An output line longer than 4 KiB, whether a command printed it or the engine wrote it, is cut to 4 KiB with a note, and the rest of that line is dropped.
- Output a descendant outside the group still writes 2 seconds after the group is gone is cut, with a note in the job's log, and a query whose output was cut fails.
- A job keeps its last 500 output lines within 256 KiB. One `Config.OnJobOutput` batch carries at most 256 KiB, and a batch that dropped lines ends with a line counting them, within the 256 KiB.
- An apt job that apt refused because an earlier dpkg run was interrupted fails with `ErrDpkgInterrupted` and carries `error_code: dpkg_interrupted`. The engine never repairs dpkg itself.

Steps:

1. When a job reports `dpkg_interrupted`, run `dpkg --configure -a` as root in the container.
2. Then install again.
3. Move anything a `manual` script started in the background and expected to keep running out of the script. A long-running service belongs to your server or the container's init.

## `Handler` and `Routes` take options

`httpapi.Handler(e, prefix)` became `Handler(e, prefix, opts ...Option)` and `httpapi.Routes()` became `Routes(opts ...Option)`. A call compiles unchanged. A variable, field or parameter typed `func(*toolbelt.Engine, string) http.Handler` or `func() []httpapi.Route` no longer accepts them.

Steps:

1. Change such a type to `func(*toolbelt.Engine, string, ...httpapi.Option) http.Handler` or `func(...httpapi.Option) []httpapi.Route`, or wrap the call in a function literal of the old type.
2. An app with its own error catalog may pass `httpapi.WithErrors(catalog.Responder())` so the plain refusals go through it. Without it, the package's own writer answers, now with each code's remediation filled.
3. Such an app adds `httpapi.CodeSpecs()` to its catalog.

## Refusal bodies are the v2 error envelope

The module moved to `github.com/cplieger/go/httpserver/v2` and `github.com/cplieger/go/scheduler/v2`. Every refusal a route of the REST handler writes now carries `code`, `message`, `remediation` and `request_id`. The refusal text moved from `error` to `message`. A failed job still carries its own reason in the job's `error` field, which did not change. The `has_dependents` and `github_rate_limited` bodies embed the same envelope and add their own `dependents` and `rate_limit` fields.

In Go, `httpapi.DependentsResponse` and `httpapi.RateLimitResponse` embed `httpserver.ErrorResponse` in place of their own `Error` and `Code` fields, and their `Code` is an `httpserver.ErrorCode` instead of a `string`.

`request_id` is the request ID that httpserver v2's `WithRequestID` stored in the request's context. [`NewErrorResponse`](https://github.com/cplieger/go/blob/httpserver/v2.0.0-dev.7/httpserver/json.go#L127) makes a fresh one when the context has none. [`WriteErrorBody`](https://github.com/cplieger/go/blob/httpserver/v2.0.0-dev.7/httpserver/json.go#L151) sets `X-Request-ID` to it only when the response has no `X-Request-ID` yet. A middleware that sets the header but stores its ID where v2 cannot read it, such as httpserver v1's `Logging`, therefore gets a body whose `request_id` differs from the header.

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

4. Give the handler one request ID in both places. Serve it behind httpserver v2's `Logging`, which stores the ID in the context and sets the header. Or store the ID your own middleware puts in `X-Request-ID` with v2's `httpserver.WithRequestID` before the handler runs.
