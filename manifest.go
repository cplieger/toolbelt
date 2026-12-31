package toolbelt

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"sync"
	"syscall"
	"time"

	"github.com/cplieger/go/core/filesafe"
	"github.com/cplieger/go/core/jsonx"
	"github.com/cplieger/go/core/slogx"
	"github.com/cplieger/toolbelt/v3/internal/heldlog"
	"github.com/cplieger/toolbelt/v3/internal/oserr"
	"github.com/cplieger/toolbelt/v3/internal/serverlock"
	"github.com/cplieger/toolbelt/v3/internal/storefault"
)

// Tool is one manifest entry: the user's intent for a single tool.
// Every field except the map key (the tool name) is optional; empty
// Source/Version/Requires hydrate from the catalog when the tool is
// installed or updated.
type Tool struct {
	// Release carries the registry's install hints for a release-backed
	// tool (see ReleaseHints). Hydrated from the catalog; a user editing
	// the manifest by hand needs none of it, because the matcher's
	// heuristic is what runs without one.
	Release *ReleaseHints `json:"release,omitempty"`
	// Source locates the install definition: "aqua:cli/cli",
	// "npm:pyright", "pip:x", "cargo:x", "go:golang.org/x/tools/gopls",
	// or "manual". Empty = hydrate from the catalog.
	Source string `json:"source,omitempty"`
	// Version is the concrete version exactly as its source spells it —
	// a forge tag or registry semver for most kinds, a Debian version
	// (epoch and all) for apt:, a PEP 440 version for pip:. Never a
	// range; the legal alphabet per source is versionpolicy.go.
	// Empty = resolve latest when the tool is actively installed.
	Version string `json:"version,omitempty"`
	// Description is display text (catalog-provided or user-written).
	Description string `json:"description,omitempty"`
	// Origin records provenance for linked entries, e.g. "mcp:<name>"
	// for a tool created from an MCP add flow.
	Origin string `json:"origin,omitempty"`
	// Install is the shell command for Source == "manual". It runs via
	// bash with VERSION, BIN, TOOLS, OPT and ARCH_* in the environment.
	Install string `json:"install,omitempty"`
	// Uninstall optionally overrides cleanup for Source == "manual".
	Uninstall string `json:"uninstall,omitempty"`
	// Probe is the bin name whose presence marks the tool installed
	// (manual installs only; other sources derive it). Defaults to the
	// tool name.
	Probe string `json:"probe,omitempty"`
	// Python is the uv interpreter request for a pip: entry, a bare
	// version such as "3.14", passed as `uv tool install --python`. Empty
	// builds on the newest engine-managed interpreter (or uv's newest
	// download). Only a pip: or not-yet-hydrated entry may carry one.
	Python string `json:"python,omitempty"`
	// Requires lists other manifest/catalog tool names that must be
	// installed before (or alongside) this one, e.g. jdtls -> java.
	// Backend-level needs (npm->node, pip->uv, cargo->rust, go->go)
	// are implied and need not be listed.
	Requires []string `json:"requires,omitempty"`
	// VersionArgs are the arguments that make this tool print its
	// version, e.g. ["--version"] or ["version"]. Declaring them makes
	// the install probe verify the ANSWER: the tool is executed and its
	// output must contain the recorded version, so a binary that is
	// present but is the wrong version counts as not installed and is
	// reinstalled. Empty means the probe runs the tool with --version
	// and only requires that it answers at all (the version stays
	// unproven). Hydrated from the catalog when unset.
	VersionArgs []string `json:"version_args,omitempty"`
	// Pin freezes the version: update runs skip this tool.
	Pin bool `json:"pin,omitempty"`
	// AllowScripts lets the packages of an npm: entry run their install
	// scripts, with every right of this process. Without it none runs, and
	// ToolStatus.SkippedScripts names the packages that had one. The catalog
	// cannot set it. Only an npm: or not-yet-hydrated entry may carry it.
	AllowScripts bool `json:"allow_scripts,omitempty"`
	// Prereleases lets an update take a version its maker marks as not
	// finished, when it is the highest there is. False keeps an update to
	// releases, a lower one too where a prerelease is installed. Nil means as
	// the version is: a tool on a prerelease goes on to newer ones, and a first
	// version may be one where the maker has nothing else. The catalog cannot set it. A manual or apt: entry may not have it true.
	Prereleases *bool `json:"prereleases,omitempty"`
	// Disabled marks the entry a template: recorded intent whose
	// install is explicitly bypassed. The reconciler uninstalls a
	// disabled tool's engine-owned footprint and keeps the entry.
	// Absent (false) means enabled — presence in the manifest is
	// intent to have the tool installed.
	Disabled bool `json:"disabled,omitempty"`
}

