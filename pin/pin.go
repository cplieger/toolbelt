package pin

import (
	"cmp"
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"maps"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/cplieger/go/core/filesafe"
	"github.com/cplieger/go/httpclient/v2"
	"github.com/cplieger/go/unpack"
	"github.com/cplieger/toolbelt/v3/internal/heldlog"
	"github.com/cplieger/toolbelt/v3/internal/oserr"
	"github.com/cplieger/toolbelt/v3/internal/retain"
	"github.com/cplieger/toolbelt/v3/internal/serverlock"
	"github.com/cplieger/toolbelt/v3/internal/weburl"
	"github.com/cplieger/toolbelt/v3/internal/writers"
)

// Layout and protocol constants.
const (
	// sentinelName marks a version directory as completely installed. It lives
	// INSIDE the directory it describes, so it cannot drift from the artifact
	// it vouches for, and it is written LAST.
	sentinelName = ".complete"
	// sentinelMaxBytes bounds the sentinel read: it holds one version, a
	// path component of at most 255 bytes, and a newline.
	sentinelMaxBytes = 256
	// versionsSuffix names the version-addressed installation root, appended to
	// the release name under Root.
	versionsSuffix = "-versions"
	// stateFile names the diagnostic state record in the versions directory.
	// Dot-prefixed, so no version can share its name.
	stateFile = ".state.json"
	// staleTempAge is the age past which a state-record temp in the versions
	// directory is a crash orphan; one write holds its temp for milliseconds.
	staleTempAge = time.Hour
	// lockFile is held by an operation, against another server's.
	lockFile = ".lock"
	// stagePrefix prefixes every in-progress staging tree under the
	// installation root. Dot-prefixed so no version scan and no bare-name PATH
	// lookup can reach it.
	stagePrefix = ".stage-"
	// keptPrefix leads the name of a directory an install moves a person's into.
	keptPrefix = ".kept-"

	// dirMode and fileMode are what this package REQUESTS. Nothing reads them
	// back: a filesystem that stores something wider is the operator's choice.
	dirMode  os.FileMode = 0o755
	fileMode os.FileMode = 0o600
)

// Bounded deadlines for every external command. A wedged artifact must not stall
// a start forever.
const (
	probeTimeout     = 10 * time.Second
	assertionTimeout = 10 * time.Second
)

// Retry and retention policy. One retained predecessor is what makes a bad
// activation recoverable without a rollback journal.
const (
	defaultMaxAttempts = 4
	retryBackoff       = 30 * time.Second
	maxRetryBackoff    = 10 * time.Minute
	retainPredecessors = 1
)

// Reason explains a withheld readiness verdict. It is an enum rather than a
// string because the wording a consumer shows its own users is the consumer's:
// the library owns only the distinction between the states.
type Reason uint8

// The readiness reasons, in the order a start walks them.
const (
	// ReasonReady means readiness is not withheld. Its String is empty.
	ReasonReady Reason = iota
	// ReasonInstalling means the first attempt of this process is still in
	// flight and no version has ever been activated.
	ReasonInstalling
	// ReasonRetrying means an attempt failed and another one is scheduled.
	ReasonRetrying
	// ReasonUnavailable means no version is active and no further attempt is
	// scheduled. Only a repair plus [Manager.Rescan], or a fresh process, can
	// clear it.
	ReasonUnavailable
	// ReasonAssertion means a version is active but a Required assertion could
	// not be asserted against it, so a guarantee the install depends on does
	// not hold.
	ReasonAssertion
)

// String returns a short, package-agnostic description of the reason, and "" for
// [ReasonReady].
func (r Reason) String() string {
	switch r {
	case ReasonReady:
		return ""
	case ReasonInstalling:
		return "installing"
	case ReasonRetrying:
		return "install retrying"
	case ReasonUnavailable:
		return "unavailable"
	case ReasonAssertion:
		return "required assertion not enforced"
	}
	return "unavailable"
}

// phase is where the manager is in the install lifecycle. It is unexported
// because [Reason] is the only distinction a caller needs; the phases exist to
// tell "still installing" from "retrying" from "gave up".
type phase uint8

const (
	phaseIdle phase = iota
	phaseInstalling
	phaseRetrying
	phaseReady
	phaseFailed
)

