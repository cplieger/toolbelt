package toolbelt

import (
	"cmp"
	"context"
	"crypto/md5" //nolint:gosec // G501: an upstream-published digest checked as aqua does, not a security choice made here
	"crypto/rand"
	"crypto/sha1" //nolint:gosec // G505: as crypto/md5
	"crypto/sha256"
	"crypto/sha512"
	"encoding/hex"
	"errors"
	"fmt"
	"hash"
	"io"
	"io/fs"
	"log/slog"
	"net/http"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"strings"
	"syscall"
	"time"
	"unicode/utf8"

	"github.com/cplieger/go/core/pathinside"
	"github.com/cplieger/go/core/slogx"
	"github.com/cplieger/go/core/textsafe"
	"github.com/cplieger/go/httpclient/v2"
	"github.com/cplieger/toolbelt/v3/internal/errtext"
	"github.com/cplieger/toolbelt/v3/internal/oserr"
	"github.com/cplieger/toolbelt/v3/internal/retain"
	"github.com/cplieger/toolbelt/v3/internal/verdict"
	"github.com/cplieger/toolbelt/v3/internal/weburl"
)

// installer executes install/uninstall plans for every source kind.
// It is owned by the Engine and always invoked from the single job
// worker goroutine, so no internal locking is needed.
type installer struct {
	client *http.Client
	// forges list a release source's assets.
	forges forges
	// output receives human-readable progress lines (wired to the
	// running job's ring buffer + the OnJobOutput callback).
	output func(line string)
	// log carries operator-facing lines that must outlive the job's
	// output ring: a refused install, an artifact installed without
	// checksum verification. Nil falls back to slog.Default().
	log *slog.Logger
	// aptIdx is the parsed Debian package list, used as the literal-name
	// oracle before any apt-get install (see installer.aptKnownName).
	// Nil, or not yet loaded, degrades to the expansion-character
	// fallback rather than to no check at all.
	aptIdx *aptIndex
	// check is the running install's check of a staged version, given a
	// directory of links named as bin/ names them. Nil skips it.
	check func(ctx context.Context, dir string, bins []string) error
	// signed is the running install's Engine.signedBy, nil for none.
	signed func(ctx context.Context, address string, art downloaded) error
	// cutoff is the running install's Engine.dependencyCutoff, nil for none.
	cutoff   func(ctx context.Context) (time.Time, error)
	toolsDir string
	// trees is the folder that holds one folder a tool, with one a version, when
	// it is not opt/. What goes there is not refused for its name in bin/.
	trees string
	// passEnv is Config.InstallerEnv.
	passEnv []string
}

// Checksum outcomes recorded on ToolStatus.Checksum.
const (
	// checksumVerified: the definition declared a checksum source and
	// the downloaded artifact's digest matched it.
	checksumVerified = "verified"
	// checksumUnverified: the definition declared no checksum source,
	// so the artifact was installed on the transport's word alone.
	checksumUnverified = "unverified"
)

// The two architectures this engine installs for, spelled as GOARCH
// spells them. Named because they are a ROLE — the host architecture an
// asset must match — read by the asset matcher, the catalog's
// resolvability check and the manual-install ARCH_* environment. The
// same characters appearing inside an asset-token list are a different
// thing (a token upstream puts in a filename) and stay literal there.
const (
	goarchAMD64 = "amd64"
	goarchARM64 = "arm64"
)

// algSHA256 names the checksum algorithm a definition declares and a
// release's own checksum file tags its digests with.
const algSHA256 = "sha256"

// checksumAlgs is aqua's checksum.algorithm set
// (https://aquaproj.github.io/docs/reference/registry-config/checksum/):
// each name's hash and the hex length of its digest. md5 and sha1 are kept
// because they check a digest upstream published beside the artifact, the
// role aqua gives them.
var checksumAlgs = map[string]struct {
	newHash func() hash.Hash
	hexLen  int
}{
	"md5":     {md5.New, 32},
	"sha1":    {sha1.New, 40},
	algSHA256: {sha256.New, 64},
	"sha512":  {sha512.New, 128},
}

// installOutcome is what one install produced: the bins the tool now
// owns in the bin dir, the package-manager-owned bins, and how the
// artifact's integrity was established (aqua artifacts only; empty for
// the ecosystem backends, which carry their own integrity checks).
type installOutcome struct {
	checksum string
	// version is the version the package manager reports it installed,
	// set by sources whose install can land on another version than the
	// row's (apt); empty means the row's version is what landed.
	version string
	bins    []string
	pmBins  []string
	// skippedScripts names the npm packages whose install script did not run.
	skippedScripts []string
	// signed is the GitHub number of the repository whose build signed the file, 0
	// for none.
	signed int64
	// kept marks a version that was on disk already.
	kept bool
	// apt marks an install whose artifacts this engine does not own: an
	// apt package lands in /usr, on the container layer, so it produces
	// no bins to link and nothing to remove on uninstall. Recorded so the
	// caller can tell "installed and owns nothing" from "installed
	// nothing", which are otherwise the same empty bin set.
	apt bool
}

// logger returns the operator-facing logger (slog.Default when unset).
func (in *installer) logger() *slog.Logger {
	if in.log == nil {
		return slog.Default()
	}
	return in.log
}

func (in *installer) binDir() string    { return binDir(in.toolsDir) }
func (in *installer) optDir() string    { return cmp.Or(in.trees, optDir(in.toolsDir)) }
func (in *installer) npmDir() string    { return npmDir(in.toolsDir) }
func (in *installer) pythonDir() string { return pythonDir(in.toolsDir) }

// managedDirMode is the mode every directory the engine creates for
// itself is pinned to: traversable by anyone who can reach the tools
// tree, writable only by the uid the engine runs as.
const managedDirMode os.FileMode = 0o755

// ensureManagedDir creates dir and, when this call created it, asks for
// managedDirMode, since mkdir(2) takes the mode through the umask. An existing
// one is left alone. dir lies under toolsDir, which the refusal names it
// relative to.
func ensureManagedDir(toolsDir, dir string) error {
	name := managedName(pathinside.Root(toolsDir), dir)
	if err := os.MkdirAll(filepath.Dir(dir), managedDirMode); err != nil {
		return oserr.Failure("create the parent of "+name, err)
	}
	if mkErr := os.Mkdir(dir, managedDirMode); mkErr != nil {
		if !errors.Is(mkErr, os.ErrExist) {
			return oserr.Failure("create "+name, mkErr)
		}
		// Mirror os.MkdirAll's acceptance test: a name occupied by a
		// regular file still fails rather than reading as established.
		fi, statErr := os.Stat(dir)
		if statErr != nil {
			return oserr.Failure("inspect "+name, statErr)
		}
		if !fi.IsDir() {
			return fmt.Errorf("%s exists and is not a directory", name)
		}
		return nil
	}
	// A filesystem that refuses the change or stores another mode keeps its own.
	if d, err := os.OpenFile(dir, os.O_RDONLY|syscall.O_DIRECTORY|syscall.O_NOFOLLOW, 0); err == nil {
		_ = changeMode(d, managedDirMode)
		_ = d.Close()
	}
	return nil
}

// remakeFolders makes the folders of the tools again that somebody deleted since the
// start. Where that fails, the job that needs one says so.
func (e *Engine) remakeFolders() {
	for _, dir := range managedDirs(e.toolsDir) {
		if _, err := os.Lstat(dir); errors.Is(err, os.ErrNotExist) {
			_ = ensureManagedDir(e.toolsDir, dir)
		}
	}
}

// managedName is how an error names file, which lies under the tools root:
// its path relative to the root, ToolsDir for the root itself, and its base
// name for a file outside it.
func managedName(toolsDir pathinside.Root, file string) string {
	rel, err := filepath.Rel(string(toolsDir), file)
	switch {
	case err != nil || !filepath.IsLocal(rel):
		return filepath.Base(file)
	case rel == ".":
		return "ToolsDir"
	}
	return rel
}

// ensureManagedDirs establishes several levels, outermost first, so each
// gets its own mode. The caller decides where engine ownership starts (ToolsDir
// stays a plain MkdirAll).
func ensureManagedDirs(toolsDir string, dirs ...string) error {
	for _, dir := range dirs {
		if err := ensureManagedDir(toolsDir, dir); err != nil {
			return err
		}
	}
	return nil
}

func (in *installer) logf(format string, args ...any) {
	in.output(fmt.Sprintf(format, args...))
}

// maxArtifactSize caps tool downloads. Runtimes (Go toolchain, JRE) run
// ~200 MB; anything past this is a broken or hostile URL.
const maxArtifactSize = 1 << 30

// downloadPrefix begins the name of a download's directory in ToolsDir.
const downloadPrefix = ".dl-"

// downloadFile is the one file in a download's directory.
const downloadFile = "artifact"

// sweepDownloads removes the downloads that the end of an earlier process cut
// short. Each can hold up to maxArtifactSize, and nothing else would look for them.
func sweepDownloads(toolsDir string, log *slog.Logger) {
	dirents, err := os.ReadDir(toolsDir)
	if err != nil {
		return
	}
	for _, d := range dirents {
		if !d.IsDir() || !strings.HasPrefix(d.Name(), downloadPrefix) {
			continue
		}
		// One file and then the empty directory: whatever else lies there is not the
		// engine's, and keeps its directory.
		dir := filepath.Join(toolsDir, d.Name())
		_ = os.Remove(filepath.Join(dir, downloadFile))
		if err := os.Remove(dir); err != nil {
			log.Warn("tools.download.not_removed", "detail", "The folder of a download that was cut short could not be deleted.", "dir", d.Name(), "reason", oserr.Reduce(err))
		}
	}
}