// Manifest is the tools.json document (schema ManifestVersion).
type Manifest struct {
	Tools map[string]Tool `json:"tools"`
	// Comment is a single reserved documentation key preserved across
	// engine rewrites (seed how-to text). Other unknown JSON keys are
	// NOT preserved; the manifest is not a general round-tripping
	// document.
	Comment []string `json:"_comment,omitempty"`
	Version int      `json:"version"`
	// MinReleaseAgeDays is how many days a version must have been out before an
	// update of all tools, or a first install, takes it. 0 waits for nothing.
	// Engine.SetSettings writes it.
	MinReleaseAgeDays int `json:"min_release_age_days,omitempty"`
}

// ToolStatus is the engine-owned per-tool machine state.
type ToolStatus struct {
	// UpdatedAt is when this status last changed.
	UpdatedAt time.Time `json:"updated_at"`
	// InstalledAt is when InstalledVersion was installed; zero on a row
	// recorded before the field existed, until its next install.
	InstalledAt time.Time `json:"installed_at,omitzero"`
	// Seen is a version that waits (Manifest.MinReleaseAgeDays), remembered from
	// one update to the next.
	Seen SeenVersion `json:"seen,omitzero"`
	// Refused is the last version that failed its install check while an older one
	// stayed in use.
	Refused RefusedVersion `json:"refused,omitzero"`
	// Replaced is the working version that a package manager's install writes over,
	// from before it starts until the new one has passed its check.
	Replaced ReplacedVersion `json:"replaced,omitzero"`
	// InstalledVersion is the version last installed successfully.
	InstalledVersion string `json:"installed_version,omitempty"`
	// Source is where InstalledVersion came from, "" on a row recorded before the
	// field existed.
	Source string `json:"source,omitempty"`
	// Python is the Tool.Python request the installed venv was built
	// with; a manifest request that differs makes the next install rebuild it.
	Python string `json:"python,omitempty"`
	// LastError is the failure message of the most recent install
	// attempt; cleared on success.
	LastError string `json:"last_error,omitempty"`
	// Checksum records how the installed artifact's integrity was
	// established: "verified" (it matched the checksum the publisher or
	// GitHub states) or "unverified" (neither states one). Empty for sources without artifact checksums (npm, pip,
	// cargo, go, manual). This is the durable answer to "was this tool
	// installed unverified?".
	Checksum string `json:"checksum,omitempty"`
	// Signed is the last version in use that its publisher's own build signed, as
	// GitHub's attestation showed. A person who takes one without ends it.
	Signed string `json:"signed,omitempty"`
	// SignedBy is the GitHub number of the repository whose build signed it. A name
	// can go to somebody else, the number cannot.
	SignedBy int64 `json:"signed_by,omitempty"`
	// Bins are the names this tool owns in the bin dir (symlinks),
	// removed on uninstall.
	Bins []string `json:"bins,omitempty"`
	// PMBins are package-manager bin names discovered by diffing the
	// pm's bin dir (npm/pip), symlinked into the bin dir.
	PMBins []string `json:"pm_bins,omitempty"`
	// SkippedScripts names, sorted, the npm packages of the last install whose
	// install script did not run.
	SkippedScripts []string `json:"skipped_scripts,omitempty"`
	// AllowScripts is the Tool.AllowScripts the last install ran with; a
	// manifest entry that differs makes the next install run again.
	AllowScripts bool `json:"allow_scripts,omitempty"`
}