// stateRecord is the diagnostic record written to <Root>/<Name>-versions/.state.json for
// an operator reading the volume. None of it is an input to [Manager.Ready]:
// an assertion's effect lives in the package's mutable configuration, so only
// the assertion THIS process performed gates readiness.
type stateRecord struct {
	UpdatedAt     time.Time `json:"updated_at"`
	ActiveVersion string    `json:"active_version"`
	Dir           string    `json:"dir"`
	Pinned        string    `json:"pinned"`
	LastError     string    `json:"last_error,omitempty"`
	AssertionsOK  bool      `json:"assertions_ok"`
}

// selection is one activatable version: its directory name, that directory's
// absolute path, and the absolute path of its primary artifact.
type selection struct {
	version string
	dir     string
	bin     string
}

// Manager installs, activates and maintains one pinned release. It is safe for
// concurrent use: [Manager.Ensure] and [Manager.Rescan] take turns on the
// installation tree, and the readers never block behind them. Ensure's
// download runs between two of its turns, so a Rescan does not wait for it,
// and two Ensure calls that overlap may each download the archive.
type Manager struct {
	// Seams the tests replace; a consumer configures behaviour through Config.
	fetch    func(ctx context.Context, u weburl.URL, dst io.Writer) error
	run      runCommand
	syncFile func(path string) error
	syncDir  func(path string) error
	// rename is root-RELATIVE, so every rename this package performs is confined
	// by the kernel rather than by the caller having built the two paths
	// correctly. See [renameIn] for why that is the seam's shape.
	rename      func(root *os.Root, oldname, newname string) error
	writeInRoot func(ctx context.Context, root *os.Root, name string, data []byte, opts ...filesafe.WriteOption) (filesafe.Result, error)
	sweep       func(ctx context.Context, root *os.Root, maxAge time.Duration, opts ...filesafe.SweepOption) (filesafe.SweepResult, error)
	now         func() time.Time
	sleep       func(ctx context.Context, d time.Duration) error
	// The reads that decide whether a version directory is complete.
	lstat        func(path string) (fs.FileInfo, error)
	readDir      func(path string) ([]fs.DirEntry, error)
	openVersion  func(path string) (*os.Root, error)
	lstatIn      func(dir *os.Root, name string) (fs.FileInfo, error)
	readSentinel func(dir *os.Root) ([]byte, error)

	cfg Config

	// Facts resolved once at construction, so a caller mutating the Config's
	// maps or slices afterwards cannot change what this manager installs.
	log *slog.Logger

	// archiveURL is the pinned archive's absolute URL, both placeholders
	// substituted. The version is pinned rather than a floating "latest" so a
	// deployment is reproducible and the digest check is meaningful.
	archiveURL  weburl.URL
	format      unpack.Format
	digest      string
	primary     string
	versionsDir string

	// opSem is the turn Ensure and Rescan take on the tree. It is held across
	// I/O, never across the download, so readers never take it. A buffered
	// channel rather than a mutex because the wait must be cancellable: a
	// parked HTTP handler driving Rescan must be able to give up.
	opSem chan struct{}
	// tree is held by the holder of opSem, against another server (lockTree).
	tree *serverlock.Lock
	// turns counts the holders of opSem, which guards it.
	turns int
	// writers is the last finding makeTree warned of; opSem guards it.
	writers string
	// gate holds what log takes while opSem is held (acquireOp).
	gate *heldlog.Gate

	// mu guards active, state, phase, assertionsOK, and is never held across
	// I/O.
	mu     sync.Mutex
	active selection
	state  stateRecord

	// phase and the flag sit at the end rather than beside what they describe
	// only because a one-byte field in the middle of this set costs eight bytes
	// of padding.
	phase phase
	// assertionsOK records whether THIS process asserted every required
	// assertion against active.bin. It is the readiness authority.
	assertionsOK bool
}

