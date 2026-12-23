# Installing a pinned release with pin

The `pin` package installs one upstream release at a version and SHA-256 you pin, keeps it running across restarts and keeps the previous version as a fallback. This page is for a developer whose server must ship a binary it cannot bake into its image, such as a proprietary CLI, and run that binary as the server's own user.

`pin` is separate from the engine. A program that imports only `pin` links none of the engine's third-party modules. It links `github.com/hashicorp/go-version`, and the `golang.org/x/net` and `golang.org/x/text` packages that `httpclient`'s proxy support uses.

## What a start does

`Manager.Ensure` runs these steps in order, and `EnsureWithRetry` repeats it for `MaxAttempts` attempts, 4 by default. The step between attempts starts at 30 seconds and doubles up to 10 minutes, and each wait is a random duration between half the step and the whole step.

1. It checks who can write the versions directory, `<Root>/<Name>-versions`, and every directory above it. On a first start, when the versions directory does not exist yet, it checks the nearest directory above it that exists. It creates the versions directory only when that passes, and then checks the versions directory itself. A refusal ends the operation, and so does one the install's own check finds later, so nothing on the tree is activated or run. When the versions directory cannot be created, the operation ends with that failure.

   Before the versions directory itself passes, nothing on the volume is listed, deleted or written but the directories a first start creates. Those stay when the versions directory then fails.
2. It removes the version directories an interrupted install left, once it has read that they are incomplete. A directory it cannot read is kept, and so is one that is gone or replaced while it reads it. One another user can write is kept too, since that user could have removed what it lacks.
3. It picks the version to run. That is the pinned version when its directory is complete, else the most recently activated other complete version. Each candidate's binary must answer `ProbeArgs` with the version its directory claims. A directory whose binary answers another version was replaced after it was installed, so it is logged as an error and removed.

   A directory `pin` cannot inspect is logged and neither activated, replaced nor removed. That is one where a read fails, unless a lookup in the directory itself finds the file absent, or where the system refuses to start its binary. A binary the system rejects as not executable (`ENOEXEC`) has answered, so its directory is excluded like one whose probe fails.
4. When the pinned version is not usable, it installs it. When the pinned version's directory could not be inspected, nothing is installed over it, a usable older version serves and `Ensure` returns the failure. The archive is downloaded to an unlinked file, its SHA-256 is checked against `Digests`, and it is unpacked from that same file. The download runs outside the steps, so `Rescan` does not wait for it. Once it ends, `Ensure` checks the versions directory again and picks again, as in steps 1 and 3, and installs the download only when the pinned version is still not usable. A directory it could not inspect before the download stays uninspected.

   Nothing in the unpacked archive runs. The binary is first moved into the new version directory, which must pass the same check with every directory above it, and the binary itself must be private to the process. There, with only the binary in its directory, it must answer the probe with the pinned version and pass every `Required` assertion. Only then is the directory renamed into place, and `Ensure` succeeds only when that version is the one selected next.
5. It runs every assertion against the selected binary, publishes the convenience link in `LinkDir` and removes old versions.

`Ready` is true only when a version is active and this process ran every `Required` assertion against that binary. An assertion's effect lives in the program's own settings, so a result remembered from an earlier start does not count. `Ready` returns a `Reason` when it is false, and the wording you show your users is yours.

`Rescan` repeats steps 1, 3 and 5 without downloading, so a version an operator restored by hand is picked up without a restart. On a first start it creates the versions directory too.

`Ensure` and `Rescan` take turns on the versions directory, and the readers, `Ready`, `Version`, `Path`, `PathEntry` and `PathEnv`, never wait for them. Two `Ensure` calls at once may each download the archive and ask `Config.Proxy` at the same time. When the first installs the pin, the later one finds it usable in its second pass and installs nothing. The log lines of a turn reach `Config.Logger` once it ends, and `Config.Proxy` is asked only during a download, so a log handler or a proxy function may call the manager. A handler must not hold a lock its own `Handle` takes while it calls the manager, since the call's own lines can reach it before the call returns.

## Assertions

An `Assertion` is a command run against the binary with a 10-second limit, such as `settings app.disableAutoupdates true`. A failing `Required` assertion withholds readiness, and before publication it refuses the install. Any other assertion only logs a warning. `New` refuses a config with no `Required` assertion.

Declare the setting that stops the program updating itself, or the cheapest command that must succeed against a working install. An assertion's `Name` appears in errors, `LastError` and log lines, so make it a label, never a path or a secret.