// SeenVersion is ToolStatus.Seen.
type SeenVersion struct {
	// Since is when it came out, or when an update first saw it where its source
	// does not say.
	Since   time.Time `json:"since"`
	Version string    `json:"version"`
	// Source is the row's source then. Another source starts anew.
	Source string `json:"source"`
}

// RefusedVersion is ToolStatus.Refused.
type RefusedVersion struct {
	At time.Time `json:"at"`
	// Choice is the version with the row's choices (refusalOf): another choice is
	// tried at once.
	Choice string `json:"choice"`
}

// ReplacedVersion is ToolStatus.Replaced.
type ReplacedVersion struct {
	Version string `json:"version"`
	Python  string `json:"python,omitempty"`
	// AllowScripts is ToolStatus.AllowScripts of that version.
	AllowScripts bool `json:"allow_scripts,omitempty"`
	// Answered is set when it ended its check without an error status, which a
	// crash of the new one is held against.
	Answered bool `json:"answered,omitempty"`
}

// owned reports whether the engine has recorded install state for the
// tool — the gate for uninstalling anything. Unmanaged files (same
// name, never installed by this engine) are never touched.
func (s *ToolStatus) owned() bool {
	return s.InstalledVersion != "" || len(s.Bins) > 0 || len(s.PMBins) > 0
}

// State is the tools-state.json document.
type State struct {
	Tools map[string]ToolStatus `json:"tools"`
}

const (
	// manifestFile and stateFile name the store's files in errors by base
	// name: their text reaches job records and the engine's log lines, never the
	// config dir's path.
	manifestFile = "tools.json"
	stateFile    = "tools-state.json"
	// maxStoreFileBytes bounds the tools.json and state reads at the 8 MiB
	// jsonx's DefaultLimits refuses past, so a larger file is unreadable
	// before it is held in memory.
	maxStoreFileBytes = 8 << 20
)

// store owns tools.json (user intent) and tools-state.json (machine
// state). It is the ONLY writer of both files; every read-modify-write
// runs under mu (lock). The manifest is re-read on each access, so a valid
// out-of-band hand edit is picked up on the next operation; an absent or
// unreadable one is answered from applied until SyncManifest adopts it.
type store struct {
	seed *Manifest
	log  *slog.Logger
	// gate holds what log takes while mu is held (lock).
	gate *heldlog.Gate
	// open, when set under mu, replaces the manifest's open, so a test can
	// fail a read of a regular file as a broken mount does.
	open func(path string) (*os.File, error)
	// lists is held by a save, against another server's (lockToSave).
	lists *serverlock.Lock
	// saving is held around lists, which this process's own saves would else poll for.
	saving       sync.Mutex
	manifestPath string
	statePath    string
	// applied is the read the store last wrote or adopted; its zero kind
	// means none (a store New did not initialise).
	applied manifestRead
	// looked is the digest of the last tools.json warnUnknownWord looked at.
	looked [sha256.Size]byte
	mu     sync.Mutex
	// foreign marks an engine write whose base was valid bytes the store had
	// not written, so SyncManifest applies the result although applied holds it.
	foreign bool
	// broken says that the last read of a tools.json that was good before found one
	// the engine cannot use (tellChangeLocked).
	broken bool
}

func newStore(configDir string, seed *Manifest, log *slog.Logger) *store {
	log, gate := heldlog.New(log)
	return &store{
		seed:         seed,
		log:          log,
		gate:         gate,
		lists:        serverlock.New(log, filepath.Join(configDir, listLockFile)),
		manifestPath: filepath.Join(configDir, manifestFile),
		statePath:    filepath.Join(configDir, stateFile),
	}
}

// lock takes mu and returns its release, which frees mu and then lets the
// gate deliver what log took under it (heldlog).
func (s *store) lock() (unlock func()) {
	s.mu.Lock()
	s.gate.Hold()
	return func() {
		s.mu.Unlock()
		s.gate.Release()
	}
}