// New validates cfg and returns a manager. It resolves the architecture from
// runtime.GOARCH, requires a well-formed digest for it and an archive URL whose
// extension names a format, and refuses a config with no Required assertion.
// Nothing the manager keeps shares memory with cfg: the snapshot is taken before
// validation, so what was validated is what the manager uses.
func New(cfg *Config) (*Manager, error) {
	if cfg == nil {
		return nil, errors.New("pin: Config is required")
	}
	c := cfg.snapshot()
	if err := c.validate(); err != nil {
		return nil, err
	}
	goarch := c.goarch
	if goarch == "" {
		goarch = runtime.GOARCH
	}
	token, ok := c.ArchTokens[goarch]
	if !ok {
		return nil, fmt.Errorf("pin: unsupported architecture: %s has no published archive (ArchTokens covers %v)",
			goarch, slices.Sorted(maps.Keys(c.ArchTokens)))
	}
	digest, ok := c.Digests[goarch]
	if !ok {
		return nil, fmt.Errorf("pin: unsupported architecture: %s has no pinned digest (Digests covers %v)",
			goarch, slices.Sorted(maps.Keys(c.Digests)))
	}
	if err := validateDigest(digest); err != nil {
		return nil, fmt.Errorf("pin: %s digest: %w", goarch, err)
	}
	resolved := strings.NewReplacer(versionPlaceholder, c.Version, archPlaceholder, token).Replace(c.URLTemplate)
	format, ok := formatOf(resolved)
	if !ok {
		return nil, fmt.Errorf("pin: URLTemplate's last path segment for %s must end in .zip, .tar, .tar.gz, .tgz, .tar.bz2, .tbz2, .tbz, .tar.xz, .txz or .tar.zst",
			goarch)
	}
	c.goarch = goarch
	if c.MaxAttempts <= 0 {
		c.MaxAttempts = defaultMaxAttempts
	}
	log, gate := heldlog.New(c.Logger)
	versionsDir := filepath.Join(c.Root, c.Name+versionsSuffix)
	return &Manager{
		tree:  serverlock.New(log, filepath.Join(versionsDir, lockFile)),
		opSem: make(chan struct{}, 1),
		gate:  gate,
		fetch: func(ctx context.Context, u weburl.URL, dst io.Writer) error {
			return httpFetch(ctx, u, dst, c.Proxy, log)
		},
		run:          execRunner,
		syncFile:     syncFile,
		syncDir:      syncDir,
		rename:       renameIn,
		writeInRoot:  filesafe.WriteFileInRoot,
		sweep:        filesafe.CleanupStaleTempsInRoot,
		now:          time.Now,
		sleep:        httpclient.SleepCtx,
		lstat:        os.Lstat,
		readDir:      os.ReadDir,
		openVersion:  os.OpenRoot,
		lstatIn:      (*os.Root).Lstat,
		readSentinel: readSentinel,
		cfg:          c,
		log:          log,
		format:       format,
		digest:       digest,
		archiveURL:   weburl.New(resolved),
		primary:      c.Name,
		versionsDir:  versionsDir,
		phase:        phaseIdle,
		state:        stateRecord{Pinned: c.Version},
	}, nil
}