`Env` adds `NAME=value` variables to the version probe and the assertions, the commands `pin` runs against the binary, on the staged and the installed binary alike. Put a variable there that the binary must see in every process that runs it, such as one that stops it updating itself, and set the same variable on the commands your server runs. `New` refuses an entry that sets `PATH`, because `pin` leads each command's `PATH` with the binary's own directory.

## Who may write the tree

The check passes when only root, the user the process runs as and the users in `TrustedUIDs` can change the versions directory or any directory above it. It reads each directory's owner, mode and access-control list. A sticky directory above the tree, such as `/tmp`, is accepted, because the sticky bit stops other users renaming entries in it. The versions directory itself must not be sticky and writable by others, because anyone who can create an entry there can plant a complete-looking version.

The check reads the entries a list applies to each directory itself and skips those that only pass on to what is created inside. Do not give another account an inheritable entry that grants write on the tree.

On an NFSv4 list, such as OpenZFS with `aclmode=discard`, that account can open a new file for writing as soon as it exists. That is the downloaded archive, which pin unlinks at once and never checks, and each file the unpacking creates, of which pin checks only the binary, after its mode is set. A write descriptor opened in that time keeps working after the unlink or the narrower mode.

No group can be trusted, because a group grant reaches every current and future member. Each entry in `TrustedUIDs` states that the user is already as privileged as your server. `ParseIdentities` reads such a list from an environment variable and returns how many entries it refused, never their text.

When the check refuses the tree, the operation ends there. No version on it is activated or run, the version active until then is withdrawn, and the sweep, the links, the pruning and the state file are all skipped. So is the creation of the versions directory when the directory above it is the one refused. `Ready` reports `ReasonUnavailable`, or `ReasonRetrying` while `EnsureWithRetry` has an attempt left.

The error locates the refused directory by its depth, for example `the directory at depth 3`. That is the number of components below `/` of the directory the check had reached, with every symlink on the way already followed. It names the writer, never the path. It wraps `filesafe.ErrNoCustody`, and `errors.As` gives the `*filesafe.CustodyError` with the depth, the writer and its mode.

When the refused owner or writer is a user and `TrustedUIDs` is empty, the error ends with filesafe's hint, `If that user is already privileged on this host, declare the user as trusted`. It names no setting, since `TrustedUIDs` is the one your app exposes under its own name. To name it, check for a `*filesafe.CustodyError` whose `Principal` is `filesafe.PrincipalNamedUser` while your trusted list is empty.

Each file in a version directory must also be private to the process, so an archive or a filesystem that leaves a file writable by others fails the install.

`Untrusted` is for a volume you know another host user can write. The tree must still pass the check above. Only a version this process installed from a verified archive is activated, so every start downloads the archive again.

## Versions on disk

Each version lives in `<Root>/<Name>-versions/<version>/`, holding the binary and a `.complete` file written last. A directory without it is an interrupted install and is removed at the next start. The sweep keeps one another user can write instead, with a warning at each start, because that user could have removed the file. An install still replaces the pinned version's directory in that case.

A directory whose name is not a valid `Version`, such as one holding `:`, is not a version, so it is never probed, activated or removed. The exception is a `.stage-` directory, which is pin's own staging tree and is removed at the next start too.

A directory whose `.complete` file, binary or listing cannot be read is kept and logged. So is one that is gone, or replaced at its name, while pin reads it, and the next operation reads it again. When nothing else is usable, `Ensure` and `Rescan` return that failure rather than `ErrNoVersion`. It names no path, and `errors.Is` matches the system's error.

`Version` returns the active version, `Path` the binary's absolute path, `PathEntry` its directory and `PathEnv` a `PATH` overlay that leads with it. Run `Path`, never the convenience link.

Retention keeps the active version and the most recently activated other version that would still be selected, so a bad pin falls back to the version that ran before it. A failed install removes no version that could still serve, and a directory `pin` could not inspect is never removed. Every activation sets its directory's modification time, which is the order retention reads.

The versions directory also holds `.state.json`, a record for an operator of the active version, the pin, the last error and whether the assertions passed. It is written after each operation the check passed and never read back. An `Ensure` whose caller gives up during the download leaves it as it was. Neither it nor its temps live directly in `Root`.