// initFiles adopts the first read of the manifest: a valid file as it is,
// an absent one as the seed, written. An unreadable or wrong-version
// manifest is an error, since the engine neither guesses at nor rewrites what a
// person wrote, and is adopted as such, so that an absence after it never reads
// as the seed. Called once at engine start.
func (s *store) initFiles() error {
	kind, err := s.adoptFirst()
	if kind != SeenAbsent {
		return err // without a lock on it, so that a start waits for nobody
	}
	unlock, err := s.lockToSave()
	if err != nil {
		return err
	}
	defer unlock()
	if r := s.readManifestLocked(); r.kind != SeenAbsent {
		return s.adoptLocked(&r) // another server's seed
	}
	return s.writeSeedLocked()
}

func (s *store) adoptFirst() (SeenKind, error) {
	defer s.lock()()
	r := s.readManifestLocked()
	if r.kind == SeenAbsent {
		return r.kind, nil
	}
	return r.kind, s.adoptLocked(&r)
}

func (s *store) adoptLocked(r *manifestRead) error {
	s.applied = *r
	if r.kind == SeenUnreadable {
		return r.err
	}
	return nil
}

// writeSeedLocked is the only write of the seed.
func (s *store) writeSeedLocked() error {
	return s.writeManifestLocked(s.seedManifest())
}

// seedManifest returns a deep copy of the configured seed (or an empty
// manifest) so later mutations never write through into Config.Seed.
func (s *store) seedManifest() *Manifest {
	if s.seed == nil {
		return &Manifest{Version: ManifestVersion, Tools: map[string]Tool{}}
	}
	cp := *s.seed
	cp.Version = ManifestVersion
	cp.Comment = slices.Clone(s.seed.Comment)
	cp.Tools = make(map[string]Tool, len(s.seed.Tools))
	maps.Copy(cp.Tools, s.seed.Tools)
	return &cp
}

// readManifestLocked is every read of tools.json, so each can be the one that finds a
// mistake or its repair. It requires the caller to hold mu.
func (s *store) readManifestLocked() manifestRead {
	r := s.readFileLocked()
	s.tellChangeLocked(&r)
	return r
}

// readFileLocked requires the caller to hold mu. It follows a final
// symlink and opens without blocking, so a FIFO at the path is refused as
// not a regular file instead of holding mu until a writer appears.
func (s *store) readFileLocked() manifestRead {
	open := s.open
	if open == nil {
		open = func(path string) (*os.File, error) { return os.OpenFile(path, os.O_RDONLY|syscall.O_NONBLOCK, 0) }
	}
	f, err := open(s.manifestPath)
	if errors.Is(err, fs.ErrNotExist) {
		return manifestRead{kind: SeenAbsent}
	}
	if err != nil {
		// A socket's open fails with ENXIO before any descriptor exists to refuse.
		if info, serr := os.Stat(s.manifestPath); serr == nil && !info.Mode().IsRegular() {
			return manifestRead{kind: SeenUnreadable, err: fmt.Errorf("%s: %w", manifestFile, filesafe.ErrNotRegular)}
		}
		return manifestRead{kind: SeenUnreadable, err: oserr.Failure(manifestFile, err)}
	}
	defer func() { _ = f.Close() }()
	info, err := f.Stat()
	if err != nil {
		return manifestRead{kind: SeenUnreadable, err: oserr.Failure(manifestFile, err)}
	}
	if !info.Mode().IsRegular() {
		return manifestRead{kind: SeenUnreadable, err: fmt.Errorf("%s: %w", manifestFile, filesafe.ErrNotRegular)}
	}
	data, err := filesafe.ReadBoundedFile(context.Background(), f, maxStoreFileBytes)
	if errors.Is(err, filesafe.ErrFileTooLarge) {
		return manifestRead{kind: SeenUnreadable, oversize: true, err: fmt.Errorf("%s: %w", manifestFile, invalidManifest(fmt.Errorf("read: %w", err)))}
	}
	if err != nil {
		return manifestRead{kind: SeenUnreadable, err: oserr.Failure("read "+manifestFile, err)}
	}
	m, err := ParseManifest(data)
	if err != nil {
		return manifestRead{kind: SeenUnreadable, data: data, err: fmt.Errorf("%s: %w", manifestFile, err)}
	}
	s.warnUnknownWord(data)
	return manifestRead{kind: SeenValid, data: data, m: m}
}