// acquireOp waits for the operation slot, honouring ctx while waiting, and
// returns ctx.Err() with nothing acquired if the caller gave up. The free slot
// is probed first, non-blocking: a select with both cases ready picks at
// random, so an expired deadline would otherwise fail an uncontended
// operation. What the slot's holder logs reaches the app's logger through
// release, once the slot is free: a log handler may call back into the
// manager, and one called in the slot would wait on it forever.
func (m *Manager) acquireOp(ctx context.Context) (release func(), err error) {
	select {
	case m.opSem <- struct{}{}:
	default:
		select {
		case m.opSem <- struct{}{}:
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
	m.turns++
	m.gate.Hold()
	return func() {
		<-m.opSem
		m.gate.Release()
	}, nil
}

// Ensure brings the pinned version online and is idempotent: a start that
// already has the pin activatable downloads nothing and still re-asserts every
// assertion. The order is the design: the partial sweep, a selection
// that probes each candidate, the install only when the pin is not activatable
// and was inspected, the assertions against what was selected, the links, and
// only then pruning. The download runs outside the slot, between two passes:
// the first sweeps the partials, and the second installs the download only
// where the pin still needs it.
func (m *Manager) Ensure(ctx context.Context) error {
	dl, err := m.ensurePass(ctx, nil)
	if dl == nil {
		return err
	}
	defer dl.close()
	// Outside the slot: the fetch asks Config.Proxy, the app's code, which may
	// call back into the manager.
	m.downloadArchive(ctx, dl)
	_, err = m.ensurePass(ctx, dl)
	return err
}

// ensurePass runs Ensure's order once in the operation slot. The first pass,
// with no download, ends where it would install and returns the download to
// fetch. The second installs it only where the pin still needs it.
func (m *Manager) ensurePass(ctx context.Context, dl *download) (*download, error) {
	// Cancellable wait, then the work keeps the caller's context: Ensure is
	// driven by boot and shutdown, where cancelling a long download is exactly
	// what a caller wants. Rescan is the one that detaches (see there).
	release, err := m.acquireOp(ctx)
	if err != nil {
		return nil, err
	}
	defer release()
	// A caller gone since the download changes nothing more: the second pass
	// would probe and assert with its ended context, which acquireOp admits
	// when the slot is free.
	if dl != nil && ctx.Err() != nil {
		return nil, ctx.Err()
	}

	if err = m.makeTree(); err != nil {
		return nil, m.recordUnavailable(err)
	}
	unlock, err := m.lockTree(ctx)
	if err != nil {
		return nil, err
	}
	defer unlock()
	c := m.passSelection(ctx, dl)
	var installErr error
	switch {
	case c.ok && c.sel.version == m.cfg.Version:
	case c.pinErr != nil:
		// An install replaces the pin's directory, which needs a verdict on it: one
		// that could not be inspected is kept, and why is the answer.
		installErr = c.pinErr
		m.log.Warn("pin.install.skipped", "detail", "The wanted version is not installed again, because the one on the disk could not be checked.",
			"package", m.cfg.Name, "pinned", m.cfg.Version, "reason", installErr.Error())
	case dl == nil:
		file, fileErr := m.archiveFile()
		if fileErr == nil {
			return &download{file: file, unknown: c.unknown, turn: m.turns}, nil
		}
		installErr = m.installFailed(fileErr)
	default:
		installErr = m.installDownload(ctx, dl, &c)
	}
	if isStopped(ctx) && (!c.ok || installErr != nil) {
		return nil, ctx.Err()
	}
	if !c.ok {
		return nil, m.recordUnavailable(cmp.Or(installErr, c.inspectErr()))
	}
	return nil, m.finish(ctx, &c, installErr)
}

// isStopped reports that the caller has cancelled ctx, as an app does that is told to
// stop. A step that fails after that was cut short, which says nothing about the program,
// so it is neither logged nor recorded. A deadline is no stop: the work took too long.
func isStopped(ctx context.Context) bool { return errors.Is(ctx.Err(), context.Canceled) }

// makeTree makes the versions directory when it is missing, which is how every
// operation starts, and warns when another account can write to it. What such
// an account does there is the operator's to decide.
func (m *Manager) makeTree() error {
	if err := os.MkdirAll(m.versionsDir, dirMode); err != nil {
		return oserr.Failure("creating the installation root", err)
	}
	m.writers = writers.Warn(m.log, m.versionsDir, m.rootRel(m.versionsDir), m.writers)
	return nil
}

// lockTree keeps other servers out of the versions directory until unlock is
// called. Its only error is ctx's.
func (m *Manager) lockTree(ctx context.Context) (unlock func(), err error) {
	return m.tree.Acquire(ctx, func() {
		// The slot's holder is heard once it is done (acquireOp).
		m.log.Info("pin.lock.waited", "detail", "Another server worked in the same folder, so this one had to wait.", "package", m.cfg.Name)
	})
}

// passSelection is what a pass of Ensure acts on. The first scans, sweeps the
// partials and selects: one scan feeds both, so a read that failed is neither
// swept nor lost to a second read. The second selects as [Manager.reselect]
// does, or anew when another operation judged the tree during the download.
func (m *Manager) passSelection(ctx context.Context, dl *download) choice {
	if dl != nil && m.turns == dl.turn+1 {
		return m.reselect(ctx, dl.unknown)
	}
	inv, scanErr := m.completeVersions()
	if scanErr == nil {
		m.prunePartials(&inv)
	}
	return m.selectFrom(ctx, &inv, scanErr)
}

// installDownload installs dl and selects again into c. Success means the pin
// just published serves, never an older version: otherwise the answer is the
// pin's inspection failure, or that it was not selected.
func (m *Manager) installDownload(ctx context.Context, dl *download, c *choice) error {
	if err := m.install(ctx, dl); err != nil {
		if isStopped(ctx) {
			return ctx.Err()
		}
		return m.installFailed(err)
	}
	*c = m.reselect(ctx, c.unknown)
	if !c.ok || c.sel.version != m.cfg.Version {
		return cmp.Or(c.pinErr, fmt.Errorf("the pinned version %s was installed, but selection did not activate it", m.cfg.Version))
	}
	return nil
}

// installFailed warns that an install attempt failed and the complete versions
// stay, and returns err.
func (m *Manager) installFailed(err error) error {
	m.log.Warn("pin.install.failed",
		append([]any{"detail", "The app's own program could not be installed, and any version from before is left as it is.", "package", m.cfg.Name, "pinned", m.cfg.Version}, failedFetch(err)...)...)
	return err
}

// reselect selects again later in the operation, after the download or an
// install. Every version directory the operation's first selection could not
// inspect stays uninspected for the rest
// of the operation, so it is neither activated, removed nor pruned: a later read
// that succeeds says nothing about the first one's failure.
func (m *Manager) reselect(ctx context.Context, unknown map[string]error) choice {
	inv, err := m.completeVersions()
	if err == nil {
		for name, cause := range unknown {
			if _, seen := inv.unknown[name]; !seen {
				inv.unknown[name] = cause
			}
		}
		inv.complete = slices.DeleteFunc(inv.complete, func(e retain.Entry) bool {
			_, skip := unknown[e.Name]
			return skip
		})
	}
	return m.selectFrom(ctx, &inv, err)
}

// finish activates c's selection: it re-asserts the assertions against the
// SELECTED artifact (their effect lives in the package's mutable configuration,
// not in the immutable version directory, so a remembered success proves
// nothing), commits the state, republishes the convenience links, and prunes.
func (m *Manager) finish(ctx context.Context, c *choice, installErr error) error {
	sel := c.sel
	assertErr := m.applyAssertions(ctx, sel.bin)
	if isStopped(ctx) && errors.Is(assertErr, context.Canceled) {
		return assertErr
	}
	m.commit(sel, installErr, assertErr)
	m.markActivated(sel.version)
	m.publishConvenienceLinks(sel)
	// A failed install prunes nothing: the versions on the volume are the
	// fallback set that makes the failure survivable. Every other run prunes, a
	// rescan and a start that found the pin installed included.
	if installErr == nil {
		m.pruneSuperseded(ctx, sel.version, c.unknown)
	}
	switch {
	case assertErr != nil:
		return assertErr
	case installErr != nil:
		return installErr
	}
	return nil
}

// markActivated sets the version directory's mtime to now, which is the
// activation time retention orders predecessors by. Only the directory's own
// time changes, never an artifact's. A failure only warns, and one on a
// directory another account owns, whose times only that account may set, is
// not worth a warning at every start.
func (m *Manager) markActivated(version string) {
	root, err := os.OpenRoot(m.versionsDir)
	if err != nil {
		m.log.Warn("pin.version.time_not_recorded", "detail", "The folder with the versions of the app's own program could not be opened, so when this one was last used is not saved.",
			"package", m.cfg.Name, "reason", oserr.Reduce(err).Error())
		return
	}
	defer root.Close()
	now := m.now()
	if err := root.Chtimes(version, now, now); err != nil {
		level := slog.LevelWarn
		if errors.Is(err, fs.ErrPermission) {
			level = slog.LevelDebug
		}
		m.log.Log(context.Background(), level, "pin.version.time_not_recorded", "detail", "When this version was last used could not be saved, so an older one may be kept in place of the last.",
			"package", m.cfg.Name, "version", version, "reason", oserr.Reduce(err).Error())
	}
}

// EnsureWithRetry drives [Manager.Ensure] with bounded, jittered exponential
// backoff: each wait falls between half and all of the doubling step. A single
// one-shot attempt would leave a failed first start withholding readiness forever
// with no further effort. It never exits the process, and it returns the last
// error after the attempts are exhausted. Cancelling ctx ends them too, which is no
// failure in the log (isStopped).
func (m *Manager) EnsureWithRetry(ctx context.Context) error {
	var lastErr error
	for attempt := 1; attempt <= m.cfg.MaxAttempts; attempt++ {
		m.setAttemptPhase(attempt)
		lastErr = m.Ensure(ctx)
		if lastErr == nil {
			m.settlePhase()
			return nil
		}
		if ctx.Err() != nil || attempt == m.cfg.MaxAttempts {
			break
		}
		m.setPhase(phaseRetrying)
		wait := httpclient.JitteredBackoff(backoff(attempt))
		m.log.Warn("pin.install.retry_scheduled", "detail", "The app's own program is not ready yet, and this is to be tried again after a wait.",
			"package", m.cfg.Name, "attempt", attempt, "of", m.cfg.MaxAttempts,
			"retry_in", wait.String(), "reason", lastErr.Error())
		if err := m.sleep(ctx, wait); err != nil {
			lastErr = err
			break
		}
	}
	m.settlePhase()
	ready, _ := m.Ready()
	switch {
	case ready:
	case isStopped(ctx):
		m.log.Info("pin.install.stopped", "detail", "The app was stopped before its own program was ready. An app that installs it at its start tries it again then.",
			"package", m.cfg.Name, "pinned", m.cfg.Version)
	default:
		m.log.Error("pin.install.given_up", "detail", "The app's own program could not be made ready and is not tried again before the next start, but a version that is put there by hand can be used after a new scan.",
			"package", m.cfg.Name, "pinned", m.cfg.Version,
			"attempts", m.cfg.MaxAttempts, "root", m.rootRel(m.versionsDir), "reason", lastErr.Error())
	}
	return lastErr
}

// backoff returns the wait before the attempt after n, doubling from
// retryBackoff up to maxRetryBackoff.
func backoff(n int) time.Duration {
	wait := retryBackoff
	for range n - 1 {
		wait *= 2
		if wait >= maxRetryBackoff {
			return maxRetryBackoff
		}
	}
	return wait
}

// Rescan re-derives the active version from what is on disk right now, without
// downloading anything, and re-asserts the assertions. It makes a repair
// performed in place — an operator restoring a version directory, or replacing a
// wedged artifact — observable without a fresh process. It returns whether a
// version is active afterwards.
func (m *Manager) Rescan(ctx context.Context) (bool, error) {
	// Waiting is cancellable, so a queued caller can give up. The admitted work is
	// not: a failed probe sweep records the release unavailable, so a caller that
	// cancels mid-rescan would turn a healthy manager unready. Each probe is bounded
	// by probeTimeout, so detaching cannot hang.
	release, err := m.acquireOp(ctx)
	if err != nil {
		return false, err
	}
	defer release()
	if err = m.makeTree(); err != nil {
		err = m.recordUnavailable(err)
		m.settleRescan()
		return false, err
	}
	unlock, err := m.lockTree(ctx)
	if err != nil {
		return false, err
	}
	defer unlock()
	ctx = context.WithoutCancel(ctx)
	c := m.selectActive(ctx)
	if !c.ok {
		err = m.recordUnavailable(c.inspectErr())
		m.settleRescan()
		return false, err
	}
	err = m.finish(ctx, &c, nil)
	m.settleRescan()
	return err == nil, err
}

// Ready reports whether the installation may be used, and why not when it may
// not.
//
// It is true only when a version is active AND this process asserted every
// required assertion against that exact artifact. The persisted record is never
// consulted: an assertion's effect lives in the package's own mutable
// configuration, so remembering that it once succeeded is stale evidence.
func (m *Manager) Ready() (ready bool, why Reason) {
	m.mu.Lock()
	defer m.mu.Unlock()
	switch {
	case m.active.bin == "":
		return false, reasonFor(m.phase)
	case !m.assertionsOK:
		return false, ReasonAssertion
	}
	return true, ReasonReady
}

// reasonFor maps a phase with no active version to its readiness reason.
func reasonFor(p phase) Reason {
	switch p {
	case phaseIdle, phaseInstalling:
		return ReasonInstalling
	case phaseRetrying:
		return ReasonRetrying
	case phaseReady, phaseFailed:
		return ReasonUnavailable
	}
	return ReasonUnavailable
}

// Version returns the active version, or "" when none is active.
func (m *Manager) Version() string {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.active.version
}

// PathEntry returns the absolute directory to lead PATH with, or "" when no
// version is active. An install puts only the primary artifact and its marker
// there, so leading with it shadows nothing else.
func (m *Manager) PathEntry() string {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.active.dir
}

// PathEnv returns the overlay to append to [os.Environ] before spawning anything
// that must resolve this release's artifact, or nil when no version is active:
// PATH led by [Manager.PathEntry], then the inherited PATH when there is one, so
// consumers do not each write their own composer.
func (m *Manager) PathEnv() []string {
	return pathEnv(m.PathEntry())
}

// Path returns the absolute path of the active primary artifact, or "" when no
// version is active. This — never the convenience link — is what a consumer
// runs.
func (m *Manager) Path() string {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.active.bin
}

// versionDir is the absolute directory for one version.
func (m *Manager) versionDir(version string) string {
	return filepath.Join(m.versionsDir, version)
}

// rootRel names path, which is under [Config.Root], relative to Root, so a log
// line carries no server path.
func (m *Manager) rootRel(path string) string {
	rel, _ := filepath.Rel(m.cfg.Root, path)
	return rel
}

// pathEnv is the one PATH rule this package owns: entry leads, and the inherited
// PATH follows only when there is one. An empty element names the working
// directory, so a trailing separator would make the child search wherever the
// caller stands, inverting the narrowing the lead entry exists for; an empty
// entry therefore yields no overlay at all. A function, not a method, because
// [binPathEnv] applies it to a staged binary before any version is active.
func pathEnv(entry string) []string {
	if entry == "" {
		return nil
	}
	if inherited := os.Getenv("PATH"); inherited != "" {
		return []string{"PATH=" + entry + string(os.PathListSeparator) + inherited}
	}
	return []string{"PATH=" + entry}
}

// binPathEnv leads PATH with bin's own directory under [pathEnv]'s rule. Every
// command run against an installed or staged binary carries it, so the probe
// and the assertions run the binary under the PATH a consumer gives it through
// [Manager.PathEnv]: a bare-name exec it makes finds its own version directory
// first. exec.Cmd keeps the last of duplicate Env entries, so the caller's
// environment still applies.
func binPathEnv(bin string) []string {
	return pathEnv(filepath.Dir(bin))
}

// commandEnv is the overlay every command run against bin carries:
// [Config.Env], then [binPathEnv].
func (m *Manager) commandEnv(bin string) []string {
	return append(slices.Clone(m.cfg.Env), binPathEnv(bin)...)
}

// runArtifact runs bin with args. A failed start names bin's absolute path,
// so its error is reduced (oserr.Reduce), and stays a [startError].
func (m *Manager) runArtifact(ctx context.Context, bin string, args []string, timeout time.Duration) ([]byte, error) {
	out, err := m.run(ctx, &command{Path: bin, Env: m.commandEnv(bin), Args: args, Timeout: timeout})
	if se, ok := errors.AsType[*startError](err); ok {
		return out, &startError{err: oserr.Reduce(se.err)}
	}
	return out, oserr.Reduce(err)
}

// applyAssertions runs every configured assertion against bin. A required
// failure is returned (it withholds readiness); a best-effort failure only
// warns.
func (m *Manager) applyAssertions(ctx context.Context, bin string) error {
	var required error
	for _, a := range m.cfg.Assertions {
		_, err := m.runArtifact(ctx, bin, a.Args, assertionTimeout)
		switch {
		case err == nil:
			continue
		case isStopped(ctx):
			return cmp.Or(required, ctx.Err())
		case !a.Required:
			m.log.Warn("pin.setting.failed", "detail", "A setting of the app's own program could not be made, so a part of the app may not work as it should.",
				"package", m.cfg.Name, "assertion", a.Name, "reason", err.Error())
		default:
			err = fmt.Errorf("required assertion %s: %w", a.Name, err)
			m.log.Error("pin.setting.refused", "detail", "A setting that the app needs could not be made, so its own program does not count as ready.",
				"package", m.cfg.Name, "assertion", a.Name, "path", m.rootRel(bin), "reason", err.Error())
			if required == nil {
				required = err
			}
		}
	}
	return required
}

// applyRequiredAssertions runs only the required assertions, for the staged gate
// where the best-effort ones are applied later against the published artifact.
func (m *Manager) applyRequiredAssertions(ctx context.Context, bin string) error {
	for _, a := range m.cfg.Assertions {
		if !a.Required {
			continue
		}
		if _, err := m.runArtifact(ctx, bin, a.Args, assertionTimeout); err != nil {
			return fmt.Errorf("refusing to publish a version whose required assertion %s does not hold: %w", a.Name, err)
		}
	}
	return nil
}

// commit records the activation under the state lock and persists the diagnostic
// record. The lock is held only across in-memory assignment; the state file is
// written outside it.
func (m *Manager) commit(sel selection, installErr, assertErr error) {
	m.mu.Lock()
	m.active = sel
	m.assertionsOK = assertErr == nil
	m.state.ActiveVersion = sel.version
	m.state.Dir = sel.dir
	m.state.Pinned = m.cfg.Version
	m.state.AssertionsOK = assertErr == nil
	m.state.LastError = firstErrText(assertErr, installErr)
	m.state.UpdatedAt = m.now().UTC()
	snapshot := m.state
	if m.assertionsOK {
		m.phase = phaseReady
	}
	m.mu.Unlock()

	if installErr != nil {
		m.log.Warn("pin.version.other_used", "detail", "A version from an earlier installation takes its place, because the wanted one could not be installed or checked.",
			"package", m.cfg.Name, "active", sel.version, "pinned", m.cfg.Version, "path", m.rootRel(sel.bin), "reason", installErr.Error())
	} else {
		m.log.Info("pin.version.active", "detail", "This version was chosen as the one to run.", "package", m.cfg.Name, "version", sel.version, "path", m.rootRel(sel.bin))
	}
	m.saveState(&snapshot)
}

// recordUnavailable clears the active version and records and returns why: cause,
// so a caller can tell "the install failed" or "it could not be inspected" from
// "nothing was ever installed"; else ErrNoVersion.
func (m *Manager) recordUnavailable(cause error) error {
	err := cmp.Or(cause, ErrNoVersion)
	m.mu.Lock()
	m.active = selection{}
	m.assertionsOK = false
	if m.phase == phaseIdle {
		m.phase = phaseFailed
	}
	m.state.ActiveVersion = ""
	m.state.Dir = ""
	m.state.Pinned = m.cfg.Version
	m.state.AssertionsOK = false
	m.state.LastError = err.Error()
	m.state.UpdatedAt = m.now().UTC()
	snapshot := m.state
	m.mu.Unlock()

	m.log.Error("pin.version.missing", "detail", "The app has no version of its own program that it can use, so it is not ready until it has one.",
		"package", m.cfg.Name, "pinned", m.cfg.Version, "reason", err.Error())
	m.saveState(&snapshot)
	return err
}

// setAttemptPhase marks the first attempt installing and every later one
// retrying, but never downgrades a manager that is already serving.
func (m *Manager) setAttemptPhase(attempt int) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.phase == phaseReady {
		return
	}
	if attempt == 1 {
		m.phase = phaseInstalling
		return
	}
	m.phase = phaseRetrying
}

func (m *Manager) setPhase(p phase) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.phase = p
}

