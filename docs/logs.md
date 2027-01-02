# Log lines

This page lists every line of toolbelt's own in `Config.Logger`. It is for whoever reads the log of an app that uses toolbelt, or writes an alert or a search on it. The libraries that toolbelt uses for its requests write lines of their own to the same logger, such as `forgeapi request` and `ssrf.dial.blocked`. This page does not list them.

The message of each line is a fixed name of the form `<area>.<object>.<event>`, which is what an alert or a search looks for. The field `detail` says the same in a sentence for a person. The sentence can change with any version, so do not search for it. [Upgrading](migrating.md) lists a name that changes.

These fields stand in more than one line:

| Field | What it holds |
| --- | --- |
| `tool` | The name of the tool in `tools.json` |
| `version` | The version the line is about |
| `job_id` | The job, as `GET {prefix}/jobs` names it |
| `reason` | Why it failed. It never holds an address, a full path or what an installer printed. Where the log may not say it, or nobody knows it, `tools.job.failed` has "not shown in the log, the job's entry has it" |
| `cause` | In `tools.job.failed` and `pin.install.failed`, one word for why a download or a lookup failed, such as `refused` or `dns`. In `tools.job.cancelled`, who stopped the job |
| `what` | In `tools.failure.not_recorded`, the step that failed: `plan`, `dependency`, `version`, `hold`, `lookup`, `check` or `install` |
| `package` | The name of the program that `pin` installs |