// warnUnknownWord names the place of the first word in data, a tools.json that
// ParseManifest took, that Manifest does not define: a misspelled one says
// nothing to the engine. It says it once for each edit of the file.
func (s *store) warnUnknownWord(data []byte) {
	sum := sha256.Sum256(data)
	if sum == s.looked {
		return
	}
	s.looked = sum
	if _, err := parseManifest(data, true); err != nil {
		s.log.Warn("tools.list.word_unknown", "detail", "tools.json has a word that is not known here, which is passed over and lost when the file is next saved.", "path", manifestFile, "reason", err)
	}
}

// ParseManifest decodes and validates a tools.json document as the engine
// reads the file, ignoring one leading UTF-8 byte-order mark. A decode
// failure names the byte where the decoder reports one and the field path
// where it can place it, each tool name as [*]; a version other than
// ManifestVersion, or a name, source, version, requires or python value
// outside its grammar, names the field as tools.<name>.<field>. Neither
// quotes a value, and every error matches ErrManifestInvalid. Call it before
// writing tools.json for a user: the engine does nothing over a document it
// refuses.
func ParseManifest(data []byte) (*Manifest, error) {
	return parseManifest(data, false)
}

// parseManifest is ParseManifest; strict also refuses a member Manifest does
// not define, for a document written as sent, where a misspelled key would
// otherwise drop the intent it carries.
func parseManifest(data []byte, strict bool) (*Manifest, error) {
	data = stripBOM(data)
	var m Manifest
	if err := jsonx.Unmarshal(data, &m, jsonx.Limits{RefuseUnknownFields: strict}); err != nil {
		return nil, invalidManifest(fmt.Errorf("parse: %w", jsonDecodeError(err)))
	}
	if m.Version != ManifestVersion {
		return nil, invalidManifest(fmt.Errorf("unsupported manifest schema version, want %d", ManifestVersion))
	}
	if m.Tools == nil {
		m.Tools = map[string]Tool{}
	}
	if err := validateManifest(&m); err != nil {
		return nil, invalidManifest(err)
	}
	return &m, nil
}

const utf8BOM = "\xef\xbb\xbf"

// stripBOM drops one leading UTF-8 byte-order mark: some editors save UTF-8
// with one, and encoding/json refuses it although the JSON behind it is valid.
func stripBOM(data []byte) []byte {
	return bytes.TrimPrefix(data, []byte(utf8BOM))
}

// validateManifest applies ParseManifest's per-row checks. A key and a
// version both become path components (the key is handed to os.RemoveAll on
// uninstall), a source reaches a package manager's argv and a registry URL,
// and a hand edit reaches here without Add's validation. The whole document
// is refused rather than the entry dropped, so the engine reports intent it
// cannot use instead of rewriting it. An error names the key only once the
// key has passed, and the refused field by its grammar, never its value.
func validateManifest(m *Manifest) error {
	if err := validateReleaseAge(m.MinReleaseAgeDays); err != nil {
		return err
	}
	for _, name := range slices.Sorted(maps.Keys(m.Tools)) {
		if !validToolName(name) {
			return errors.New("invalid tool name: a key must be " + toolNameRule)
		}
		t := m.Tools[name]
		if err := validateTool(&t); err != nil {
			return rowFailure(name, err)
		}
	}
	return nil
}

// rowFailure names the manifest path of validateTool's refusal of the row
// name, which must already be a valid tool name.
func rowFailure(name string, err error) error {
	if re, ok := errors.AsType[*rowError](err); ok {
		return fmt.Errorf("tools.%s.%s: %w", name, re.field, re.err)
	}
	return fmt.Errorf("tools.%s: %w", name, err)
}