// settlePhase recomputes the terminal phase from the live state: ready when a
// version is active with its assertions asserted, failed otherwise.
func (m *Manager) settlePhase() {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.settleLocked()
}

// settleRescan is settlePhase, except while [Manager.EnsureWithRetry] runs: its
// phase says that an attempt runs or is scheduled, and it settles at its end.
func (m *Manager) settleRescan() {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.phase != phaseInstalling && m.phase != phaseRetrying {
		m.settleLocked()
	}
}

func (m *Manager) settleLocked() {
	if m.active.bin != "" && m.assertionsOK {
		m.phase = phaseReady
		return
	}
	m.phase = phaseFailed
}

// saveState writes the diagnostic record durably. A failure only warns: nothing in
// the record is an input to readiness, so losing it must not fail an otherwise good
// install.
func (m *Manager) saveState(s *stateRecord) {
	blob, err := json.Marshal(s)
	if err != nil {
		m.log.Warn("pin.state.not_saved", "detail", "The state could not be saved, which is needed for finding faults only.", "package", m.cfg.Name, "reason", err.Error())
		return
	}

	if err := m.writeState(append(blob, '\n')); err != nil {
		m.log.Warn("pin.state.not_saved", "detail", "The state could not be saved, which is needed for finding faults only.",
			"package", m.cfg.Name, "path", m.rootRel(filepath.Join(m.versionsDir, stateFile)), "reason", err.Error())
	}
}