// Transient names inside a tool's opt dir: the extraction target
// (staged before an atomic swap) and the previous tree held during that
// swap, each "."+version+suffix, and the links an install check runs through,
// named for the bin/ they stand in for: a program printing its own path would
// answer with a version in it. A version cannot start with a dot (grammarTag),
// so none shares a name with a version tree.
const (
	stagingSuffix = ".staging"
	backupSuffix  = ".old"
	checkPrefix   = ".bin."
)

// residue is the transient name of version under its tool's opt dir.
func residue(versDir, suffix string) string {
	return filepath.Join(filepath.Dir(versDir), "."+filepath.Base(versDir)+suffix)
}

// DefaultKeepVersions is how many superseded versions of a tool the
// engine retains when Config.KeepVersions is unset, the count
// retain.Keep(0) returns: one, so a bad update
// always has a previous tree under <ToolsDir>/opt/<name>/ to fall back
// to instead of only a re-download.
const DefaultKeepVersions = 1

// downloadStall ends a download attempt to which nothing comes for this long (the
// retry loop sits outside it). A limit on the whole attempt would be a floor under
// the speed of the line. A package var so a test need not wait for it.
var downloadStall = time.Minute

var errDownloadStalled = errors.New("the download stalled")

// install dispatches one tool install and returns what it produced: the
// bins it now owns in the bin dir (symlinks/wrappers), the pm-owned
// bins, and the artifact's verification outcome. prev is the tool's
// previously recorded status, whose bin sets the diff-based sources union
// with so ownership survives an update (see ownedBins). READ-ONLY: a pointer
// only because the struct is too wide to copy per install (gocritic hugeParam).
func (in *installer) install(ctx context.Context, name string, t *Tool, aq *AquaPackage, prev *ToolStatus) (installOutcome, error) {
	var out installOutcome
	var err error
	kind, ref, _ := strings.Cut(t.Source, ":")
	fallback := derivedProbeName(name, t)
	switch kind {
	case SourceAqua:
		out.bins, out.checksum, err = in.installAqua(ctx, name, t.Version, aq)
	case SourceNpm:
		out.pmBins, out.skippedScripts, err = in.installNpm(ctx, ref, t, prev.PMBins)
	case SourcePip:
		out.pmBins, err = in.installPip(ctx, ref, t, prev.PMBins)
	case SourceCargo:
		out.bins, err = in.installCargo(ctx, ref, t.Version, prev.Bins, fallback)
	case SourceGo:
		out.bins, err = in.installGo(ctx, ref, t.Version, prev.Bins, fallback)
	case SourceRelease:
		out.bins, out.checksum, err = in.installRelease(ctx, name, ref, t.Version, t.Release)
	case SourceApt:
		out.apt = true
		out.version, err = in.installApt(ctx, ref, aptRequest(t))
	case SourceManual:
		out.bins, err = in.installManual(ctx, name, t, prev.Bins)
	default:
		return installOutcome{}, errors.New("unknown source kind")
	}
	if err != nil {
		return installOutcome{}, err
	}
	return out, nil
}

// --- aqua / http artifacts ---

// installFromSpec runs the download, verify, extract and link sequence
// over a resolved spec: download, checksum verify (mandatory when the
// definition declares a source), extract into a versioned opt dir,
// symlink declared files into bin. Shared by the aqua and release
// sources so the verify-then-swap ordering is not duplicated.
func (in *installer) installFromSpec(ctx context.Context, name, version string, spec *InstallSpec) (bins []string, checksum string, err error) {
	versDir, declared, checksum, err := in.fetch(ctx, name, version, spec)
	if err != nil {
		return nil, "", err
	}
	bins, err = in.linkDeclaredBins(versDir, declared)
	if err != nil {
		return nil, "", err
	}
	in.logf("installed %s %s (%s)", name, version, strings.Join(bins, ", "))
	return bins, checksum, nil
}

// fetch is installFromSpec up to the version in its directory.
func (in *installer) fetch(ctx context.Context, name, version string, spec *InstallSpec) (versDir string, declared []declaredBin, checksum string, err error) {
	in.logf("downloading %s %s", name, version)

	tmp, err := os.MkdirTemp(in.toolsDir, downloadPrefix+name+"-*")
	if err != nil {
		return "", nil, "", oserr.Failure("create the download directory", err)
	}
	defer os.RemoveAll(tmp)

	dl := filepath.Join(tmp, downloadFile)
	artifact := weburl.New(spec.URL)
	if derr := in.download(ctx, artifact, dl); derr != nil {
		return "", nil, "", missingFile(spec.URL, derr)
	}
	f, err := os.Open(dl)
	if err != nil {
		return "", nil, "", oserr.Failure("open the download", err)
	}
	defer f.Close()
	fi, err := f.Stat()
	if err != nil {
		return "", nil, "", oserr.Failure("inspect the download", err)
	}
	// One descriptor for the digest and the extraction: what is unpacked is
	// what was verified, whatever happens to the name in between.
	art := downloaded{data: io.NewSectionReader(f, 0, fi.Size()), asset: lastPathSegment(artifact.Raw())}
	checksum, err = in.verifyArtifact(ctx, name, version, art, spec)
	if err != nil {
		return "", nil, "", err
	}
	if in.signed != nil {
		if serr := in.signed(ctx, spec.URL, art); serr != nil {
			return "", nil, "", serr
		}
	}
	versDir, declared, err = in.extractAndSwap(ctx, name, version, spec, art.data)
	return versDir, declared, checksum, err
}

func (in *installer) installAqua(ctx context.Context, name, version string, aq *AquaPackage) (bins []string, checksum string, err error) {
	if aq == nil {
		return nil, "", fmt.Errorf("no aqua definition for %s, the catalog may be missing", name)
	}
	spec, err := aq.ResolveSpec(version)
	if err != nil {
		return nil, "", err
	}
	return in.installFromSpec(ctx, name, version, spec)
}

// downloaded is a fetched artifact: its content, read through the descriptor
// the digest covers, and its asset name, which a checksum list keys on.
type downloaded struct {
	data  *io.SectionReader
	asset string
}

// verifyArtifact enforces the checksum invariant before the download is
// extracted or published, and reports how integrity was established. A
// declared checksum source that fails to resolve, fetch, parse or match
// REFUSES the install. For a definition declaring none, the digest GitHub
// computed for its release file stands in; without one it still installs, but
// logs the tool and version at Warn so the gap is observable rather than
// inferred.
func (in *installer) verifyArtifact(ctx context.Context, name, version string, art downloaded, spec *InstallSpec) (string, error) {
	switch {
	case spec.digest != "":
		return in.compareDigest(name, version, art, spec.digest, "the app")
	case spec.ChecksumURL != "":
		if verr := in.verifyChecksum(ctx, art, spec); verr != nil {
			return "", in.refuseUnverified(name, version, verr)
		}
		in.logf("checksum verified (%s)", spec.ChecksumAlg)
		return checksumVerified, nil
	case spec.ChecksumDeclared:
		// Declared but unobtainable: resolution produced no source to
		// fetch. Never downgrade to an unverified install.
		return "", in.refuseUnverified(name, version,
			errors.New("the definition declares a checksum source but it resolved to no URL"))
	default:
		digest, err := in.githubDigest(ctx, spec)
		if cerr := ctx.Err(); cerr != nil {
			return "", cerr
		}
		if digest != "" {
			return in.compareDigest(name, version, art, digest, "GitHub")
		}
		log := in.logger()
		if err != nil {
			log = log.With("reason", err)
			in.logf("GitHub could not be asked for the checksum: %s", errtext.Plain(err))
		}
		log.Warn("tools.artifact.unverified", "detail", "No checksum was found for a download, so its installation goes on without that check.",
			"tool", name, "version", version)
		in.logf("No checksum source is declared for %s %s, so it is installed without verification",
			name, version)
		return checksumUnverified, nil
	}
}

// refuseUnverified logs the refusal where an operator will see it and
// returns the error that fails the install.
func (in *installer) refuseUnverified(name, version string, cause error) error {
	in.logger().Error("tools.artifact.refused", "detail", "A tool is not installed, because its download does not have the checksum it should have, or that checksum could not be had.",
		"tool", name, "version", version, "reason", slogx.Reason(cause))
	in.logf("REFUSING to install %s %s: declared checksum not verified: %v", name, version, cause)
	return fmt.Errorf("refusing to install %s %s unverified: %w", name, version, cause)
}