The convenience link `<Root>/<LinkDir>/<Name>` points at the active binary for an operator using a shell. Before `pin` reads or changes anything in `LinkDir` or a former directory, it checks that directory and every directory above it as it checks the versions directory. A link directory another user can write is refused even when it is sticky, because a name planted there would resolve in an operator's shell. When the check refuses one, its links are neither published nor removed, and a warning names it.

A missing `LinkDir` is created inside `Root` only, as a first start creates the versions directory. The links are then staged, renamed and removed through the checked directory itself, never through its name. A link this manager published under another name, such as a sidecar an older release shipped, is removed.

An entry another owner put in `LinkDir` is never replaced or removed, including one at the name the link is staged under, `.<Name>.newlink`, which then keeps the link from being published. An entry `pin` cannot examine is left alone and logged. `New` refuses a `LinkDir` or former directory inside `<Name>-versions`, where it would read as an incomplete version. Keep every link directory outside `<Name>-versions` after symlinks are resolved too. When one reaches it through a symlink, the next start removes the directory it reaches as an incomplete version and leaves the symlink dangling.

When you move `LinkDir`, list the old directories in `FormerLinkDirs`. Each activation that may write the tree removes the links this manager published there, so none is left pointing at a removed version, and leaves every other entry alone. A former directory that resolves to `LinkDir` through a symlink, in either direction, is skipped, so keeping the old name as a symlink to the new one is safe. When `LinkDir` is refused or cannot be examined, the links in every former directory are kept, since one of them could be `LinkDir` under another name.

A former directory that cannot be examined keeps its own links for the same reason. When `LinkDir` does not exist and cannot be created, no former directory can be `LinkDir`, so their links are still removed.

## Archives

`URLTemplate` must be an https URL on port 443 whose host resolves to a public IP address. The download follows only https redirects to such addresses and sends no `Referer` on one. A request that has no response within 60 seconds fails.

The format comes from the extension of the URL `New` resolves, one of `.zip`, `.tar`, `.tar.gz`, `.tgz`, `.tar.bz2`, `.tbz2`, `.tbz`, `.tar.xz`, `.txz` or `.tar.zst`. `.tar.xz` and `.txz` need `xz`, and `.tar.zst` needs `zstd`, in `/usr/bin` or `/bin` of your image. The unpacker runs it with a `PATH` of those two directories alone, as the engine does.

The archive is unpacked with the engine's own unpacker, which applies the path, link and permission rules [Security](security-model.md#unpacking-archives) describes. Pin's own limits are smaller than the engine's. One archive may unpack at most 3 GiB and 20,000 files, links and directories. Only the binary named `Name` under `ArtifactDir` is installed.

A host that resolves to a private address, as split-horizon DNS can answer, or a port other than 443, is refused before any request is sent, with an error such as `fetching the archive from prod.example.com refused: non_public_ip`. The host named is always the one in `URLTemplate`, even when a redirect was refused. A redirect whose `Location` names `localhost`, a host name with no dot, or an address that is not public, such as `https://127.0.0.1/`, is refused before any request goes there, with `fetching the archive failed at a redirect`.

The archive download dials direct unless `Config.Proxy` names a proxy. It takes the `http.Transport.Proxy` shape that `httpclient.ProxyFunc` returns, so pass the function your app builds from `HTTP_PROXY`, `HTTPS_PROXY` and `NO_PROXY`. The download asks it once per new connection with only `scheme://host:port/`, so a function of your own must decide on that alone.

Through a proxy, the download is held to the same address check, as [Network](security-model.md#network) describes, so the proxy must accept a `CONNECT` to an IP address. A failed proxy reads as a fixed reason only, such as `fetching the archive failed at the outbound proxy: dial_failed`, as [Network](security-model.md#network) also says.

A failure of your server's own filesystem during an install reads as the step and the system's reason. `errors.Is` matches the system error. For example, a full volume while the archive downloads reads `writing the archive file: no space left on device` and matches `syscall.ENOSPC`. An install error names a file in pin's tree by its path under `Root`, never by the server path an operating-system error holds, because `LastError` can reach your app's clients. The custody check's refusals name no path either, as [Who may write the tree](#who-may-write-the-tree) says.

The log lines give an install failure the same text as their `reason`, such as `syncing the installation root: input/output error`. A failure pin only logs, such as a convenience link it cannot publish, has the system's reason alone as its `reason`.

## Unsupported by design

- An archive whose release needs several binaries. `pin` installs the primary binary alone.
- Running an installer script from the archive.
- Trusting a group, or installing into a tree another user can write.
