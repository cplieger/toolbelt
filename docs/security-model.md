# Security

This page describes what the engine checks before it installs or runs a tool, and what it trusts. It is for a developer deciding how to deploy a server that embeds toolbelt.

## Checksums

An `aqua:` artifact is checked against the checksum source its registry definition declares, such as an upstream `checksums.txt`. When a declared checksum cannot be fetched, read or matched, the install is refused, and there is no fallback to an unverified install.

A definition can declare no checksum, or its upstream can have turned checksums off. If the file belongs to a GitHub release, the engine then asks GitHub for the SHA-256 it computed when the file was uploaded, and refuses a download that differs. This finds a damaged or swapped download. It does not find a file that somebody with access to the publisher's account put there. A file that GitHub holds no digest for, such as one from before June 2025, installs unverified, and so does a file from another site or one GitHub could not be asked about. The engine logs a warning and records `"checksum": "unverified"` in `tools-state.json`.

Some publishers offer a checksum that the registry does not mention. The catalog compiler adds it for Node.js, Go, Docker, Blender, Crossplane, dbt Fusion, SonarScanner and the SonarQube CLI, for the versions that have one. Go 1.6 and older have none, so their install is refused. The published catalog carries these additions, so an app gets them with its next catalog refresh.

A file from a GitHub release is also asked about: did the publisher's own build make it? Many publishers let GitHub sign what their build made. The engine asks GitHub for that signature before it unpacks the file, and checks with Go's own packages that it comes from a build of that repository and is for this very file. The row then says `"provenance": "attested"`.

- A file that somebody uploaded by hand, with a stolen key for example, has no such signature. The exception is another file that the publisher's own build made, such as an older one under a new number.
- When a new version has no signature and an earlier one in use had one, an update of all tools leaves it out. A file from another site than GitHub has none. It asks again after a week. `last_error` and one line of the log say why. An update that names the tool takes it, because publishers do change how they build.
- The same holds for a signature of another repository that has the name now. GitHub gives a name that was given up to whoever asks for it, so the engine remembers the number of the repository.
- A signature that this version of the engine cannot judge, for example after Sigstore changed its certificates, counts as none. One that contradicts what GitHub says of it, because it names another repository or another file, is refused, whoever asks.
- When GitHub does not answer, a tool with a signed version waits for the next start. Every other tool is installed.
- It does not help against somebody who changes the publisher's code and lets the real build run. Whoever ran code once in the publisher's build can also have kept the key they got there, and sign files with it later. Sigstore's public log would show that, and the engine does not ask it.
- The two certificates of Sigstore's authority are part of the engine. If that authority were ever withdrawn, an older version of your app would go on trusting it.

The question costs up to two of the 60 requests an hour that GitHub allows without a token, once a third, and only for a file that is about to be installed.

The definition names the algorithm: SHA-256, SHA-512, SHA-1 or MD5. Some upstreams publish only SHA-1 or MD5 digests. Those still catch a corrupt or swapped download, but a collision can be crafted for either, so they protect less than the SHA-2 pair. An algorithm outside these four fails the install of an explicit version before anything is fetched. Adding a tool without a version first fetches its latest version, then fails the same way. The definition's `file_format` says how to read the checksum file. `raw` takes the whole file as the digest. `regexp` takes the first capture group of `pattern.checksum`, on the last line whose `pattern.file` capture is the asset's name. With no `pattern.file`, every line that matches must give the same digest. Without a format, the engine reads a file that holds a single digest, or finds the asset's line in a `sha256sum`-style or BSD-style list by the whole file name. A line naming the asset under a directory, such as `linux-amd64/tool`, counts only when no line names it exactly, and only when every such line gives the same digest. When what it reads is not a hex digest of the algorithm's length, the install fails without quoting the file.

A `release:` install checks the release's own checksum file when the release publishes one. A release without one is handled like a definition that declares none.