// extractAndSwap extracts the artifact into a staging dir, resolves the
// declared executables there, and only then swaps the tree in as the live
// version dir, returning it and the executables to publish. An artifact
// missing a declared file, or one that fails the install check, is refused
// while the previous version is still live, and the staging tree is removed
// on every pre-publish failure, including a declared name whose bin/ entry
// claimBin refuses. publishStaged owns the swap and its window.
func (in *installer) extractAndSwap(ctx context.Context, name, version string, spec *InstallSpec, artifact *io.SectionReader) (string, []declaredBin, error) {
	// Asserting the encoded name is one path component is what stops a value
	// the encoding misses reaching the join.
	dir := versionDirName(version)
	if !pathComponent(dir) {
		return "", nil, fmt.Errorf("refusing to install %s: the version does not encode as one path component", name)
	}
	versDir := in.versionDir(name, version)
	staging := residue(versDir, stagingSuffix)
	declared, err := in.stageArtifact(ctx, name, version, spec, artifact, staging)
	if err == nil && in.trees == "" {
		err = in.claimAll(declared)
	}
	if err == nil {
		err = in.checkStaged(ctx, staging, filepath.Join(filepath.Dir(versDir), checkPrefix+rand.Text()), declared)
	}
	if err == nil {
		err = in.publishStaged(name, version, staging, versDir)
	}
	if err != nil {
		_ = os.RemoveAll(staging)
		// An interrupted reinstall's backup can be the only copy left.
		if rerr := restoreBackup(versDir, residue(versDir, backupSuffix)); rerr != nil {
			err = errors.Join(err, rerr)
		}
		return "", nil, err
	}
	return versDir, declared, nil
}

// stageArtifact extracts the artifact into staging and resolves the
// declared executables against that tree, so a refusal happens before
// anything is published.
func (in *installer) stageArtifact(ctx context.Context, name, version string, spec *InstallSpec, artifact *io.SectionReader, staging string) ([]declaredBin, error) {
	// Declared names come from a registry and are published as bin/<name>,
	// which the publish clears before linking.
	for i, f := range spec.Files {
		if !pathComponent(f.Name) {
			return nil, fmt.Errorf("declared file files[%d] is not named by one path component", i)
		}
	}
	if err := os.RemoveAll(staging); err != nil {
		return nil, oserr.Failure("clear "+managedName(pathinside.Root(in.toolsDir), staging), err)
	}
	if err := ensureManagedDirs(in.toolsDir, in.optDir(), filepath.Join(in.optDir(), name), staging); err != nil {
		return nil, err
	}
	if err := extractArtifact(ctx, artifact, spec.Format, staging, artifactName(name, spec)); err != nil {
		return nil, err
	}
	declared, err := in.declaredIn(staging, name, spec)
	if err != nil {
		return nil, err
	}
	if err := makeAllExecutable(staging, declared); err != nil {
		return nil, err
	}
	if err := syncTree(staging); err != nil {
		return nil, fmt.Errorf("flush staged install of %s %s: %w", name, version, err)
	}
	return declared, nil
}

// makeAllExecutable is makeExecutable for each program declared in tree.
func makeAllExecutable(tree string, declared []declaredBin) error {
	for _, b := range declared {
		if err := makeExecutable(filepath.Join(tree, b.rel)); err != nil {
			return b.file.fail("could not be made executable", err)
		}
	}
	return nil
}

// declaredIn locates spec's programs in tree, which its artifact was extracted
// into.
func (in *installer) declaredIn(tree, name string, spec *InstallSpec) ([]declaredBin, error) {
	if singleFile(spec.Format) {
		spec = publishingAll(spec, artifactName(name, spec))
	}
	return in.resolveDeclaredFiles(tree, spec)
}

// artifactName is the name an artifact that is one file is written under.
func artifactName(name string, spec *InstallSpec) string {
	if len(spec.Files) > 0 {
		return spec.Files[0].Name
	}
	return name
}

// versionDir is where version of name lies.
func (in *installer) versionDir(name, version string) string {
	return filepath.Join(in.optDir(), name, versionDirName(version))
}

// claimAll is claimBin for every declared program.
func (in *installer) claimAll(declared []declaredBin) error {
	for _, b := range declared {
		if err := in.claimBin(b.name); err != nil {
			return b.file.fail("could not be linked", err)
		}
	}
	return nil
}

// publishingAll is spec with every declared name on file, the one file of an
// artifact that is no archive. A definition names it by where aqua puts it,
// after the asset, or gives it several names.
func publishingAll(spec *InstallSpec, file string) *InstallSpec {
	one := *spec
	one.Files = slices.Clone(spec.Files)
	for i := range one.Files {
		one.Files[i].Src = file
	}
	return &one
}

// checkStaged runs in.check on a staged tree through links in dir: a program
// can depend on the name and the place it is started by, so the check must see
// what bin/ will hold. dir is new each time, so nothing a program left in an
// earlier one can stop the next check.
func (in *installer) checkStaged(ctx context.Context, staging, dir string, declared []declaredBin) error {
	if in.check == nil {
		return nil
	}
	defer func() { _ = os.RemoveAll(dir) }()
	if err := ensureManagedDirs(in.toolsDir, dir); err != nil {
		return err
	}
	bins := make([]string, 0, len(declared))
	for _, b := range declared {
		if err := swapLink(filepath.Join(dir, b.name), filepath.Join(staging, b.rel)); err != nil {
			return b.file.fail("could not be linked for its install check", err)
		}
		bins = append(bins, b.name)
	}
	return in.check(ctx, dir, bins)
}

// publishStaged swaps the staged tree in as the live version directory and
// stamps it with the current time, which retention ranks predecessors by: a
// rename keeps the staged root's mtime. A same-version reinstall moves the
// live tree aside first, so the tool is absent between the two renames; a
// failed rename or flush puts the backup back, and a restore that fails is
// part of the returned error.
func (in *installer) publishStaged(name, version, staging, versDir string) error {
	backup := residue(versDir, backupSuffix)
	// A backup with no live tree is the only copy an earlier failed restore
	// left: recover it before clearing the backup slot.
	if err := restoreBackup(versDir, backup); err != nil {
		return fmt.Errorf("recover the previous install of %s %s: %w", name, version, err)
	}
	if err := os.RemoveAll(backup); err != nil {
		return oserr.Failure(fmt.Sprintf("clear the backup of %s %s", name, version), err)
	}
	if _, err := os.Stat(versDir); err == nil {
		if err := os.Rename(versDir, backup); err != nil {
			return oserr.Failure(fmt.Sprintf("move the installed %s %s aside", name, version), err)
		}
	}
	if err := os.Rename(staging, versDir); err != nil {
		return errors.Join(oserr.Failure(fmt.Sprintf("publish %s %s", name, version), err), restoreBackup(versDir, backup))
	}
	if err := fsyncDir(filepath.Dir(versDir)); err != nil {
		// The rename is visible but not committed: undo it so the
		// previous version stays the live one and the install fails.
		_ = os.RemoveAll(versDir)
		return errors.Join(fmt.Errorf("commit install of %s %s: %w", name, version, err), restoreBackup(versDir, backup))
	}
	// Not fatal: a mis-ranked predecessor costs only which superseded tree is kept.
	now := time.Now()
	if err := os.Chtimes(versDir, now, now); err != nil {
		in.logger().Warn("tools.version.time_not_recorded", "detail", "The time of an installation could not be saved.",
			"tool", name, "version", version, "reason", slogx.Reason(err))
	}
	_ = os.RemoveAll(backup)
	return nil
}

// restoreBackup renames backup back to versDir when versDir is absent and a
// backup exists; anything else is left alone.
func restoreBackup(versDir, backup string) error {
	if _, err := os.Lstat(versDir); !errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if _, err := os.Lstat(backup); errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err := os.Rename(backup, versDir); err != nil {
		return oserr.Failure("restore the previous version directory", err)
	}
	return nil
}

// declaredBin is one declared executable located inside an extracted tree:
// the name it is published under and its path relative to the tree root.
// Relative because the tree is resolved as staging and linked after the
// publish rename moved it.
type declaredBin struct {
	name string
	rel  string
	file fileRef
}

// fileRef names one declared file in an error by its index in the
// definition's files, never by its path, which is registry text.
type fileRef int

// fail reports op failing for the file, followed by err with any
// operating-system error in it reduced to its errno, whose path names the
// server's tree.
func (r fileRef) fail(op string, err error) error {
	msg := fmt.Sprintf("declared file files[%d] %s", int(r), op)
	if err == nil {
		return errors.New(msg)
	}
	return oserr.Failure(msg, err)
}

// resolveDeclaredFiles locates each declared binary inside tree and proves it
// sits inside it, changing nothing. When spec.SearchFiles is set the declared
// paths are guesses and a miss falls back to finding the file in the tree, and
// where that finds none of them, to namedForHost.
func (in *installer) resolveDeclaredFiles(tree string, spec *InstallSpec) ([]declaredBin, error) {
	// Each file is compared resolved, and the way to tree may lead over a link.
	tree, err := filepath.EvalSymlinks(tree)
	if err != nil {
		return nil, oserr.Failure("locate the install dir", err)
	}
	// The tree IS the confinement boundary for every declared file, so
	// the Root is constructed once here rather than at each check:
	// pathinside/v2 buys its misuse-resistance at the construction site.
	installRoot := pathinside.Root(tree)
	var bins []declaredBin
	for i, f := range spec.Files {
		src := cmp.Or(f.Src, f.Name)
		ref := fileRef(i)
		target, err := safeJoin(installRoot, src)
		if err != nil {
			return nil, ref.fail("is not a path inside the install dir", err)
		}
		if spec.SearchFiles {
			found, ferr := searchInstallTree(tree, target, path.Base(src))
			if ferr != nil {
				// One name of a guessed set going missing is upstream's
				// business, not a failure of this install: a registry
				// list that outran the release still installs everything
				// the artifact does contain. The empty check below is
				// what keeps that from degrading into a silent no-op.
				in.logf("skipping %s: %v", f.Name, ref.fail("was not found", ferr))
				continue
			}
			target = found
		}
		resolved, op, err := resolveInsideInstall(installRoot, target)
		if op != "" {
			return nil, ref.fail(op, err)
		}
		rel, err := filepath.Rel(tree, resolved)
		if err != nil {
			// Rel's text names both absolute paths.
			return nil, ref.fail("could not be located", nil)
		}
		bins = append(bins, declaredBin{name: f.Name, rel: rel, file: ref})
	}
	if len(bins) > 0 {
		return bins, nil
	}
	return in.namedForHost(tree, spec.Files)
}