// fieldSource is the source field's name in a rowError.
const (
	fieldSource  = "source"
	fieldInstall = "install"
)

// rowError is a row check's refusal of one field. Its text is the refusal
// alone; validateManifest adds the manifest path.
type rowError struct {
	err   error
	field string
}

func (e *rowError) Error() string { return e.err.Error() }
func (e *rowError) Unwrap() error { return e.err }

// validateTool checks a row as far as it is filled in: an empty source (a
// row the catalog hydrates) and a manual one without its command pass, since
// resolveRow refuses both before any install.
func validateTool(t *Tool) error {
	if err := validateSourceShape(t.Source); err != nil {
		return &rowError{field: fieldSource, err: err}
	}
	if t.Version != "" && !validVersion(t.Source, t.Version) {
		return &rowError{field: "version", err: versionRejected(t.Source)}
	}
	if err := validatePython(t.Source, t.Python); err != nil {
		return &rowError{field: "python", err: err}
	}
	if err := validateAllowScripts(t); err != nil {
		return &rowError{field: "allow_scripts", err: err}
	}
	if err := validatePrereleases(t); err != nil {
		return &rowError{field: "prereleases", err: err}
	}
	if err := validateRequires(t.Requires); err != nil {
		return &rowError{field: "requires", err: err}
	}
	if err := validateArgs("version_args", t.VersionArgs); err != nil {
		return &rowError{field: "version_args", err: err}
	}
	if t.Probe != "" && !pathComponent(t.Probe) {
		return &rowError{field: "probe", err: errors.New("probe must be one bin name, not a path")}
	}
	return nil
}

// writeManifestLocked refuses a document readManifestLocked would refuse, one
// past the reader's size limit included: persisting one would fail every later
// read and New.
func (s *store) writeManifestLocked(m *Manifest) error {
	data, err := json.MarshalIndent(m, "", "  ")
	if err != nil {
		return err
	}
	data = append(data, '\n')
	if _, err := ParseManifest(data); err != nil {
		return err
	}
	return s.commitManifestLocked(data)
}

// commitManifestLocked writes data as tools.json and makes it the applied
// read. It is every engine write of the manifest.
func (s *store) commitManifestLocked(data []byte) error {
	durable, err := atomicWrite(context.Background(), s.manifestPath, data)
	if err != nil {
		return storefault.Wrap(fmt.Errorf("write %s: %w", manifestFile, err))
	}
	s.applied = manifestRead{kind: SeenValid, data: data}
	s.looked = sha256.Sum256(data)
	if !durable {
		// Intent is recoverable (the file is user-editable and re-read
		// per operation), so a non-durable manifest commit is reported
		// rather than failed — unlike the state file below, which gates
		// pruning and must never claim more than it can stand behind.
		s.log.Warn("tools.list.not_durable", "detail", "tools.json is saved, but the disk did not confirm it.", "path", manifestFile, "reason", errNotDurable)
	}
	return nil
}

// publishFile is filesafe.WriteFile, a package var so durability tests can
// inject a failing write (ENOSPC) and a non-durable commit at the
// state-write barrier.
var publishFile = filesafe.WriteFile

// atomicWrite publishes one engine-owned file. A published write returns
// durable false with no error when a directory on its path could not be
// flushed. Its error names no path: the caller names the file. filesafe's own
// lines are dropped, since New says once who else reaches ConfigDir and the
// caller reports a write that is not durable.
func atomicWrite(ctx context.Context, path string, data []byte) (durable bool, err error) {
	if err = os.MkdirAll(filepath.Dir(path), managedDirMode); err != nil {
		return false, oserr.Reduce(err)
	}
	res, err := publishFile(ctx, path, data, filesafe.WithMode(engineFileMode), noFilesafeLog)
	return res.Durable, oserr.Reduce(err)
}

var noFilesafeLog = filesafe.WithLogger(slog.New(slog.DiscardHandler))