A tool that fails can write a line of its own, such as `tools.version.refused`, and its job writes `tools.job.failed`. The full reason, with the words of the installer, is in the answer of the API and never in the log. [Job output](security-model.md#job-output) says why.

## The engine

| Name | Level | What it says |
| --- | --- | --- |
| `tools.apt.unavailable` | INFO | Debian packages cannot be installed here. |
| `tools.apt_index.loaded` | INFO | The list of Debian packages is loaded. |
| `tools.apt_index.refresh_failed` | WARN | The list of Debian packages could not be loaded, so a search uses the one from before, if there is one. |
| `tools.apt_index.unavailable` | WARN | The list of Debian packages could not be renewed, so a package's name is checked against the one from before or, without one, by its form alone. |
| `tools.apt_index.update_failed` | WARN | apt-get update failed, so the list of packages on the disk is read as it is, and a later search or install tries again. |
| `tools.artifact.refused` | ERROR | A tool is not installed, because its download does not have the checksum it should have, or that checksum could not be had. |
| `tools.artifact.unverified` | WARN | No checksum was found for a download, so its installation goes on without that check. |
| `tools.callback.panicked` | ERROR | A function of the app failed while the tools called it, and the tools go on. `callback` is its name. |
| `tools.catalog.entries_skipped` | WARN | The list of tools has entries that need a newer version of this app, and the rest is used. |
| `tools.catalog.interval_moved` | WARN | The time between two updates of the list of tools is outside its range, so the nearest one allowed is used. |
| `tools.catalog.loaded` | INFO | The list of tools is loaded. |
| `tools.catalog.refresh_not_queued` | WARN | The regular update of the list of tools could not start. |
| `tools.catalog.refreshed` | INFO | The list of tools is updated. |
| `tools.catalog.unavailable` | WARN | The list of tools that comes with this app cannot be read. |
| `tools.catalog_cache.loaded` | INFO | The saved list of tools is loaded. |
| `tools.catalog_cache.not_durable` | WARN | The new list of tools is saved, but the disk did not confirm it. |
| `tools.catalog_cache.not_saved` | WARN | The new list of tools is used, but it could not be saved for the next start. |
| `tools.catalog_cache.outdated` | INFO | The list of tools that comes with this app is newer than the saved one, and is used. |
| `tools.catalog_cache.unusable` | WARN | The saved list of tools cannot be read, so the one that comes with this app is used. Or: The saved list of tools cannot be used, so the one that comes with this app is used. |
| `tools.check.failed` | WARN | An installed tool failed its check, so it counts as not installed and is to be installed again. |
| `tools.check.passed` | DEBUG | A tool passed its check. |
| `tools.check.presence_only` | WARN | A tool is there, but whether it works could not be tried. |
| `tools.download.not_removed` | WARN | The folder of a download that was cut short could not be deleted. |
| `tools.failure.not_recorded` | ERROR | Why a tool cannot be installed could not be saved. Or: Why a tool was left out after another one failed could not be saved. Or: Why a tool's version could not be written to tools.json could not be saved. Or: Why a Debian package could not be held at its version could not be saved. Or: Why a tool's version was not found could not be saved. Or: Why a tool failed its check could not be saved. Or: Why a tool could not be installed could not be saved. |
| `tools.folder.refused` | ERROR | The tools cannot start, because one of their folders is no folder, leads out of the tools folder or could not be looked at. |
| `tools.folder.test_file_not_removed` | WARN | The folder of tools.json can be written to, but the test file in it could not be taken away again. |
| `tools.folder.writable_by_others` | WARN | Another account can write to this folder, so it can replace a program this server runs. |
| `tools.folder.writers_unknown` | WARN | Who else can write to this folder could not be found out, and an account that can may replace a program this server runs. |
| `tools.job.cancelled` | INFO | A job was stopped. |
| `tools.job.failed` | WARN | A job failed, and its entry in the list of jobs says why. |
| `tools.job.timed_out` | WARN | A job took too long and was ended. |
| `tools.kept_version.unusable` | WARN | A version that was kept from before could not be put to use either. |
| `tools.link.moved` | INFO | The tools folder was moved, and as many commands as links says lead to it again. |
| `tools.link.not_created` | WARN | The command of a program that this app needs could not be linked in bin/, and the app itself does not need the link. |
| `tools.link.not_durable` | WARN | The commands lead to the new folder, but after a crash they may lead to the old one again. |
| `tools.link.not_moved` | WARN | A command still leads to the folder the tools were in before. |
| `tools.list.edit_unusable` | ERROR | tools.json can no longer be used, and the last version of it that was good counts until it is repaired. |
| `tools.list.folder_gone` | WARN | tools.json is gone with all else in its folder, so the list from before stays in use. |
| `tools.list.not_durable` | WARN | tools.json is saved, but the disk did not confirm it. |
| `tools.list.readable_by_others` | WARN | Another account can read tools.json, whose commands can hold a secret. |
| `tools.list.unusable` | ERROR | tools.json cannot be used, and nothing is installed, changed or removed until it is repaired. |
| `tools.list.usable` | INFO | tools.json can be used again. |
| `tools.list.version_not_recorded` | ERROR | The version to go back to could not be written to tools.json. |
| `tools.list.word_unknown` | WARN | tools.json has a word that is not known here, which is passed over and lost when the file is next saved. |
| `tools.lock.unavailable` | WARN | This file cannot be locked, so two servers that share its folder do not wait for each other. |
| `tools.overlay.left_out` | ERROR | A file of this app that adds to the list of tools could not be used and is left out. |
| `tools.overlay.tool_unknown` | WARN | A file of this app describes a tool that the list does not have, and the entry is left out. |
| `tools.overlay.version_ignored` | WARN | A file of this app holds a tool at a version of a form that its source does not use, so the tool is not held. |
| `tools.reconcile.not_queued` | WARN | tools.json has changed, but the job that follows it could not start. |
| `tools.refusal.not_recorded` | ERROR | That a version failed its check could not be saved, so a later update may try it again. |
| `tools.repository.moved` | WARN | The repository of a tool has moved and is looked up at its new place, so the entry that names the old one is out of date. `moved_to` is the new place. |
| `tools.search.not_filtered` | WARN | tools.json cannot be read, so a search also shows tools that are already in it. |
| `tools.server.unusable` | WARN | An installed language server does not work, and its row among the installed tools and the output of the job say why. |
| `tools.server_check.failed` | WARN | A language server could not be checked. |
| `tools.server_check.folder_not_removed` | WARN | The temporary folder of a check could not be deleted. |
| `tools.server_check.not_queued` | WARN | The check of the language servers could not start. |
| `tools.server_check.timed_out` | WARN | A language server did not answer in time, which does not mean that it is broken. |
| `tools.signature.unknown` | WARN | GitHub could not be asked who built a download. |
| `tools.update.not_queued` | WARN | The update of the tools could not start. |
| `tools.version.age_unknown` | WARN | A version is chosen for a first installation although its source does not say since when it is out. |
| `tools.version.file_missing` | WARN | The newest release has no file for this machine, so it is passed over. |
| `tools.version.refused` | WARN | A version failed its check and is not installed. |
| `tools.version.time_not_recorded` | WARN | The time of an installation could not be saved. |
| `tools.version.waits_for_person` | WARN | A new version is left out until somebody asks for this tool by its name, because it has no signature of the publisher's own build, as the one before had, or because another repository that has the name now signed it. `to_take_it` is the call that takes it. |

## The installer for one program

These lines come from [`pin`](pin.md).

| Name | Level | What it says |
| --- | --- | --- |
| `pin.archive.verified` | INFO | The download has the checksum this app expects. |
| `pin.cleanup.done` | INFO | Versions that are no longer needed are deleted. |
| `pin.cleanup.failed` | WARN | A folder that is no longer needed could not be deleted. |
| `pin.cleanup.not_durable` | WARN | Versions that are no longer needed are deleted, but the disk did not confirm it. |
| `pin.cleanup.skipped` | WARN | Versions that are no longer needed are not deleted, because the folder they are in could not be read. Or: Folders that are no longer needed are not deleted, because the one they are in could not be opened. |
| `pin.cleanup.unfinished_removed` | INFO | What unfinished installations left is deleted. |
| `pin.folder.kept` | WARN | A folder that is no complete version is left alone, since it may be somebody's own. |
| `pin.folder.moved_aside` | WARN | A folder that is no complete version stood in the place of the wanted one and was moved aside unchanged. |
| `pin.install.done` | INFO | The app's own program is installed. |
| `pin.install.failed` | WARN | The app's own program could not be installed, and any version from before is left as it is. |
| `pin.install.given_up` | ERROR | The app's own program could not be made ready and is not tried again before the next start, but a version that is put there by hand can be used after a new scan. |
| `pin.install.notice` | INFO | The app has a notice about the program that is being installed. `notice` is its text (`Config.Notice`). It comes at the start of each installation. |
| `pin.install.retry_scheduled` | WARN | The app's own program is not ready yet, and this is to be tried again after a wait. |
| `pin.install.skipped` | WARN | The wanted version is not installed again, because the one on the disk could not be checked. |
| `pin.install.started` | INFO | The app's own program is being installed. |
| `pin.install.stopped` | INFO | The app was stopped before its own program was ready. An app that installs it at its start tries it again then. |
| `pin.link.created` | DEBUG | The command is linked. |
| `pin.link.failed` | WARN | The link of the command was not renewed, so it may be missing or lead to the version before. Or: The link of the command was not renewed, because what stands at its name could not be read. Or: The link of the command was not renewed, because a left-over link could not be deleted. |
| `pin.link.folder_unusable` | WARN | The folder of the app's own program could not be opened, so its link is not renewed, which the app itself does not need. Or: The folder for links could not be made or opened, so the command is not linked, which the app itself does not need. Or: The folder for links could not be read, so the command is not linked, which the app itself does not need. |
| `pin.link.name_taken` | WARN | The command is not linked, because something else has its name. |
| `pin.link.not_durable` | WARN | The command is linked, but the disk did not confirm it. |
| `pin.lock.waited` | INFO | Another server worked in the same folder, so this one had to wait. |
| `pin.old_link.cleanup_skipped` | WARN | No old link is removed, because the folder for links could not be read and an old folder may be the same one. |
| `pin.old_link.kept` | WARN | The links in a folder used before are left alone, because it could not be opened. Or: The links in a folder used before are left alone, because it could not be read. Or: The old links in a folder are left alone, because it could not be read. Or: An old link is left alone, because it could not be read, and may lead nowhere. |
| `pin.old_link.not_durable` | WARN | Old links are removed, but the disk did not confirm it. |
| `pin.old_link.not_removed` | WARN | An old link could not be deleted and may lead nowhere. |
| `pin.old_link.removed` | DEBUG | An old link is removed. |
| `pin.old_link.same_folder` | DEBUG | A folder for links used before is today's folder, so nothing is removed there. |
| `pin.setting.failed` | WARN | A setting of the app's own program could not be made, so a part of the app may not work as it should. |
| `pin.setting.refused` | ERROR | A setting that the app needs could not be made, so its own program does not count as ready. |
| `pin.state.not_saved` | WARN | The state could not be saved, which is needed for finding faults only. |
| `pin.state.sweep_failed` | WARN | Left-over files beside the saved state could not all be deleted. |
| `pin.version.active` | INFO | This version was chosen as the one to run. |
| `pin.version.mismatched` | ERROR | A program answers with another version than the one installed in its folder, so it was replaced since, and the folder is to be deleted. |
| `pin.version.missing` | ERROR | The app has no version of its own program that it can use, so it is not ready until it has one. |
| `pin.version.no_answer` | WARN | A version does not answer when it is started, so it is not used. |
| `pin.version.not_checked` | WARN | A version could not be checked, so it is not used and its folder is left as it is. |
| `pin.version.not_counted` | WARN | A version from before does not answer, so it does not count as the one to fall back on. |
| `pin.version.other_used` | WARN | A version from an earlier installation takes its place, because the wanted one could not be installed or checked. |
| `pin.version.time_not_recorded` | DEBUG, WARN | The folder with the versions of the app's own program could not be opened, so when this one was last used is not saved. Or: When this version was last used could not be saved, so an older one may be kept in place of the last. |