// hostSuffix is what follows a program's name in a file named with the platform it is built
// for: this host's system or processor, with or without a vendor and a C library.
var hostSuffix = func() *regexp.Regexp {
	host := strings.Join(append([]string{"linux"}, releaseArchTokens[runtime.GOARCH]...), "|")
	return regexp.MustCompile(`^[-_.](` + host + `)([-_.](` + host + `|unknown|pc|gnu|musl|static))*$`)
}()

// namedForHost finds declared executables that upstream names with their platform, such as
// ols-x86_64-unknown-linux-gnu. A name that several files fit is left out: tool-linux beside
// tool-linux-arm64 can be for another processor.
func (in *installer) namedForHost(tree string, files []AquaFile) ([]declaredBin, error) {
	_, executable, err := walkInstallTree(tree, "")
	if err != nil {
		return nil, err
	}
	executable = rejectPathsNaming(tree, executable, slices.Concat(releaseForeignOS, releaseForeignArch[runtime.GOARCH]))
	var bins []declaredBin
	for i, f := range files {
		base := path.Base(cmp.Or(f.Src, f.Name))
		fits := slices.DeleteFunc(slices.Clone(executable), func(p string) bool {
			rest, ok := strings.CutPrefix(filepath.Base(p), base)
			return !ok || !hostSuffix.MatchString(strings.ToLower(rest))
		})
		if len(fits) != 1 {
			continue
		}
		rel, err := filepath.Rel(tree, fits[0])
		if err != nil {
			return nil, fileRef(i).fail("could not be located", nil)
		}
		in.logf("found %s under a name with its platform", f.Name)
		bins = append(bins, declaredBin{name: f.Name, rel: rel, file: fileRef(i)})
	}
	if len(bins) == 0 {
		// An install that published nothing is a failed install however
		// many names it skipped, or the tool would read as present with no
		// way to run it.
		return nil, fmt.Errorf("the artifact contains none of the %d declared executables", len(files))
	}
	return bins, nil
}

// linkDeclaredBins publishes each resolved executable as bin/<name> and
// returns the names published. extractAndSwap claimed every name already.
func (in *installer) linkDeclaredBins(versDir string, bins []declaredBin) ([]string, error) {
	names := make([]string, 0, len(bins))
	for _, b := range bins {
		if err := in.linkBin(b.name, filepath.Join(versDir, b.rel)); err != nil {
			return nil, b.file.fail("could not be linked", err)
		}
		names = append(names, b.name)
	}
	return names, nil
}

// resolveInsideInstall resolves one declared file to a real path proven
// to sit inside the install dir. Symlinks are resolved BEFORE stat/chmod/link,
// because extraction keeps an archive's in-tree symlink members and a declared
// name can be one.
// Residual gap: containment is a name-based TOCTOU, since no inode
// identity carries into makeExecutable's open or linkBin's publish.
// A failure returns the failed operation as fixed text, with its cause.
func resolveInsideInstall(installRoot pathinside.Root, target string) (resolved, op string, err error) {
	resolved, err = filepath.EvalSymlinks(target)
	if err != nil {
		return "", "missing after extract", err
	}
	if !insideStrictly(installRoot, resolved) {
		return "", "escapes the install dir via symlink", nil
	}
	return resolved, "", nil
}

// searchInstallTree resolves a GUESSED path: returns guess unchanged when
// a regular file is there, else finds the executable named base inside
// root, else falls back to the artifact's only executable — a FALLBACK
// so a matching guess is never re-litigated. Ranking is a total order
// (shallowest first, then a bin/ parent, then lexicographic) so a
// re-run cannot pick a different file; paths naming another OS, then
// another architecture, are dropped first, each only when something is
// left to fall back to.
func searchInstallTree(root, guess, base string) (string, error) {
	// Regular file, not a directory: pandoc's archive carries a
	// share/pandoc data dir a name-only check would resolve to.
	if fi, err := os.Stat(guess); err == nil && fi.Mode().IsRegular() {
		return guess, nil
	}
	named, executable, err := walkInstallTree(root, base)
	if err != nil {
		return "", err
	}
	cands := named
	if len(cands) == 0 {
		// Nothing carries the name. An archive holding exactly ONE
		// executable has no ambiguity to resolve, and it is a common shape
		// precisely because the packager expected the consumer to rename
		// it: SwiftFormat's linux zip contains one file, `swiftformat_linux`,
		// named after the ASSET rather than the tool. Two or more and this
		// abstains, because guessing which of several binaries the caller
		// meant is how the wrong tool ends up on PATH.
		if len(executable) != 1 {
			return "", fmt.Errorf("no file of that name was extracted, and the artifact holds %d executables rather than one", len(executable))
		}
		cands = executable
	}
	for _, foreign := range [][]string{releaseForeignOS, releaseForeignArch[runtime.GOARCH]} {
		if kept := rejectPathsNaming(root, cands, foreign); len(kept) > 0 {
			cands = kept
		}
	}
	slices.SortFunc(cands, func(a, b string) int {
		if c := cmp.Compare(pathDepth(a), pathDepth(b)); c != 0 {
			return c
		}
		if c := cmp.Compare(binDirRank(b), binDirRank(a)); c != 0 {
			return c
		}
		return cmp.Compare(a, b)
	})
	return cands[0], nil
}

// walkInstallTree returns the regular files under root named base, and
// separately every regular file carrying an execute bit. Extraction keeps
// a member's execute bits, so the executable set is upstream's own
// statement about which members are programs.
func walkInstallTree(root, base string) (named, executable []string, err error) {
	// WalkDir does not follow symlinks, so a link planted by the archive
	// cannot walk the search out of the tree. The candidate still goes
	// through the caller's EvalSymlinks and containment checks.
	err = filepath.WalkDir(root, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if !d.Type().IsRegular() {
			return nil
		}
		if d.Name() == base {
			named = append(named, p)
		}
		fi, ierr := d.Info()
		if ierr != nil {
			return ierr
		}
		if fi.Mode().Perm()&0o111 != 0 {
			executable = append(executable, p)
		}
		return nil
	})
	if err != nil {
		return nil, nil, oserr.Failure("search the install tree", err)
	}
	return named, executable, nil
}

// rejectPathsNaming drops candidates whose path inside root holds one of tokens.
func rejectPathsNaming(root string, cands, tokens []string) []string {
	out := make([]string, 0, len(cands))
	for _, p := range cands {
		rel, err := filepath.Rel(root, p)
		if err != nil {
			rel = p
		}
		if !hasAnyToken(rel, tokens) {
			out = append(out, p)
		}
	}
	return out
}

// pathDepth counts a path's separators, the sort's primary key.
func pathDepth(p string) int { return strings.Count(p, string(filepath.Separator)) }

// binDirRank scores a candidate whose parent directory is bin, the
// convention a nested archive follows when it has one.
func binDirRank(p string) int {
	if filepath.Base(filepath.Dir(p)) == "bin" {
		return 1
	}
	return 0
}

// download fetches u to dest with a size cap, retrying transient failures (a
// fresh attempt truncates and rewrites dest).
func (in *installer) download(ctx context.Context, u weburl.URL, dest string) error {
	_, err := httpclient.Do(ctx, func(ctx context.Context) (struct{}, error) {
		return struct{}{}, in.downloadOnce(ctx, u, dest)
	}, httpclient.WithMaxAttempts(2), httpclient.WithLabel("artifact download"),
		httpclient.WithLogger(in.logger()))
	return err
}

