# Installing a pinned release with pin

The `pin` package installs one upstream release at a version and SHA-256 you pin, keeps it running across restarts and keeps the previous version as a fallback. This page is for a developer whose server must ship a binary it cannot bake into its image, such as a proprietary CLI, and run that binary as the server's own user.

`pin` is separate from the engine. A program that imports only `pin` links none of the engine's third-party modules. It links `github.com/hashicorp/go-version`, and the `golang.org/x/net` and `golang.org/x/text` packages that `httpclient`'s proxy support uses.

## What a start does

`Manager.Ensure` runs these steps in order, and `EnsureWithRetry` repeats it for `MaxAttempts` attempts, 4 by default. The step between attempts starts at 30 seconds and doubles up to 10 minutes, and each wait is a random duration between half the step and the whole step.

1. It creates the versions directory, `<Root>/<Name>-versions`, if it is missing. When that fails, the operation ends with that failure. It then warns if another account can write there, as [Who else can write to the folder](#who-else-can-write-to-the-folder) describes.
2. It removes the version directories an interrupted removal left, as [Versions on disk](#versions-on-disk) describes. A directory it cannot read is kept, and so is one that is gone or replaced while it reads it.
3. It picks the version to run. That is the pinned version when its directory is complete, else the most recently activated other complete version. Each candidate's binary must answer `ProbeArgs` with the version its directory claims. A directory whose binary answers another version was replaced after it was installed, so it is logged as an error and removed.

   A directory `pin` cannot inspect is logged and neither activated, replaced nor removed. That is one where a read fails, unless a lookup in the directory itself finds the file absent, or where the system refuses to start its binary. A binary the system rejects as not executable (`ENOEXEC`) has answered, so its directory is excluded like one whose probe fails.
4. When the pinned version is not usable, it installs it. When the pinned version's directory could not be inspected, nothing is installed over it, a usable older version serves and `Ensure` returns the failure. The archive is downloaded to an unlinked file, its SHA-256 is checked against `Digests`, and it is unpacked from that same file. The download runs outside the steps, so `Rescan` does not wait for it. Once it ends, `Ensure` picks again, as in step 3, and installs the download only when the pinned version is still not usable. A directory it could not inspect before the download stays uninspected.

   Nothing in the unpacked archive runs. The binary is first moved into the new version directory. There, with only the binary in its directory, it must answer the probe with the pinned version and pass every `Required` assertion. Only then is the directory renamed into place, and `Ensure` succeeds only when that version is the one selected next.
5. It runs every assertion against the selected binary, publishes the convenience link in `LinkDir` and removes old versions.

`Ready` is true only when a version is active and this process ran every `Required` assertion against that binary. An assertion's effect lives in the program's own settings, so a result remembered from an earlier start does not count. `Ready` returns a `Reason` when it is false, and the wording you show your users is yours.

`Rescan` repeats steps 1, 3 and 5 without downloading, so a version an operator restored by hand is picked up without a restart. On a first start it creates the versions directory too.

A second server on the same `Root` takes turns with yours: each operation locks the file `.lock` in the versions directory, and the other server waits. `Ensure` and `Rescan` of one manager take turns too, and the readers, `Ready`, `Version`, `Path`, `PathEntry` and `PathEnv`, never wait for them. Two `Ensure` calls at once may each download the archive and ask `Config.Proxy` at the same time. When the first installs the pin, the later one finds it usable in its second pass and installs nothing. The log lines of a turn reach `Config.Logger` once it ends, and `Config.Proxy` is asked only during a download, so a log handler or a proxy function may call the manager. A handler must not hold a lock its own `Handle` takes while it calls the manager, since the call's own lines can reach it before the call returns.

## Assertions

An `Assertion` is a command run against the binary with a 10-second limit, such as `settings app.disableAutoupdates true`. A failing `Required` assertion withholds readiness, and before publication it refuses the install. Any other assertion only logs a warning. `New` refuses a config with no `Required` assertion.

Declare the setting that stops the program updating itself, or the cheapest command that must succeed against a working install. An assertion's `Name` appears in errors, `LastError` and log lines, so make it a label, never a path or a secret.

`Env` adds `NAME=value` variables to the version probe and the assertions, the commands `pin` runs against the binary, on the staged and the installed binary alike. Put a variable there that the binary must see in every process that runs it, such as one that stops it updating itself, and set the same variable on the commands your server runs. `New` refuses an entry that sets `PATH`, because `pin` leads each command's `PATH` with the binary's own directory.

## Who else can write to the folder

pin does not decide who may write to its folder. If another account can write to the versions directory or to a directory above it, pin installs and runs the program all the same, and warns once: `another account can write to this directory, so it can replace a program this server runs`. The line names the account, such as `group 568`, and where its right is: `the directory itself`, `a directory above it`, `a link on its path` or, when a link leads there, `a directory on its path`. pin asks again at the start of each `Ensure` and `Rescan` and repeats the line only when the answer changed.

The question covers each directory's owner, its mode and its access-control list. Root and the account the process runs as are not named. When pin cannot find out, such as for a list it cannot read, it warns with `who else can write to this directory could not be found out` and the reason, and goes on.

An account that can write there can replace the program your server runs, whatever pin checks. To refuse such a folder instead, create it, then ask `filesafe.Trust.CheckCustody` from [filesafe](https://github.com/cplieger/go/tree/dev/core/filesafe) before `New` and before each `Ensure`.

pin needs the right to create, rename and delete in the folder. Without it, an install fails with the step that failed and the system's reason. A version that is already there still starts, with a warning for each thing pin could not write.

## Versions on disk

Each version lives in `<Root>/<Name>-versions/<version>/`, holding the binary and a `.complete` file written last. The file names the version. A directory that holds only `.complete`, or nothing, is what an interrupted removal leaves, and is removed at the next start. Any other directory that is no complete version is kept, with a warning that names it, such as your own copy of a version under another name. If it has the pinned version's name, an install moves it into a new `.kept-` directory beside it, with a warning that names both. pin never reads or removes a `.kept-` directory, so delete it yourself once you have what you need. Keep no files of your own in a complete version's directory: they go when pin removes that version.

A directory whose name is not a valid `Version`, such as one holding `:`, is not a version, so it is never probed, activated or removed. The exception is a `.stage-` directory, which is pin's own staging tree and is removed at the next start too.

A directory whose `.complete` file, binary or listing cannot be read is kept and logged. So is one that is gone, or replaced at its name, while pin reads it, and the next operation reads it again. When nothing else is usable, `Ensure` and `Rescan` return that failure rather than `ErrNoVersion`. It names no path, and `errors.Is` matches the system's error.

`Version` returns the active version, `Path` the binary's absolute path, `PathEntry` its directory and `PathEnv` a `PATH` overlay that leads with it. Run `Path`, never the convenience link.

Retention keeps the active version and the most recently activated other version that would still be selected, so a bad pin falls back to the version that ran before it. A failed install removes no version that could still serve, and a directory `pin` could not inspect is never removed. A second server on the same `Root` counts too: once it has activated two newer versions, the one your server still runs is removed. Every activation sets its directory's modification time, which is the order retention reads.

The versions directory also holds `.state.json`, a record for an operator of the active version, the pin, the last error and whether the assertions passed. It is written after each operation and never read back. An `Ensure` whose caller gives up during the download leaves it as it was. Neither it nor its temps live directly in `Root`.

The convenience link `<Root>/<LinkDir>/<Name>` points at the active binary for an operator using a shell. A link directory that cannot be opened inside `Root` keeps its links as they are, and a warning names it.

A missing `LinkDir` is created inside `Root` only. The links are staged, renamed and removed through the opened directory itself, never through its name. A link this manager published under another name, such as a sidecar an older release shipped, is removed.

An entry another owner put in `LinkDir` is never replaced or removed, including one at the name the link is staged under, `.<Name>.newlink`, which then keeps the link from being published. An entry `pin` cannot examine is left alone and logged. `New` refuses a `LinkDir` or former directory inside `<Name>-versions`, where it would read as an incomplete version. Keep every link directory outside `<Name>-versions` after symlinks are resolved too. When one reaches it through a symlink, the next start removes the directory it reaches as an incomplete version and leaves the symlink dangling.

When you move `Root`, the link in `LinkDir` follows at the next start, if its version moved along.

When you move `LinkDir`, list the old directories in `FormerLinkDirs`. Each activation removes the links this manager published there, so none is left pointing at a removed version, and leaves every other entry alone. A former directory that resolves to `LinkDir` through a symlink, in either direction, is skipped, so keeping the old name as a symlink to the new one is safe. When `LinkDir` cannot be opened or examined, the links in every former directory are kept, since one of them could be `LinkDir` under another name.

A former directory that cannot be examined keeps its own links for the same reason. When `LinkDir` does not exist and cannot be created, no former directory can be `LinkDir`, so their links are still removed.

## Archives

`URLTemplate` must be an https URL on port 443 whose host resolves to a public IP address. The download follows only https redirects to such addresses and sends no `Referer` on one. A request that has no response within 60 seconds fails.

The format comes from the extension of the URL `New` resolves, one of `.zip`, `.tar`, `.tar.gz`, `.tgz`, `.tar.bz2`, `.tbz2`, `.tbz`, `.tar.xz`, `.txz` or `.tar.zst`. `.tar.xz` and `.txz` need `xz`, and `.tar.zst` needs `zstd`, in `/usr/bin` or `/bin` of your image. The unpacker runs it with a `PATH` of those two directories alone, as the engine does.

The archive is unpacked as the engine unpacks one, with the path, link and permission rules [Security](security-model.md#unpacking-archives) describes. Pin's own limits are smaller than the engine's. One archive may unpack at most 3 GiB and 20,000 files, links and directories. Only the binary named `Name` under `ArtifactDir` is installed.

A host that resolves to a private address, as split-horizon DNS can answer, or a port other than 443, is refused before any request is sent, with an error such as `fetching the archive from prod.example.com failed. The address is not public, and only public ones are allowed`. A failure behind a redirect says so and names no host. A redirect whose `Location` names `localhost`, a host name with no dot, or an address that is not public, such as `https://127.0.0.1/`, is refused before any request goes there. The log line `install failed` has the word for the cause as well, such as `cause=non_public_ip`.

The archive download dials direct unless `Config.Proxy` names a proxy. It takes the `http.Transport.Proxy` shape that `httpclient.ProxyFunc` returns, so pass the function your app builds from `HTTP_PROXY`, `HTTPS_PROXY` and `NO_PROXY`. The download asks it once per new connection with only `scheme://host:port/`, so a function of your own must decide on that alone.

Through a proxy, the download is held to the same address check, as [Network](security-model.md#network) describes, so the proxy must accept a `CONNECT` to an IP address. A failed proxy reads as a fixed sentence without its address, such as `fetching the archive failed. The proxy could not be reached`, as [Network](security-model.md#network) also says.

A failure of your server's own filesystem during an install reads as the step and the system's reason. `errors.Is` matches the system error. For example, a full volume while the archive downloads reads `writing the archive file: no space left on device` and matches `syscall.ENOSPC`. An install error names a file in pin's tree by its path under `Root`, never by the server path an operating-system error holds, because `LastError` can reach your app's clients.

The log lines give an install failure the same text as their `reason`, such as `syncing the installation root: input/output error`. A failure pin only logs, such as a convenience link it cannot publish, has the system's reason alone as its `reason`.

## Unsupported by design

- An archive whose release needs several binaries. `pin` installs the primary binary alone.
- Running an installer script from the archive.