// engineFileMode is what the engine asks for on everything it writes under
// ConfigDir: a manual row's commands can hold a secret.
const engineFileMode os.FileMode = 0o600

// probeWritable is a package var so tests can stand in for a read-only
// volume, which a test running as root cannot stage.
var probeWritable = filesafe.ProbeWritable

// verifyConfigWritable proves configDir can stage a file the way every store
// write does: create it, write and sync a byte, set its mode. New writes
// nothing over an existing manifest, so without it a read-only volume first
// fails at an install's state commit, after the tool is on disk with no
// recorded owner. A teardown-only failure is a Warn: the store's writes
// rename the temp away and never unlink it. reach is who else can read such a
// file, nil for nobody.
func verifyConfigWritable(log *slog.Logger, configDir string) (reach *filesafe.Reach, err error) {
	res, err := probeWritable(context.Background(), configDir, filesafe.WithMode(engineFileMode), noFilesafeLog)
	if err != nil {
		return nil, oserr.Failure("probe ConfigDir", err)
	}
	if res.OK() {
		return res.Reach, nil
	}
	if res.Writable() {
		log.Warn("tools.folder.test_file_not_removed", "detail", "The folder of tools.json can be written to, but the test file in it could not be taken away again.",
			"stage", res.Phase.String(), "name", res.Name, "leaked", res.Leaked, "reason", slogx.Reason(res.Err))
		return res.Reach, nil
	}
	return nil, fmt.Errorf("ConfigDir is not writable (%s failed): %w", res.Phase, oserr.Reduce(res.Err))
}

// LoadManifest reads the manifest file under the store lock and returns a
// copy of the parsed result (Tool values are copied by value; callers must
// not mutate maps/slices inside them). It is a verb because it costs real
// work per call — the lock, a file read and a JSON decode — and a caller
// that treated it as a field access would pay for all three in a loop.
// Named for the file it loads, beside MutateManifest. An absent or
// unreadable file answers as store.base gives it, never as an empty manifest.
func (s *store) LoadManifest() (*Manifest, error) {
	defer s.lock()()
	r := s.readManifestLocked()
	m, err := s.base(&r, false)
	if err != nil {
		return nil, baseError(err)
	}
	return m, nil
}

// baseError is a refused store.base as a caller gets it. A tools.json the
// engine refuses matches ErrManifestInvalid, named without its host path,
// since the person fixes the file rather than retrying; anything else is a
// store fault.
func baseError(err error) error {
	if me, ok := errors.AsType[*manifestError](err); ok {
		return fmt.Errorf("%s on disk is invalid: %w", manifestFile, me)
	}
	return storefault.Wrap(err)
}

// MutateManifest applies fn to the manifest a merge builds on (store.base)
// and persists the result atomically, all under the store lock. fn
// returning an error aborts without writing.
func (s *store) MutateManifest(fn func(*Manifest) error) error {
	unlock, err := s.lockToSave()
	if err != nil {
		return err
	}
	defer unlock()
	r := s.readManifestLocked()
	m, err := s.base(&r, true)
	if err != nil {
		return baseError(err)
	}
	if err := fn(m); err != nil {
		return err
	}
	foreign := r.kind == SeenValid && !s.applied.same(&r)
	if err := s.writeManifestLocked(m); err != nil {
		return err
	}
	s.foreign = s.foreign || foreign
	return nil
}

// State returns the current machine state. Only an absent file reads as
// empty; any other failure matches ErrStateUnreadable and is a storefault, so
// the REST handler answers it 500 with fixed text.
func (s *store) State() (State, error) {
	defer s.lock()()
	return s.readStateLocked()
}