func (in *installer) downloadOnce(ctx context.Context, u weburl.URL, dest string) error {
	ctx, cancel := context.WithCancelCause(ctx)
	defer cancel(nil)
	stall := time.AfterFunc(downloadStall, func() { cancel(errDownloadStalled) })
	defer stall.Stop()
	failed := func(op string, err error) error {
		if errors.Is(context.Cause(ctx), errDownloadStalled) {
			return httpclient.AttemptTimeout(fmt.Errorf("%w: nothing came for %s", errDownloadStalled, downloadStall))
		}
		return requestError(op, err)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u.Raw(), http.NoBody)
	if err != nil {
		return requestError("download", err)
	}
	client := *in.client
	client.Timeout = 0
	res, err := client.Do(req)
	if err != nil {
		return failed("download", err)
	}
	defer res.Body.Close()
	if res.StatusCode != http.StatusOK {
		if statusErr := httpclient.CheckStatus(res); statusErr != nil {
			return requestError("download", statusErr)
		}
		// CheckStatus is nil for every 2xx; only a 200 carries the artifact,
		// and the same answer would come back on a retry.
		return httpclient.Permanent(fmt.Errorf("download answered status %d, want 200", res.StatusCode))
	}
	f, err := os.OpenFile(dest, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o644)
	if err != nil {
		return oserr.Failure("create the download file", err)
	}
	body := &readTracker{r: io.LimitReader(res.Body, maxArtifactSize+1), came: func() { stall.Reset(downloadStall) }}
	n, err := io.Copy(f, body)
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if body.err != nil {
		return failed("read artifact", body.err)
	}
	if err != nil {
		return oserr.Failure("write artifact", err)
	}
	if n > maxArtifactSize {
		return httpclient.Permanent(fmt.Errorf("artifact exceeds %d byte cap", int64(maxArtifactSize)))
	}
	in.logf("downloaded %s (%.1f MB)", filepath.Base(dest), float64(n)/1e6)
	return nil
}

// readTracker keeps the first error its reader returned, so a transfer
// failure, which can quote server bytes, is told apart from a local write. It
// calls came for each read that brought something.
type readTracker struct {
	r    io.Reader
	came func()
	err  error
}

func (t *readTracker) Read(p []byte) (int, error) {
	n, err := t.r.Read(p)
	if n > 0 {
		t.came()
	}
	if err != nil && err != io.EOF && t.err == nil {
		t.err = err
	}
	return n, err
}

// verifyChecksum fetches spec's checksum file, reads the artifact's digest
// from it by the declared file format, and compares the download's digest.
func (in *installer) verifyChecksum(ctx context.Context, art downloaded, spec *InstallSpec) error {
	ca, ok := checksumAlgs[spec.ChecksumAlg]
	if !ok {
		return errors.New("checksum.algorithm is not supported")
	}
	sumRe, fileRe, err := checksumPattern("", spec.ChecksumFileFormat, &spec.ChecksumPattern)
	if err != nil {
		return err
	}
	body, err := httpclient.GetBytes(ctx, in.client, weburl.New(spec.ChecksumURL).Raw(),
		httpclient.WithMaxAttempts(3), httpclient.WithMaxBodyBytes(1<<20),
		httpclient.WithLabel("checksum download"), httpclient.WithLogger(in.logger()))
	if err != nil {
		return requestError("fetch checksum", err)
	}
	var want string
	switch spec.ChecksumFileFormat {
	case checksumFormatRaw:
		want = strings.TrimSpace(string(body))
	case checksumFormatRegexp:
		want, err = matchChecksum(string(body), art.asset, sumRe, fileRe)
	default:
		want, err = findChecksum(string(body), art.asset, spec.ChecksumAlg)
	}
	if err != nil {
		return err
	}
	if !isHexDigest(want, ca.hexLen) {
		return fmt.Errorf("checksum file has no %s digest for the artifact", spec.ChecksumAlg)
	}

	h := ca.newHash()
	if _, err := io.Copy(h, io.NewSectionReader(art.data, 0, art.data.Size())); err != nil {
		return err
	}
	got := hex.EncodeToString(h.Sum(nil))
	if !strings.EqualFold(got, want) {
		return fmt.Errorf("checksum mismatch: want %s, got %s", want, got)
	}
	return nil
}

// errChecksumAmbiguous is a checksum file that gives the artifact more than
// one digest with nothing to choose between them.
var errChecksumAmbiguous = errors.New("checksum file lists conflicting digests for the artifact")

// matchChecksum reads asset's digest from a "regexp" checksum file
// (https://aquaproj.github.io/docs/reference/registry-config/checksum/):
// the first capture of sum, on the one digest sum captures when file is
// nil, else on the last line whose non-empty file capture is asset, as
// aqua's own parser keeps the last entry per file.
func matchChecksum(body, asset string, sum, file *regexp.Regexp) (string, error) {
	var want string
	var unbound []string
	for line := range strings.SplitSeq(strings.ReplaceAll(body, "\r\n", "\n"), "\n") {
		d := firstCapture(sum, line)
		switch {
		case d == "":
		case file == nil:
			unbound = append(unbound, d)
		case asset != "" && firstCapture(file, line) == asset:
			want = d
		}
	}
	if file == nil {
		return oneDigest(unbound)
	}
	return want, nil
}

// oneDigest is the digest every candidate agrees on, empty for none.
func oneDigest(ds []string) (string, error) {
	for _, d := range ds {
		if !strings.EqualFold(d, ds[0]) {
			return "", errChecksumAmbiguous
		}
	}
	if len(ds) == 0 {
		return "", nil
	}
	return ds[0], nil
}

// firstCapture is re's first capture group in s, empty when re does not match.
func firstCapture(re *regexp.Regexp, s string) string {
	if m := re.FindStringSubmatch(s); len(m) > 1 {
		return m[1]
	}
	return ""
}

// findChecksum extracts asset's digest for the given algorithm from a
// checksum file body: a bare digest, or the line listing asset in a
// coreutils or BSD list. The algorithm is part of the match, since BSD
// files often list several per asset (mikefarah/yq's checksums-bsd) and
// digest-length filtering keeps a CRC32/MD5 line from being read as a
// sha512. A line naming asset exactly wins; one naming it under a directory
// counts only when no other such line gives another digest.
func findChecksum(body, asset, alg string) (string, error) {
	wantLen := checksumAlgs[alg].hexLen
	if wantLen == 0 {
		return "", nil
	}
	lines := strings.Split(strings.TrimSpace(body), "\n")
	if len(lines) == 1 && isHexDigest(strings.TrimSpace(lines[0]), wantLen) {
		return strings.TrimSpace(lines[0]), nil // bare digest file
	}
	if asset == "" {
		return "", nil
	}
	var under []string
	for _, line := range lines {
		name, d := checksumEntry(strings.TrimSpace(line), alg, wantLen)
		switch {
		case name == asset:
			return d, nil
		case name != "" && path.Base(name) == asset:
			under = append(under, d)
		}
	}
	return oneDigest(under)
}

// checksumEntry parses one checksum-list line for alg, BSD style
// ("SHA512 (name) = digest", the tag dashed or not) or coreutils style
// ("digest  name", * marking binary mode), into the whole file name,
// spaces included, and its digest. Any other line has no name.
func checksumEntry(line, alg string, wantLen int) (name, digest string) {
	tag := strings.ToUpper(alg) // SHA512, MD5; the dashed form is SHA-512
	for _, t := range []string{tag, strings.Replace(tag, "SHA", "SHA-", 1)} {
		if rest, ok := strings.CutPrefix(line, t+" ("); ok {
			if name, d, ok := strings.CutLast(rest, ") = "); ok && isHexDigest(d, wantLen) {
				return name, d
			}
			return "", ""
		}
	}
	i := strings.IndexAny(line, " \t")
	if i < 0 || !isHexDigest(line[:i], wantLen) {
		return "", ""
	}
	return strings.TrimPrefix(strings.TrimLeft(line[i:], " \t"), "*"), line[:i]
}

// isHexDigest reports whether s is exactly n hex characters.
func isHexDigest(s string, n int) bool {
	if len(s) != n {
		return false
	}
	for _, r := range s {
		switch {
		case r >= '0' && r <= '9', r >= 'a' && r <= 'f', r >= 'A' && r <= 'F':
		default:
			return false
		}
	}
	return true
}

// pruneOldVersions removes a tool's transient residue (every dot-prefixed
// entry), then the superseded version dirs retain.Victims names, keeping the current
// version and the `keep` most recently activated previous ones so a bad
// update has a fallback. Best-effort: a failure is logged and disk is left
// as-is.
func (in *installer) pruneOldVersions(name, version string, keep int) {
	current := versionDirName(version)
	root := filepath.Join(in.optDir(), name)
	resolved, err := filepath.EvalSymlinks(in.toolsDir)
	if err != nil {
		return
	}
	if reason := inspectContainment(pathinside.Root(resolved), root); reason != "" {
		in.logf("not pruning old versions of %s: its directory %s", name, reason)
		return
	}
	dirents, err := os.ReadDir(root)
	if err != nil {
		return
	}
	names := make(map[string]bool, len(dirents))
	for _, e := range dirents {
		names[e.Name()] = true
	}
	var victims []string
	entries := make([]retain.Entry, 0, len(dirents))
	for _, e := range dirents {
		switch n := e.Name(); {
		case strings.HasPrefix(n, "."), n != current && legacyResidue(n, names):
			victims = append(victims, n)
		default:
			var mod time.Time
			if fi, err := e.Info(); err == nil {
				mod = fi.ModTime()
			}
			entries = append(entries, retain.Entry{Name: n, Activated: mod})
		}
	}
	// Every engine tree can serve: the engine does not probe its predecessors.
	victims = append(victims, retain.Victims(entries, current, keep, func(string) retain.Role { return retain.Fallback })...)
	for _, victim := range victims {
		if err := os.RemoveAll(filepath.Join(root, victim)); err != nil {
			in.logf("could not prune %s/%s: %v", name, victim, oserr.Reduce(err))
			continue
		}
		in.logf("pruned old version %s/%s", name, victim)
	}
}