// firstErrText returns the first non-nil error's text, or "".
func firstErrText(errs ...error) string {
	for _, err := range errs {
		if err != nil {
			return err.Error()
		}
	}
	return ""
}

// validateDigest rejects anything that is not a 64-character lowercase hex
// SHA-256, so a truncated or mangled pin fails at construction rather than after
// a large download.
func validateDigest(digest string) error {
	if len(digest) != 64 {
		return fmt.Errorf("want 64 hex characters, got %d", len(digest))
	}
	if _, err := hex.DecodeString(digest); err != nil {
		return errors.New("not hexadecimal")
	}
	if strings.ToLower(digest) != digest {
		return errors.New("must be lowercase hexadecimal")
	}
	return nil
}

// validateVersion constrains the pin to the characters a version can hold. The
// value is interpolated into BOTH a download URL and a filesystem path under
// Root, so a separator or a traversal component in it would escape the
// installation root.
func validateVersion(version string) error {
	if version == "" {
		return errors.New("is required")
	}
	for _, r := range version {
		switch {
		case r >= '0' && r <= '9',
			r >= 'a' && r <= 'z',
			r >= 'A' && r <= 'Z',
			r == '.', r == '-', r == '+', r == '_':
		default:
			return fmt.Errorf("illegal character %q, want only letters, digits and .-+_", r)
		}
	}
	if strings.HasPrefix(version, ".") || strings.Contains(version, "..") {
		return errors.New("must not start with a dot or contain \"..\"")
	}
	return nil
}