// readStateLocked opens like readManifestLocked, so a FIFO is refused
// instead of holding mu. A refused file is left in place: answering it as
// empty would let the next MutateState erase the record of every install.
func (s *store) readStateLocked() (State, error) {
	open := s.open
	if open == nil {
		open = func(path string) (*os.File, error) { return os.OpenFile(path, os.O_RDONLY|syscall.O_NONBLOCK, 0) }
	}
	f, err := open(s.statePath)
	if errors.Is(err, fs.ErrNotExist) {
		return State{Tools: map[string]ToolStatus{}}, nil
	}
	if err != nil {
		return State{}, storefault.Wrap(fmt.Errorf("%w: %w", ErrStateUnreadable, oserr.Failure(stateFile, err)))
	}
	defer func() { _ = f.Close() }()
	info, err := f.Stat()
	if err != nil {
		return State{}, storefault.Wrap(fmt.Errorf("%w: %w", ErrStateUnreadable, oserr.Failure(stateFile, err)))
	}
	if !info.Mode().IsRegular() {
		return State{}, storefault.Wrap(fmt.Errorf("%w: %s is not a regular file", ErrStateUnreadable, stateFile))
	}
	data, err := filesafe.ReadBoundedFile(context.Background(), f, maxStoreFileBytes)
	if err != nil {
		return State{}, storefault.Wrap(fmt.Errorf("%w: %w", ErrStateUnreadable, oserr.Failure("read "+stateFile, err)))
	}
	st, err := decodeState(data)
	if err != nil {
		return State{}, storefault.Wrap(fmt.Errorf("%w: %s: %w", ErrStateUnreadable, stateFile, err))
	}
	return st, nil
}

// decodeState decodes a state document strictly: an unknown member, a
// missing or null tools object, a null row or a recorded bin name that is
// not one path component is refused, since every row's bins are later
// joined onto bin/ for removal and the install check. Every member any
// release wrote is still a ToolStatus field.
func decodeState(data []byte) (State, error) {
	var doc struct {
		Tools map[string]*ToolStatus `json:"tools"`
	}
	if err := jsonx.Unmarshal(data, &doc, jsonx.Limits{RefuseUnknownFields: true}); err != nil {
		return State{}, jsonDecodeError(err)
	}
	if doc.Tools == nil {
		return State{}, errors.New("no tools object")
	}
	st := State{Tools: make(map[string]ToolStatus, len(doc.Tools))}
	for name, row := range doc.Tools {
		if row == nil {
			return State{}, errors.New("a tools row is null")
		}
		if at := invalidRecordedBin(row); at != "" {
			return State{}, fmt.Errorf("tools[*].%s is not one path component", at)
		}
		st.Tools[name] = *row
	}
	return st, nil
}

// MutateState applies fn to the machine state and persists it durably.
// The state file is the engine's record of what is installed, and an
// install's commit point: it gates pruning superseded versions, so a
// write that failed — or landed without reaching stable storage — is an
// ERROR the caller must fail on, not a warning. Failing here leaves the
// previous state file intact (filesafe publishes by rename).
func (s *store) MutateState(fn func(*State)) error {
	unlock, err := s.lockToSave()
	if err != nil {
		return err
	}
	defer unlock()
	st, err := s.readStateLocked()
	if err != nil {
		return err
	}
	fn(&st)
	data, err := json.MarshalIndent(st, "", "  ")
	if err != nil {
		return fmt.Errorf("marshal state: %w", err)
	}
	data = append(data, '\n')
	if _, err = decodeState(data); err != nil {
		return fmt.Errorf("%s could not be read again: %w", stateFile, err)
	}
	durable, err := atomicWrite(context.Background(), s.statePath, data)
	if err != nil {
		return storefault.Wrap(fmt.Errorf("write %s: %w", stateFile, err))
	}
	if !durable {
		return storefault.Wrap(fmt.Errorf("write %s: %w", stateFile, errNotDurable))
	}
	return nil
}

// setToolStatus records a status update for one tool.
func (s *store) setToolStatus(name string, fn func(*ToolStatus)) error {
	return s.MutateState(func(st *State) {
		cur := st.Tools[name]
		fn(&cur)
		cur.UpdatedAt = time.Now().UTC()
		st.Tools[name] = cur
	})
}

// dropToolStatus removes a tool's machine state entirely (uninstall).
func (s *store) dropToolStatus(name string) error {
	return s.MutateState(func(st *State) {
		delete(st.Tools, name)
	})
}