// legacyResidue reports whether n is <version>.staging or <version>.old
// beside its own version's tree, as a crash under the undotted residue names
// leaves it. Its mtime is the crash's, so ranked as a version it would take
// the predecessor's slot.
func legacyResidue(n string, names map[string]bool) bool {
	for _, suffix := range []string{stagingSuffix, backupSuffix} {
		if stem, ok := strings.CutSuffix(n, suffix); ok && names[stem] {
			return true
		}
	}
	return false
}

// claimBin is the one bin/ ownership rule: bin/<name> may be replaced only
// when it is absent or a symlink into a tree this engine installs into, so a
// file or link someone else put there is refused by name, never removed.
func (in *installer) claimBin(name string) error {
	link := filepath.Join(in.binDir(), name)
	_, err := os.Lstat(link)
	switch {
	case errors.Is(err, fs.ErrNotExist):
		return nil
	case err != nil:
		return oserr.Failure("look up the bin/ entry", err)
	case linkInto(link, in.linkedTrees()...):
		return nil
	}
	return fmt.Errorf("bin/%s is not a link into this engine's opt, own, npm or python tree; move it away first", textsafe.SanitizeSingleLine(name))
}

// linkInto reports whether link is a symlink whose target, a relative one
// read from the link's own dir, lies strictly inside one of trees.
func linkInto(link string, trees ...string) bool {
	target, err := os.Readlink(link)
	if err != nil {
		return false
	}
	if !filepath.IsAbs(target) {
		target = filepath.Join(filepath.Dir(link), target)
	}
	return slices.ContainsFunc(trees, func(tree string) bool { return insideStrictly(pathinside.Root(tree), target) })
}

// linkBin is publishLink for a name claimBin grants.
func (in *installer) linkBin(name, target string) error {
	if err := in.claimBin(name); err != nil {
		return err
	}
	return in.publishLink(name, target)
}

// publishLink publishes bin/<name> as a symlink to target by renaming a
// temp-named link over it, so PATH never lacks the name, then flushes the
// bin dir's entry list so the link survives a crash. A failed barrier
// restores the previous link: the install is failing, and the tool that was
// on PATH before must stay the one on PATH.
func (in *installer) publishLink(name, target string) error {
	if err := ensureManagedDir(in.toolsDir, in.binDir()); err != nil {
		return err
	}
	link := filepath.Join(in.binDir(), name)
	prev, hadPrev := os.Readlink(link)
	if err := swapLink(link, target); err != nil {
		return err
	}
	if err := fsyncDir(in.binDir()); err != nil {
		if hadPrev == nil {
			_ = swapLink(link, prev)
		} else {
			_ = os.Remove(link)
		}
		return oserr.Failure("commit bin link "+textsafe.SanitizeSingleLine(name), err)
	}
	return nil
}

// swapLink points link at target through a temp name and one rename.
func swapLink(link, target string) error {
	tmp := filepath.Join(filepath.Dir(link), "."+filepath.Base(link)+"."+rand.Text()+".tmp")
	if err := os.Symlink(target, tmp); err != nil {
		return oserr.Failure("create the link", err)
	}
	if err := os.Rename(tmp, link); err != nil {
		_ = os.Remove(tmp)
		return oserr.Failure("rename the link into place", err)
	}
	return nil
}

// retireLinks removes each bin in prev that the tool's new install, which
// published cur, no longer publishes, when the link still points into the
// tool's own opt tree: a name another tool has linked since is not touched.
func (in *installer) retireLinks(name string, prev, cur []string) {
	tree := filepath.Join(in.optDir(), name)
	for _, b := range prev {
		if slices.Contains(cur, b) || !pathComponent(b) {
			continue
		}
		link := filepath.Join(in.binDir(), b)
		if !linkInto(link, tree) {
			continue
		}
		if err := os.Remove(link); err != nil {
			in.logf("could not remove %s's old command %s: %v", name, b, oserr.Reduce(err))
			continue
		}
		in.logf("removed %s's old command %s", name, b)
	}
}

// --- package-manager backends ---

// pmEnvDropped are ambient uv settings that would pick a pip: venv's
// interpreter over the managed one pmEnv requests.
var pmEnvDropped = []string{"UV_PYTHON", "UV_PYTHON_PREFERENCE", "UV_NO_MANAGED_PYTHON"}

// pmEnv builds the environment for package-manager subprocesses from
// installerVars and Config.InstallerEnv: the engine's bin dir leads PATH so freshly installed
// runtimes resolve, behind any dir in lead.
func (in *installer) pmEnv(lead ...string) []string {
	set := []string{
		"PATH=" + strings.Join(append(lead, in.binDir(), os.Getenv("PATH")), string(os.PathListSeparator)),
		"GOBIN=" + in.binDir(),
		"GOPATH=" + filepath.Join(in.toolsDir, "go"),
		"NPM_CONFIG_PREFIX=" + in.npmDir(),
		"UV_TOOL_DIR=" + pythonToolDir(in.toolsDir),
		"UV_TOOL_BIN_DIR=" + pythonBinDir(in.toolsDir),
		// A tool venv breaks when its interpreter is removed, and uv's
		// discovery otherwise takes a PATH python3, which the engine does not
		// manage (https://docs.astral.sh/uv/concepts/tools/#python-versions).
		"UV_MANAGED_PYTHON=1",
		"UV_PYTHON_INSTALL_DIR=" + pythonInterpreterDir(in.toolsDir),
	}
	drop := slices.Clone(pmEnvDropped)
	for _, kv := range set {
		k, _, _ := strings.Cut(kv, "=")
		drop = append(drop, k)
	}
	out := slices.DeleteFunc(environOf(installerVars, in.passEnv), func(kv string) bool {
		k, _, _ := strings.Cut(kv, "=")
		return slices.Contains(drop, k)
	})
	return append(out, set...)
}

// runPM runs a package-manager command, streaming its combined output
// line by line into the job log.
//
// Not a systemCommand pin: this engine installs these runtimes, so bin/<name>
// is the feature, and the server's PATH is the fallback for one it has not
// installed. exec resolves a bare name against this process's PATH, not
// cmd.Env's, so bin/ is tried explicitly first.
func (in *installer) runPM(ctx context.Context, name string, args ...string) error {
	prog := name
	if managed, err := exec.LookPath(filepath.Join(in.binDir(), name)); err == nil {
		prog = managed
	}
	cmd := exec.CommandContext(ctx, prog, args...)
	cmd.Env = in.pmEnv()
	return in.runStreamed(ctx, cmd, name)
}

// runStreamed runs cmd under runOwned with stopGrace, streaming its combined
// output into the job log line by line; a failure's error carries the
// output's end (commandFailed).
func (in *installer) runStreamed(ctx context.Context, cmd *exec.Cmd, label string) error {
	sink := &lineSink{emit: in.output}
	err := runOwned(ctx, cmd, procIO{stdout: sink, stderr: sink, grace: stopGrace})
	sink.Flush()
	if err != nil {
		return commandFailed(label, err, sink.tail())
	}
	return nil
}

// runTail is runStreamed for a command whose output only a failure's error
// carries.
func runTail(ctx context.Context, cmd *exec.Cmd, label string) error {
	sink := &lineSink{}
	if err := runOwned(ctx, cmd, procIO{stdout: sink, stderr: sink, grace: stopGrace}); err != nil {
		return commandFailed(label, err, sink.tail())
	}
	return nil
}

// errCaptureOverflow is runCaptured's error for a stdout past captureCap.
var errCaptureOverflow = fmt.Errorf("output over %d bytes", captureCap)

// runCaptured runs cmd, a query that changes no state, under runOwned with
// readStopGrace and returns its whole stdout and the end of its stderr;
// match (nil for none) sees the head of every stderr line (lineSink). A
// stdout past captureCap fails the run with errCaptureOverflow and returns no
// stdout; a stdout the drain cut fails it with errOutputCut.
func runCaptured(ctx context.Context, cmd *exec.Cmd, match func(string)) (stdout, stderr string, err error) {
	var out captureBuffer
	errSink := &lineSink{match: match}
	err = runOwned(ctx, cmd, procIO{stdout: &out, stderr: errSink, grace: readStopGrace})
	errSink.Flush()
	if err == nil && out.over {
		err = errCaptureOverflow
	}
	return string(out.buf), errSink.tail(), err
}

// keepTail's kept suffix never exceeds n bytes nor starts mid-rune, the
// textsafe.CapBytesTail rule applied in place to reuse b.
func keepTail(b []byte, n int) []byte {
	if len(b) <= n {
		return b
	}
	cut := len(b) - n
	for cut < len(b) && !utf8.RuneStart(b[cut]) {
		cut++
	}
	return b[:copy(b, b[cut:])]
}

// maxCommandOutput caps the output a failed command's error carries, keeping
// the tail because a tool prints its fatal error last.
const maxCommandOutput = 500