For [the app's own tools](how-it-works.md#the-apps-own-tools), your app states the SHA-256 itself. The engine compares the download with it before it unpacks anything, and asks for no checksum file.

## Install checks

The engine checks an install by running it, not by looking for the file. The recorded binaries must exist, and an executable one must answer when run. With `version_args`, the answer must carry the recorded version as a whole number: a longer one (`1.2.30` or `11.2.3` for `1.2.3`) does not count, and text after it, such as `-rc1`, a commit hash or a platform, is not read. The install asked for that exact version, so the check catches a different binary, not a label in a free-text banner. A path into the tool's own install folder is not read either, because that folder is named after the version, and a program that crashes often names the file it crashed in. A binary that is cut short, built for the wrong architecture or at the wrong version counts as not installed and is installed again. A check's result is reused until the binary changes, and a replacement counts as a change even when it keeps the old file's size and modification time. A recorded binary that is present but not an executable file, such as a regular file without an execute bit, is not run: it counts as installed by its presence, and the engine logs a warning.

Two kinds of install have nothing to run. A Debian package counts as installed when dpkg reports it installed for the host's own architecture, or for every architecture, because that is the copy apt installs for a bare package name. A pinned package counts only at its pinned version. An npm package with no recorded binary whose `package.json` declares none by npm's own rules, such as a shared config, counts as installed when that `package.json` carries the recorded version. A `pip:` tool is checked again whenever its Python interpreter's file changes, and one whose interpreter is gone, or lies outside `python/interpreters` under `ToolsDir`, counts as not installed and is installed again, though its launcher file has not changed.

The same check runs as the last step of an install, and an install that it does not count as installed fails, with the check's reason as the recorded error. The engine also runs it on a downloaded version, from an `aqua:` or `release:` source, before that version replaces the previous one. A version that fails there leaves the previous one in use. An entry whose `probe` names another tool's command skips this first check. A binary the system refuses to start is one such failure. Exit status 126 or 127 counts as a refusal, except when the answer repeats the option as it was given, as `skaffold` does. A shell's status for a program that died of a fault, such as a segmentation fault, counts as one too. The loader's own message goes into the error, so it names a missing library. Any other non-zero exit is still an answer, because a tool that does not understand `--version` has still shown it can run. The check of a downloaded version has one exception: when the installed version ends the same command without an error, a new one that ends it with an error is refused, since that is what a crash looks like. An answer that names the argument, such as `unknown flag: --version`, is taken for a tool that no longer knows it. A tool that gives no answer within 10 seconds fails the install. A binary that answers its `version_args` with another version fails the install too, so an entry whose `version_args` do not print the version shows that as its error. The last check runs after the state is recorded and before old versions are pruned, so when it fails, the previous version is still on disk.

npm, uv, cargo and go install over the version in use, so the new one can only be checked afterwards. The engine judges it by the same rules, against the answer the old one gave just before. When it fails, the engine installs the old version again in the same job. The job still fails and says both. If the old version cannot be installed at that moment, the row names it all the same, and the next start tries it again.

A version that failed its check leaves the row at the version in use, a pinned row too, with the reason in `last_error`. The exception is an `aqua:` or `release:` entry whose `probe` names another tool's command: it is checked only afterwards, and the new version stays. An update of all tools passes over it for a week, since it would fail at every start again, and takes a newer version as soon as there is one. An update of that one tool tries it at once, and so does a change of its `version_args`, `probe`, `python` or `allow_scripts`.

## Writing to disk

Every extracted file and the staging directory are flushed to disk before the rename that publishes a version. The parent directory is flushed after it, and the state file before any replaced version is pruned. A flush failure, a full disk included, fails the install and leaves the previous version live, unless putting the previous directory back also fails, as the next paragraph describes.

Downloads are capped at 1 GiB. A download is ended when nothing comes for a minute, and tried once more. A slow one has the 30 minutes of its job. A download that the end of the app cut short is deleted at the next start. Archive extraction refuses a symlink that points outside the install tree. Installs land in versioned directories. A reinstall of the same version moves the live directory aside before it renames the new one in, so the tool is absent between the two renames, and a failed rename or flush puts the previous directory back. A failed restore is part of the install's error, and the next install of that version restores the kept copy before it starts.

The engine asks for directories that only its own account can write, and leaves an existing directory as it is. Another account that can write to one of its folders can replace a program it runs. `New` warns about that and starts, as [The two folders](configuration.md#the-two-folders) describes. It cannot see a filesystem that decides access by something other than the mode and the access-control list, such as a CIFS mount with `noperm`.

## Network

Every fetch the engine makes itself, except the GitHub and GitLab API reads described below, goes through a client that allows only public IP addresses, checked when the connection is made, and only port 443, with its own redirect policy. With `Config.Proxy` set, the engine connects to the proxy at whatever address and port it names. The engine still resolves the destination itself, checks it the same way, and asks the proxy for a tunnel to the checked IP address, never to the name, so a proxy that admits destinations only by host name refuses it. The connection to the destination is TLS inside that tunnel, so the proxy sees neither a credential nor the request, unless the system roots trust a certificate authority the proxy uses to intercept TLS. A proxy failure in a job's error or in pin's `LastError` names only a fixed reason, never the proxy's address, URL or password. The engine retries a transient failure and respects a rate limit through [cplieger/go/httpclient](https://github.com/cplieger/go/tree/main/httpclient), and its retry log lines name a failure by its cause and status alone. A failed request's error renders fixed text, but `errors.As` can still recover an error under it that holds an upstream's own words, such as net/http's parse error for a malformed header line: redact such a value before you log or show it.

`Config.Proxy` covers the engine's own fetches: these, and the anonymous GitHub and GitLab reads below. apt and the package managers the engine runs read their own proxy settings from the environment and their own configuration, and go direct without them. Pin's archive download takes `pin.Config.Proxy` and goes through the same address check, on every redirect too, and the pinned SHA-256 then decides what it installs. An archive host on a private address or another port, a mirror on your network included, is refused. Pin makes one request per download and reads no `Retry-After`: `EnsureWithRetry` repeats a failed install with its own backoff.

The GitHub and GitLab API reads, a version lookup and a release's asset listing, go through [forgeapi](https://github.com/cplieger/forgeapi). With `Config.GitHub` or `Config.GitLab` set, they go through the client you pass, which carries your credential and your proxy settings, and the engine sends that client no token of its own. When the forge refuses that credential with status 403, the engine reads once more without one, since an organization can refuse a credential and still show its public repositories to everybody. That read goes through an anonymous client of the engine, which takes `Config.Proxy` and not your client's proxy, and dials direct when `Config.Proxy` is nil. Without one, the engine opens an anonymous forgeapi client for github.com or gitlab.com itself, on the first read, and keeps it. That client uses forgeapi's own transport, which allows only public addresses, port 443 and redirects within the API origin, and verifies the peer against the system roots. forgeapi refuses an answer to these reads over its 8 MiB bound, on your client or the engine's.

The GitHub and GitLab reads on the engine's own anonymous clients name their host in the tunnel (api.github.com, gitlab.com), so the proxy resolves those two names. TLS verification of that name against the system roots is what holds the destination, and the clients carry no credential. A proxy that needs a login cannot serve them, so pass a client of your own.

`Config.Proxy` is asked when that client opens. A failure of the function, an empty URL or a proxy URL with a login fails that read with a fixed reason, and a URL forgeapi refuses fails it with forgeapi's own reason. Neither dials direct, and the next read asks again.

The engine does not run the GitHub CLI or read `GH_TOKEN` or `GITHUB_TOKEN` to find a token. A login made with `gh auth login` does not reach the engine. No fetch other than these reads carries a credential, a catalog refresh from an `api.github.com` URL included.

Without a credential, GitHub allows 60 API requests an hour per IP address, shared with everything else on that address. When a limit stops a read, `ForgeRateLimitOf` reads from the engine's error which forge it was, whether the client sends a credential and whether it was GitHub's secondary limit. It also gives a time to try again, when one is known. [How toolbelt works](how-it-works.md#jobs) shows how a failed job reports it. The latest `node` and `go` versions come from nodejs.org and go.dev, so those two need no GitHub request.

## The manual source

A `manual` entry runs a bash script by design. It is an escape hatch for a volume with one user, and it carries the same trust as editing the manifest. A downloaded catalog cannot supply one, or any other command: the engine refuses a fetched or cached catalog that carries a command, as [the catalog](catalog.md#runtime-refresh) describes.

## Processes the engine starts

Every command the engine runs, whether a package manager, a `manual` script, `apt-get`, `apt-cache`, `apt-mark`, `dpkg`, `dpkg-query` or an install check, starts in its own session and process group, with stdin on `/dev/null`. The exception is the `xz` or `zstd` process that decompresses a download. It reads the archive on stdin, gets `PATH` alone of your server's environment and a limit on its memory, and has a process group of its own. When its unpack stops early, the engine kills that group.

When a command exits or its job is cancelled, the engine signals the command's original process group: SIGTERM, then SIGKILL once the grace runs out, 2 minutes for a command that changes the disk and 2 seconds for a query or an install check, or as soon as the `ctx` of an `Engine.Shutdown` ends while a command the engine started still runs. A cancelled `apt-get install` is stopped another way, as [How toolbelt works](how-it-works.md#jobs) describes: SIGINT to `apt-get` alone, SIGTERM to the group once apt-get has exited, and SIGKILL to the group 2 minutes after the cancel. A `manual` script or a package's install hook therefore cannot keep a process running inside the group after its job. A process that leaves the command's session or group, with `setsid` or `setpgid`, is not ended with its job. It cannot hold the job either: the job still finishes, because the engine stops reading the command's output 2 seconds after the group is gone, and a query whose output was cut fails. The engine leaves the command's first process unreaped until it has finished signalling the group, so the group's number cannot pass to another process while the engine signals it. Run your server under an init that reaps orphaned processes (tini, `docker run --init` or compose `init: true`): without one, the zombie of each process the engine ends after its command exited stays in your container.

Two host settings are preconditions, because the engine does not detect them:

- Your server's process must not ignore SIGCHLD or reap children it did not start, with `SA_NOCLDWAIT` or a `wait` on any child. Either one breaks Go's own `os/exec` too. The engine then cannot tell when a command exited: its commands fail with a `waitid` error, and it may signal a process group number already passed to another process.
- `/proc` must be mounted without `hidepid`, unless your server runs as root. The engine finds the processes left in a command's group by reading `/proc`. Under `hidepid`, a server that is not root cannot read the processes of another user ID. Under `hidepid=1`, it can list such a process but not read it, so it cannot tell whether a group has ended: each command then waits out its grace, the group gets SIGKILL, and the command fails with the read error. Under `hidepid=2`, such a process is hidden, so a member that switched to another user ID counts as ended and is left running with no error.

The engine signals only process groups it created, so it never needs more privilege than the account it runs as, and the same rules hold when your server runs as a non-root user. A member of the group that switched to another user ID, such as a helper that drops to another account, is out of that account's reach: the engine cannot signal it, and once the grace runs out the command fails with an error naming it and `operation not permitted`.

A command the engine starts sees a short list of your server's environment variables, not all of them. It has these names, where your server sets them:

- For every program: `PATH`, `HOME`, `USER`, `LOGNAME`, `SHELL`, `TMPDIR`, `TZ`, `TERM`, `LANG`, `LANGUAGE`, the 13 standard `LC_` variables, `XDG_CACHE_HOME`, `XDG_CONFIG_HOME`, `XDG_DATA_HOME`, `XDG_STATE_HOME` and `XDG_RUNTIME_DIR`.
- For the network: `HTTP_PROXY`, `HTTPS_PROXY`, `NO_PROXY` and `ALL_PROXY`, in capital or small letters, `SSL_CERT_FILE`, `SSL_CERT_DIR`, `NODE_EXTRA_CA_CERTS`, `CURL_CA_BUNDLE` and `REQUESTS_CA_BUNDLE`.
- For an image that needs them to start programs: `LD_LIBRARY_PATH`, `LD_PRELOAD`, `NSS_WRAPPER_PASSWD` and `NSS_WRAPPER_GROUP`.
- For apt alone: `APT_CONFIG`.

Package managers, `manual` scripts and install checks see these too:

- For Go: `GOPROXY`, `GOSUMDB`, `GOPRIVATE`, `GONOPROXY`, `GONOSUMDB`, `GOINSECURE`, `GOFLAGS`, `GOTOOLCHAIN`, `GOCACHE`, `GOMODCACHE`, `CGO_ENABLED`, `CC` and `CXX`.
- For npm: `NPM_CONFIG_REGISTRY`, `NPM_CONFIG_CACHE`, `NPM_CONFIG_USERCONFIG` and `NPM_CONFIG_CAFILE`, in capital or small letters.
- For Python and Rust: `UV_CACHE_DIR`, `UV_DEFAULT_INDEX`, `UV_INDEX`, `UV_INDEX_URL`, `UV_PYTHON_INSTALL_MIRROR`, `PIP_INDEX_URL`, `CARGO_HOME`, `RUSTUP_HOME`, `RUSTUP_TOOLCHAIN`, `RUSTUP_DIST_SERVER` and `RUSTUP_UPDATE_ROOT`.

If a registry or a `manual` script needs another variable, such as `NETRC` or a token, name it in `Config.InstallerEnv`. The engine's own values, such as `GOBIN`, win over yours, and apt sees no variable you name. `xz` and `zstd` see `PATH` alone of your server's environment.

The address of a proxy or a registry can hold a password. It is passed on, because the installer has to use it. Every other secret in your server's environment stays out of what an installer sees at its start. That does not stop a script that looks for secrets: it runs as your server's user, who can read the environment of your server's own process.

The engine never repairs dpkg. When apt refuses an install because an earlier dpkg run was interrupted, the job fails with `tool_dpkg_interrupted`, and running `dpkg --configure -a` is left to an operator.

## Install scripts of npm packages

An npm package can bring a script that npm runs while it installs the package, and so can each package it depends on. Such a script has every right of your server. The engine tells npm to run none of them.

Few tools need theirs. When a package of a tool had such a script, the tool's inventory row lists its name in `skipped_scripts`, and the job's output says so. If the tool then does not work, set `allow_scripts` on its entry, and the engine installs it again with every script of its packages. The published catalog and your overlays cannot set it.

This covers npm's scripts alone. The engine's install check starts the tool once, right after the installation, and from then on its code has the rights of whoever runs it.

A package that comes from a git address is built by its `prepare` script. It does not run either, so such a package can arrive unbuilt, and `skipped_scripts` does not name it. npm 10 before 10.9 runs that one script all the same.

## Job output

A job's output holds the lines its package managers and `manual` scripts print, along with the engine's own messages. When a command fails, the job's `error` and the tool's `last_error` include text from that command. For a failed installer, the engine joins its captured output into one line and keeps up to the last 500 bytes of it. What `xz` and `zstd` print is left out: an archive they cannot read is called corrupt. A job that fails to install several tools lists each tool with its error.

The text an installer prints can name absolute paths on your server, inside `ToolsDir` or outside it. It can name the hosts and proxies an installer reached, and any value an installer prints. An installer sees the variables [Processes the engine starts](#processes-the-engine-starts) lists, so a script that prints one of them puts it in the job.

The engine delivers and keeps that text in these places:

- During a job, `Config.OnJobOutput` receives batches of its output lines. The engine cuts a line longer than 4 KiB, and it drops lines from a batch that would pass 256 KiB.
- The engine keeps each job's last 500 output lines, within 256 KiB. `Jobs` and `GET {prefix}/jobs` return them as `output_tail` for the running job and for up to 10 finished jobs.
- `Wait` returns its job's final view with the same lines. A `Wait` that starts after its job ended still finds one of the last 40 finished jobs. All of this stays in memory until newer jobs replace it or the engine stops.
- `Config.OnJobChanged` receives each failed job's view with its `error`.
- `Inventory` and `GET {prefix}` return `server_error` for a language server that cannot serve, with up to 300 bytes of what the server printed or answered. It stays in memory until the server is asked again or the engine stops.
- `Inventory` and `GET {prefix}` return `last_error` for a tool whose install failed. `ConfigDir/tools-state.json` keeps it across restarts. A later failure replaces it, and an install job clears it when it installs the tool or finds it already installed.

Give the job and inventory reads only to users who may see installer output. If you bind `httpapi.Routes()` with an access rule per route, apply that rule to `GET {prefix}/jobs` and `GET {prefix}`. Apply it also to any events your app sends from the two callbacks. For other users, serve views and events without `output_tail`, `error`, `last_error` and `server_error`, and do not forward the output batches.

When a callback logs a job view or an output batch, your log holds installer text. Your app decides how long it keeps its logs, events and copies of job views. Apply the same access rule to them, to `tools-state.json` and to its backups.

The engine's logger never receives an installer's output, or what a language server printed. A failed command's log reason resolves to the command's operation and a fixed failure class, plus its exit status when it exited. The standard `slog` handlers resolve that reason. A handler of your own must call `Value.Resolve` on it too, or it writes the error's full text.

Toolbelt's own lines and errors leave out URLs beyond their scheme and host, and credential provider errors. An error that refuses a value from a request, the catalog, a registry, a release or an archive names where the value failed, such as `checksum.algorithm`, `declared file files[0]` or `entry 12`, never the value. A value that passed its own check, such as a tool name, a version or a package name, can be named, and so can a value your app set in `Config` or `pin.Config`. The engine removes control bytes and terminal escapes from catalog text, from each output line and from the command output in its errors.

The engine's own errors, install-check reasons, job messages and log lines name a file by its base name or by its path relative to `ToolsDir`, `ConfigDir` or the pin root, never by an absolute path. They name an operating-system failure by its reason, such as `permission denied`. A failure on a file in an error your code reads through `Job.Err`, `EnsureInstalled` or another method matches its errno and its sentinels with `errors.Is`. `errors.As` reaches the `syscall.Errno` of the failure its text names, when it has one, but neither a path error nor a filesafe refusal that holds a name.

## Binaries the engine runs

The engine starts system binaries by absolute path from `/usr/bin` and `/bin`, never through `PATH`. They are `xz` and `zstd` to decompress those two formats, `bash` for `manual` scripts, and `apt-get`, `apt-cache`, `apt-mark`, `dpkg` and `dpkg-query` for `apt:` entries. A missing one fails the install that needs it. The engine reads zip, tar, gzip and bzip2 itself. `pin` starts `xz` and `zstd` the same way for a `.tar.xz`, `.txz` or `.tar.zst` archive.

This matters because the engine's own `bin/` comes before the system directories on `PATH` and lives on the volume. A `PATH` lookup would let a file written there replace those binaries on paths the engine runs with no user present, and as root for the apt binaries.

The protection is limited. If your server runs as root, it can still replace files in the system directories, which belong to root, so a fixed path is not unforgeable. What changes is persistence. A file placed in the system directories disappears with the container, while one placed in the tools tree stays on the volume and runs again each time your server calls `Reconcile` at startup.

The apt binaries get the trusted directories added in front of the `PATH` they inherit, so a Debian maintainer script can still rely on `/usr/sbin`. `xz` and `zstd` get the trusted directories alone, and they only decompress: they read the downloaded file on stdin and write to the engine on stdout. A `manual` script keeps the tools tree first, because reaching the installed tools is what it is for.

## Unpacking archives

The engine unpacks an archive itself, from the same open file it checked the checksum against, so the bytes it unpacks are the bytes it verified. Every entry is written inside the version's directory, and the archive cannot grant more than a plain file:

- An entry whose name is absolute, climbs out with `..`, or passes through a symlink is refused, even a symlink that stays inside the tree.
- A symlink is kept only when its target is a relative path that cannot leave the tree, whatever is created later. A hard link is kept only when it points at a regular file already unpacked.
- Device nodes, FIFOs and other special files are refused.
- Files belong to the account the engine runs as, never the owner recorded in the archive, which is the account that built the release and can belong to another account on your host.
- Setuid, setgid and sticky bits are dropped. A file keeps at most `0755`, and directories are `0755`.
- One archive can unpack at most 16 GiB and 250,000 files, links and directories. The engine counts the file list of a zip archive before it reads it, so a list of millions of empty entries is refused before it fills the memory. `xz` and `zstd` get at most 1 GiB of memory for their dictionary, and 64 MiB beside it. A download is limited to 1 GiB.

A refused archive fails the install, and the previous version keeps serving. A refused entry is named by its number, such as `unpack: entry 12: the name leaves the destination`. The count starts at 1 in the order the archive lists its members, and a tar's long-name and extended-header records belong to the member they describe. A failure to read the archive and an exceeded limit, such as `unpack: input exceeds max_entries of 250000`, are reported for the archive as a whole.

## Binaries the engine installs

Before it links an artifact, npm or pip tool into `bin/<name>`, the engine needs that entry absent or a link into its own `opt/`, `own/`, `npm/` or `python/` tree, and refuses anything else by name. go, cargo and `manual` installers write their binaries where their own tool puts them, so this check does not cover them: a `go install` with `GOBIN` set to `bin/` overwrites a file of that name.

A tool the engine installs and then runs itself, `npm`, `uv`, `cargo` or `go`, is still found through the tools tree. Publishing it there is the point, and an absolute path would name the same writable file.

Nothing separates the engine from a shell command running beside it as the same user. On a volume where someone else holds a shell as that user, those binaries are theirs to replace. The engine is built for a volume with one user.

## Pinned releases

The `pin` package warns when another account can write to its folder, and goes on, as [Who else can write to the folder](pin.md#who-else-can-write-to-the-folder) describes. It never changes the permissions of a folder it did not make. Each archive is checked against the pinned SHA-256 and unpacked from the same file, with the rules above and pin's own limits of 3 GiB and 20,000 files, links and directories. What an install error names is in [Archives](pin.md#archives).