// commandFailed is the error for a failed command: label, the wrapped err, and
// the END of output joined onto one rune-safe line.
func commandFailed(label string, err error, output string) error {
	var lines []string
	for line := range strings.Lines(output) {
		if line = strings.TrimSpace(line); line != "" {
			lines = append(lines, line)
		}
	}
	msg := textsafe.SanitizeSingleLine(strings.Join(lines, " | "))
	if msg == "" {
		return &outputError{op: label, text: label + " failed: " + err.Error(), cause: err}
	}
	if tail := textsafe.CapBytesTail(msg, maxCommandOutput); len(tail) < len(msg) {
		msg = "..." + tail
	}
	return &outputError{op: label, text: label + " failed: " + err.Error() + " (" + msg + ")", cause: err}
}

// outputError is a failed child process whose text quotes what the child
// printed. That text is for the job and the stored status, which the caller
// is authorized to read; the process logger gets only LogValue, because the
// child's output can hold whatever the script echoed, a credential included.
type outputError struct {
	cause error
	op    string
	text  string
	// class is the fixed failure class logged when cause holds no exit
	// status; empty logs as "did not complete".
	class string
}

func (e *outputError) Error() string { return e.text }

func (e *outputError) Unwrap() error { return e.cause }

// LogValue names the operation, the exit status when the child exited, and a
// fixed failure class. A wrapped outputError reaches it through loggedReason.
func (e *outputError) LogValue() slog.Value {
	attrs := []slog.Attr{slog.String("operation", e.op)}
	exitErr, ok := errors.AsType[*exec.ExitError](e.cause)
	switch {
	case !ok:
		attrs = append(attrs, slog.String("class", cmp.Or(e.class, "did not complete")))
	case exitErr.ExitCode() < 0:
		attrs = append(attrs, slog.String("class", "killed by a signal"))
	default:
		attrs = append(attrs, slog.Int("exit_status", exitErr.ExitCode()), slog.String("class", "exited non-zero"))
	}
	return slog.GroupValue(attrs...)
}

// loggedReason is err as the value of a "reason" log attribute: the
// outputError in its chain, so the logger receives its LogValue and not the
// child's output, and otherwise only the operating system's reason, since
// err can name paths. Neither is read under an engine verdict.
func loggedReason(err error) any {
	if oe, ok := verdict.AsType[*outputError](err); ok {
		return oe
	}
	return verdict.Reason(err)
}

// loggedCall says why the engine's own request in err failed, by httpclient's word for
// it and its sentence, "" where that is not known. As in loggedReason, nothing under an
// engine verdict is read.
func loggedCall(err error) (cause, sentence string) {
	e, ok := verdict.AsType[*weburl.Error](err)
	if !ok {
		return "", ""
	}
	if sentence = httpclient.Describe(e); sentence == httpclient.CauseUnknown.Describe() {
		sentence = ""
	}
	return httpclient.CauseWord(e), strings.TrimSuffix(sentence, ".")
}

// binDiff snapshots dir before fn and returns entries added by fn.
func binDiff(dir string, fn func() error) ([]string, error) {
	before := map[string]bool{}
	if entries, err := os.ReadDir(dir); err == nil {
		for _, e := range entries {
			before[e.Name()] = true
		}
	}
	if err := fn(); err != nil {
		return nil, err
	}
	var added []string
	if entries, err := os.ReadDir(dir); err == nil {
		for _, e := range entries {
			if !before[e.Name()] {
				added = append(added, e.Name())
			}
		}
	}
	slices.Sort(added)
	return added, nil
}

// installNpm installs one npm package globally under the engine's npm
// prefix and symlinks its new bins into the bin dir. Its packages' install
// scripts run only with t.AllowScripts; skipped names those that had one.
func (in *installer) installNpm(ctx context.Context, pkg string, t *Tool, prev []string) (bins, skipped []string, err error) {
	err = ensureManagedDirs(in.toolsDir, in.npmDir(), npmBinDir(in.toolsDir), npmLibDir(in.toolsDir), npmModulesDir(in.toolsDir))
	if err != nil {
		return nil, nil, err
	}
	// npm 12 runs no script it was not told of, npm 11 all of them, and npm 10
	// takes the second switch without knowing it.
	args := []string{fieldInstall, "-g", "--prefix", in.npmDir(), fmt.Sprintf("--ignore-scripts=%t", !t.AllowScripts)}
	if t.AllowScripts {
		args = append(args, "--dangerously-allow-all-scripts")
	} else {
		// npm 10 prepares a git dependency although it was told to run no script.
		// The path is absolute, since a package can bring a true of its own.
		args = append(args, "--script-shell=/bin/true")
	}
	before, err := in.cutoffArg(ctx, "--before")
	if err != nil {
		return nil, nil, err
	}
	args = append(args, before...)
	pmBin := npmBinDir(in.toolsDir)
	added, err := binDiff(pmBin, func() error {
		return in.runPM(ctx, "npm", append(args, pkg+"@"+t.Version)...)
	})
	if err != nil {
		return nil, nil, err
	}
	bins, err = in.linkPMBins(pmBin, added, prev, pkg, func() error {
		return in.uninstallNpm(ctx, pkg)
	})
	if err != nil || t.AllowScripts {
		return bins, nil, err
	}
	skipped = scriptedPackages(npmModulesDir(in.toolsDir), pkg)
	if len(skipped) > 0 {
		in.logf("%s: %s", pkg, strings.TrimPrefix(scriptsHint(skipped), "; "))
	}
	return bins, skipped, nil
}

// cutoffArg is flag with the moment after which no package may have been
// published, or nothing where there is no such moment.
func (in *installer) cutoffArg(ctx context.Context, flag string) ([]string, error) {
	if in.cutoff == nil {
		return nil, nil
	}
	at, err := in.cutoff(ctx)
	if err != nil || at.IsZero() {
		return nil, err
	}
	return []string{flag + "=" + at.Format(time.RFC3339)}, nil
}

// uninstallNpm removes one npm package. npm rebuilds what it keeps, so the
// scripts are off here for every tool.
func (in *installer) uninstallNpm(ctx context.Context, pkg string) error {
	return in.runPM(ctx, "npm", "uninstall", "-g", "--prefix", in.npmDir(), "--ignore-scripts=true", pkg)
}

// anyManagedPython is the uv request for a pip: entry without one: uv takes
// the newest managed interpreter it matches, and downloads one only when none
// does (https://docs.astral.sh/uv/concepts/python-versions/#discovery-of-python-versions).
const anyManagedPython = "3"

// installPip installs one PyPI CLI tool via `uv tool install` (the
// pipx-equivalent primitive: isolated per-tool venv, self-contained
// launcher). `uv pip install --prefix` was tried first and rejected —
// its launcher points at the managed interpreter without the prefix's
// site-packages, so every entry point dies with ModuleNotFoundError.
func (in *installer) installPip(ctx context.Context, pkg string, t *Tool, prev []string) ([]string, error) {
	if err := ensureManagedDirs(in.toolsDir, in.pythonDir(), pythonBinDir(in.toolsDir), pythonToolDir(in.toolsDir), pythonInterpreterDir(in.toolsDir)); err != nil {
		return nil, err
	}
	python := cmp.Or(t.Python, anyManagedPython)
	// The interpreter is named on every install: uv rebuilds a venv not on it
	// but keeps one whose receipt pins a request when none is passed
	// (https://github.com/astral-sh/uv/blob/0.13.6/crates/uv-tool-commands/src/install.rs#L1113),
	// and resolves before replacing the venv (#L924 there). --force would
	// also overwrite another tool's launcher of the same name.
	args := []string{"tool", "install", "--reinstall", "--python", python}
	newer, err := in.cutoffArg(ctx, "--exclude-newer")
	if err != nil {
		return nil, err
	}
	args = append(append(args, newer...), pkg+"=="+t.Version)
	pmBin := pythonBinDir(in.toolsDir)
	added, err := binDiff(pmBin, func() error {
		return in.runPM(ctx, "uv", args...)
	})
	if err != nil {
		return nil, err
	}
	return in.linkPMBins(pmBin, added, prev, pkg, func() error { return in.runPM(ctx, "uv", "tool", "uninstall", pkg) })
}

// ownedBins resolves what a tool owns in dir after a diff-based install: the
// recorded names still present, unioned with the names the diff saw appear.
// The union is what carries ownership across an update — a reinstall over an
// existing binary creates no new entry, so the diff alone erases the record,
// and uninstall acts only on the record, so an erased name is orphaned
// forever. fallback is the conventional bin name, adopted when neither source
// named anything: a first install whose binary already existed, and the one
// thing that lets an already-erased record repair itself.
func ownedBins(dir string, added, prev []string, fallback string) []string {
	owned := map[string]bool{}
	for _, b := range prev {
		if _, err := os.Stat(filepath.Join(dir, b)); err == nil {
			owned[b] = true
		}
	}
	for _, b := range added {
		owned[b] = true
	}
	if len(owned) == 0 && fallback != "" {
		if _, err := os.Stat(filepath.Join(dir, fallback)); err == nil {
			owned[fallback] = true
		}
	}
	out := make([]string, 0, len(owned))
	for b := range owned {
		out = append(out, b)
	}
	slices.Sort(out)
	return out
}

// linkPMBins symlinks package-manager bin entries into the engine bin
// dir and returns the tool's owned bin set. A first install (no prev) that
// cannot link runs undo, the package manager's uninstall, since a failed
// install leaves no record to remove the package by.
func (in *installer) linkPMBins(pmBin string, added, prev []string, pkg string, undo func() error) ([]string, error) {
	owned := ownedBins(pmBin, added, prev, pkgBinName(pkg))
	err := in.linkOwned(pmBin, owned)
	if err != nil && len(prev) == 0 {
		err = errors.Join(err, undo())
	}
	if err != nil {
		return nil, err
	}
	return owned, nil
}

// linkOwned claims every name in owned, then links each to pmBin's entry.
func (in *installer) linkOwned(pmBin string, owned []string) error {
	for _, b := range owned {
		if err := in.claimBin(b); err != nil {
			return err
		}
	}
	for _, b := range owned {
		if err := in.linkBin(b, filepath.Join(pmBin, b)); err != nil {
			return err
		}
	}
	return nil
}

// pkgBinName maps a package ref to its conventional bin name
// (@scope/name -> name).
func pkgBinName(pkg string) string {
	if _, name, found := strings.CutLast(pkg, "/"); found {
		return name
	}
	return pkg
}

// yieldName frees bin/<name> of a link to the app's own tool (Config.Own): a
// command that writes into bin/ itself would write through it, into the app's
// program.
func (in *installer) yieldName(name string) {
	if link := filepath.Join(in.binDir(), name); linkInto(link, ownDir(in.toolsDir)) {
		_ = os.Remove(link)
	}
}

// installCargo builds/installs a crate with binaries landing directly
// in the engine bin dir (cargo --root writes <root>/bin).
func (in *installer) installCargo(ctx context.Context, crate, version string, prev []string, fallback string) ([]string, error) {
	in.yieldName(fallback)
	added, err := binDiff(in.binDir(), func() error {
		return in.runPM(ctx, "cargo", "install", crate,
			"--version", strings.TrimPrefix(version, "v"), "--root", in.toolsDir)
	})
	if err != nil {
		return nil, err
	}
	return ownedBins(in.binDir(), added, prev, fallback), nil
}

// installGo `go install`s a module with GOBIN pointed at the bin dir.
func (in *installer) installGo(ctx context.Context, module, version string, prev []string, fallback string) ([]string, error) {
	ver := version
	if !strings.HasPrefix(ver, "v") {
		ver = "v" + ver
	}
	in.yieldName(fallback)
	added, err := binDiff(in.binDir(), func() error {
		return in.runPM(ctx, "go", "install", module+"@"+ver)
	})
	if err != nil {
		return nil, err
	}
	return ownedBins(in.binDir(), added, prev, fallback), nil
}

// installManual runs a user-provided shell command with the engine's
// path variables exported. The command is responsible for placing
// binaries in $BIN (or $OPT for larger trees).
func (in *installer) installManual(ctx context.Context, name string, t *Tool, prev []string) ([]string, error) {
	if strings.TrimSpace(t.Install) == "" {
		return nil, fmt.Errorf("manual tool %s has no install command", name)
	}
	optDir := filepath.Join(in.optDir(), name)
	if err := ensureManagedDirs(in.toolsDir, in.optDir(), optDir); err != nil {
		return nil, err
	}
	in.yieldName(derivedProbeName(name, t))
	added, err := binDiff(in.binDir(), func() error {
		return in.runShell(ctx, t.Install, t.Version, optDir)
	})
	if err != nil {
		return nil, err
	}
	probe := t.Probe
	if probe == "" {
		probe = name
	}
	if _, err := os.Stat(filepath.Join(in.binDir(), probe)); err != nil {
		return nil, fmt.Errorf("install command finished but %s is not in the bin dir", probe)
	}
	return ownedBins(in.binDir(), append(added, probe), prev, probe), nil
}

// runShell executes a manual install/uninstall command under bash with
// the documented variables in the environment. The arch spellings
// cover the naming conventions upstream release artifacts actually use
// (self-documenting OR names: the value is the left side on amd64, the
// right side on arm64).
func (in *installer) runShell(ctx context.Context, command, version, optDir string) error {
	// The interpreter is pinned; the script's own PATH is not, because reaching
	// the managed tools is what the escape hatch is for.
	cmd, err := systemCommand(ctx, "bash", "-c", command)
	if err != nil {
		return err
	}
	arm := runtime.GOARCH == goarchARM64
	pick := func(amd, a64 string) string {
		if arm {
			return a64
		}
		return amd
	}
	cmd.Env = append(in.pmEnv(),
		"VERSION="+version,
		"VERSION_NOPFX="+strings.TrimPrefix(version, "v"),
		"BIN="+in.binDir(),
		"TOOLS="+in.toolsDir,
		"OPT="+optDir,
		"ARCH_AMD64_OR_ARM64="+pick(goarchAMD64, goarchARM64),
		"ARCH_X64_OR_ARM64="+pick("x64", goarchARM64),
		"ARCH_X86_64_OR_AARCH64="+pick("x86_64", "aarch64"),
		"ARCH_X64_OR_AARCH64="+pick("x64", "aarch64"),
		"ARCH_X86_64_OR_ARM64="+pick("x86_64", goarchARM64),
	)
	return in.runStreamed(ctx, cmd, "install command")
}

// --- uninstall ---

// removeBins removes each bin/ name; one already gone counts as removed.
func (in *installer) removeBins(bins []string) error {
	for _, b := range bins {
		switch err := os.Remove(filepath.Join(in.binDir(), b)); {
		case err == nil:
			in.logf("removed %s", b)
		case !errors.Is(err, fs.ErrNotExist):
			return oserr.Failure("remove bin/"+b, err)
		}
	}
	return nil
}

// removableBins applies claimBin to every recorded bin name, except that go,
// cargo and manual installs write regular files straight into bin/, so for
// them a regular file is also the recorded output. It returns the names to
// remove: a link another tool has since pointed into its own tree is left.
// The orphan sweep passes manual.
func (in *installer) removableBins(name, kind string, st *ToolStatus) ([]string, error) {
	direct := kind == SourceGo || kind == SourceCargo || kind == SourceManual
	own := []string{filepath.Join(in.optDir(), name)}
	switch kind {
	case SourceNpm:
		own = append(own, in.npmDir())
	case SourcePip:
		own = append(own, in.pythonDir())
	}
	if at := invalidRecordedBin(st); at != "" {
		return nil, fmt.Errorf("recorded %s of %s is not named by one path component", at, name)
	}
	var keep []string
	for _, b := range slices.Concat(st.Bins, st.PMBins) {
		link := filepath.Join(in.binDir(), b)
		info, err := os.Lstat(link)
		switch {
		case errors.Is(err, fs.ErrNotExist):
			continue
		case err == nil && direct && info.Mode().IsRegular():
		default:
			if err := in.claimBin(b); err != nil {
				return nil, err
			}
			if !linkInto(link, own...) {
				in.logf("left bin/%s: it now points into another tool's install", b)
				continue
			}
		}
		keep = append(keep, b)
	}
	return keep, nil
}

// errBackendUninstall marks an uninstall whose bins and opt dir are gone but
// whose package manager or uninstall command failed: the caller drops the
// state row and fails the job.
var errBackendUninstall = errors.New("uninstall failed")

// uninstall removes a tool's engine-owned footprint: recorded bin
// symlinks, versioned opt dirs, and (for pm backends) the package
// itself. It never touches files the engine has no record of, and refuses
// the whole removal before changing anything when a recorded bin name now
// holds something else (removableBins). A failed backend uninstall still
// removes the rest and is returned matching errBackendUninstall.
func (in *installer) uninstall(ctx context.Context, name string, t *Tool, st *ToolStatus) error {
	kind, ref, _ := strings.Cut(t.Source, ":")
	bins, err := in.removableBins(name, kind, st)
	if err != nil {
		return err
	}
	if kind == SourceApt {
		// Nothing recorded to undo (its files are in /usr, not this
		// engine's bin/opt), and removing the package could take an
		// image dependency with it. Dropping the entry stops it being
		// reinstalled; a container recreate removes the rest.
		in.logf("dropped the %s entry. The Debian package stays until the container is recreated, because apt packages are not on the persistent volume", name)
		return nil
	}
	backendErr := in.uninstallBackend(ctx, name, kind, ref, t)
	if err := in.removeBins(bins); err != nil {
		return errors.Join(err, backendErr)
	}
	if err := os.RemoveAll(filepath.Join(in.optDir(), name)); err != nil {
		return errors.Join(oserr.Failure("remove opt/"+name, err), backendErr)
	}
	if backendErr != nil {
		return backendErr
	}
	in.logf("uninstalled %s", name)
	return nil
}

// uninstallBackend runs the package manager's or the manual script's own
// uninstall.
func (in *installer) uninstallBackend(ctx context.Context, name, kind, ref string, t *Tool) error {
	var label string
	var err error
	switch kind {
	case SourceNpm:
		label, err = "npm uninstall", in.uninstallNpm(ctx, ref)
	case SourcePip:
		label, err = "uv tool uninstall", in.runPM(ctx, "uv", "tool", "uninstall", ref)
	case SourceManual:
		if strings.TrimSpace(t.Uninstall) != "" {
			label, err = "the uninstall command", in.runShell(ctx, t.Uninstall, t.Version, filepath.Join(in.optDir(), name))
		}
	}
	if err != nil {
		return fmt.Errorf("%w: %s of %s: %w", errBackendUninstall, label, name, err)
	}
	return nil
}
