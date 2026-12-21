//go:build linux

package pin

import (
	"archive/zip"
	"bytes"
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"
	"log/slog"
	"maps"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/cplieger/go/filesafe"
	"github.com/cplieger/go/slogx/capture"
	"github.com/cplieger/toolbelt/v3/internal/weburl"
)

// The pin under test and the two versions used as "already on the volume".
const (
	pinnedVersion = "2.14.2"
	prevVersion   = "2.14.1"
	oldVersion    = "2.14.0"
)

// The harness's primary profile: a package whose archive holds its artifact
// under pkg/bin. It is deliberately NOT a real upstream: the library must name
// no vendor.
const (
	toolName          = "toolkit"
	toolSidecar       = "toolkit-chat"
	toolArtifactDir   = "pkg/bin"
	mandatoryName     = "pkg.disableAutoupdates"
	toolURLTemplate   = "https://example.invalid/{version}/tool-{arch}.zip"
	testLinkDir       = "bin"
	sixtyFourHexChars = "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"
)

// TestMain sends the manager's slog output to a recorder that keeps only the
// records logViolation refuses, so every log line any test makes is held to
// the log rule, not only the ones a test captures; every install path logs,
// and the volume would drown real failures in test output.
func TestMain(m *testing.M) {
	// The umask is pinned for the whole test binary, and it is not cosmetic. t.TempDir
	// creates its numbered subdirectory with a plain mkdir(0777), so a developer whose
	// umask is 002 — the default for a regular user on Debian, Ubuntu and Fedora — gets
	// a GROUP-WRITABLE fixture root, and this package's custody check then correctly
	// refuses to install into it. Measured: 48 tests fail under umask 002 and pass under
	// 022, with the production behaviour right in both cases. CI runs at 022 and so does
	// the container this suite was written in, which is how three review rounds missed
	// it. Fixing the harness is the answer; softening the check would not be.
	syscall.Umask(0o022)
	strict := &logRecorder{drop: true}
	slog.SetDefault(slog.New(strict))
	code := m.Run()
	if bad := strict.violations(); len(bad) > 0 {
		fmt.Fprintln(os.Stderr, "log records outside a captureLogs test that break the log rule:")
		for _, b := range bad {
			fmt.Fprintln(os.Stderr, "  "+b)
		}
		code = 1
	}
	os.Exit(code)
}

// fixturePath matches a path under the directory every fixture tree lives
// in, where t.TempDir creates it (GOTMPDIR, else os.TempDir), at the start of
// a path rather than inside a root-relative one.
var fixturePath = regexp.MustCompile(`(^|[^\w./-])` +
	regexp.QuoteMeta(filepath.Clean(cmp.Or(os.Getenv("GOTMPDIR"), os.TempDir()))+string(filepath.Separator)))

// logViolation reports how one log line's message or attribute breaks the log
// rule, or "": a log line names a file by its path under Root or by its base
// name, never a server path, and its reason is the failure's own text, never
// empty.
func logViolation(msg, key, value string) string {
	switch {
	case key == "reason" && value == "":
		return fmt.Sprintf("%q carries an empty reason", msg)
	case fixturePath.MatchString(value):
		return fmt.Sprintf("%q names a server path: %s=%q", msg, key, value)
	}
	return ""
}

// logRecord is one captured log line, flattened to what a test asserts on.
type logRecord struct {
	attrs map[string]string
	msg   string
	level slog.Level
}

// logRecorder collects every record the manager logs, at every level, unless
// drop is set, and always what logViolation finds in them.
type logRecorder struct {
	mu   sync.Mutex
	seen []logRecord
	bad  []string
	drop bool
}

func (*logRecorder) Enabled(context.Context, slog.Level) bool { return true }

func (h *logRecorder) Handle(_ context.Context, r slog.Record) error {
	rec := logRecord{level: r.Level, msg: r.Message, attrs: make(map[string]string, r.NumAttrs())}
	bad := []string{logViolation(r.Message, "", r.Message)}
	r.Attrs(func(a slog.Attr) bool {
		rec.attrs[a.Key] = a.Value.String()
		bad = append(bad, logViolation(r.Message, a.Key, a.Value.String()))
		return true
	})
	h.mu.Lock()
	defer h.mu.Unlock()
	for _, v := range bad {
		if v != "" {
			h.bad = append(h.bad, v)
		}
	}
	if !h.drop {
		h.seen = append(h.seen, rec)
	}
	return nil
}

// violations returns what logViolation found in the records so far.
func (h *logRecorder) violations() []string {
	h.mu.Lock()
	defer h.mu.Unlock()
	return slices.Clone(h.bad)
}

func (h *logRecorder) WithAttrs([]slog.Attr) slog.Handler { return h }
func (h *logRecorder) WithGroup(string) slog.Handler      { return h }

// at returns the captured records logged at level carrying key, whatever its value.
// The key is the discriminator rather than the message, so a rewording of a diagnostic
// does not break a test about which line was emitted.
func (h *logRecorder) at(level slog.Level, key string) []logRecord {
	h.mu.Lock()
	defer h.mu.Unlock()
	var out []logRecord
	for _, r := range h.seen {
		if _, ok := r.attrs[key]; ok && r.level == level {
			out = append(out, r)
		}
	}
	return out
}

// mentioning returns the captured records with an attribute value containing s,
// which with s a server path is a log line that leaks it.
func (h *logRecorder) mentioning(s string) []logRecord {
	h.mu.Lock()
	defer h.mu.Unlock()
	var out []logRecord
	for _, r := range h.seen {
		for _, v := range r.attrs {
			if strings.Contains(v, s) {
				out = append(out, r)
				break
			}
		}
	}
	return out
}

// messages returns the messages of the captured records at level.
func (h *logRecorder) messages(level slog.Level) []string {
	h.mu.Lock()
	defer h.mu.Unlock()
	var out []string
	for _, r := range h.seen {
		if r.level == level {
			out = append(out, r.msg)
		}
	}
	return out
}

// captureLogs sends this package's log output to a recorder for the rest of the
// test, which is how a warn-only path is asserted on: the log line is the
// observable half of a deliberately non-fatal failure. The test fails on any
// record logViolation refuses. slog's default is process-global, so a test
// holding this must not run in parallel.
func captureLogs(t *testing.T) *logRecorder {
	t.Helper()
	rec := &logRecorder{}
	capture.SwapDefault(t, slog.New(rec))
	t.Cleanup(func() {
		for _, v := range rec.violations() {
			t.Errorf("log record: %s", v)
		}
	})
	return rec
}

// toolRelease is the release half of the primary test profile.
func toolRelease() Config {
	return Config{
		Name:        toolName,
		URLTemplate: toolURLTemplate,
		ArchTokens:  map[string]string{"amd64": "x86_64-linux", "arm64": "aarch64-linux"},
		ArtifactDir: toolArtifactDir,
		ProbeArgs:   []string{"--version"},
		Notice:      "toolkit is third-party content; installing it accepts its licence",
		Assertions:  []Assertion{{Name: mandatoryName, Args: []string{"settings", mandatoryName, "true"}, Required: true}},
	}
}

// fakeEnv is the test double for every boundary the manager crosses: the archive
// fetch, subprocess execution, fsync, rename, the clock and the sleep. Together
// they make an install run end to end with no network, no real archive and no
// real package.
type fakeEnv struct {
	t    *testing.T
	root string

	release Config

	// fixed is an archive a test supplied; nil builds one from produces when the
	// config is built, so the pinned digest always matches what fetch serves.
	fixed   []byte
	archive []byte
	digest  string

	// produces maps the executable names the archive holds under ArtifactDir
	// to the version each one reports.
	produces map[string]string
	// archiveLacksArtifacts makes the archive hold no executable at all, the
	// shape that fails the staged gates.
	archiveLacksArtifacts bool
	// probeAnswerFor renders the version a fake artifact encodes into the shape
	// that package's probe prints.
	probeAnswerFor func(version string) string

	onFetch  func(dst io.Writer) error
	onProbe  func(bin string) ([]byte, error)
	onAssert func(bin string, args []string) error
	onSync   func(path string) error
	onRename func(oldpath, newpath string) error
	// onWrite replaces the result of a whole-file write under Root; nil
	// performs the real filesafe write.
	onWrite func(path string) (filesafe.Result, error)

	mu      sync.Mutex
	calls   []string
	fetches int
	slept   []time.Duration
	// writeOpts and sweepOpts are the options of each whole-file write and
	// each temp sweep under Root, in call order.
	writeOpts [][]filesafe.WriteOption
	sweepOpts [][]filesafe.SweepOption
}

// newEnv wires an env to one profile and one archive.
func newEnv(t *testing.T, release Config, archive []byte) *fakeEnv {
	t.Helper()
	e := &fakeEnv{
		t:              t,
		root:           t.TempDir(),
		release:        release,
		fixed:          archive,
		probeAnswerFor: func(v string) string { return toolName + " " + v + "\n" },
	}
	if archive != nil {
		e.setArchive(archive)
	}
	return e
}

// useArchive pins archive for this env, so config does not rebuild one.
func (e *fakeEnv) useArchive(archive []byte) {
	e.fixed = archive
	e.setArchive(archive)
}

// setArchive makes archive what fetch serves and the pinned digest's subject.
func (e *fakeEnv) setArchive(archive []byte) {
	sum := sha256.Sum256(archive)
	e.archive = archive
	e.digest = hex.EncodeToString(sum[:])
}

// builtArchive is the archive the primary profile ships: every produced
// executable under ArtifactDir, beside a NOTICE file.
func (e *fakeEnv) builtArchive() []byte {
	entries := map[string]zipEntry{"pkg/NOTICE": {body: "toolkit\n", mode: 0o644}}
	if !e.archiveLacksArtifacts {
		for name, version := range e.produces {
			entries[e.release.ArtifactDir+"/"+name] = zipEntry{body: fakeBinaryBody(version), mode: 0o755}
		}
	}
	return buildZip(e.t, entries)
}

// newFakeEnv is the primary env: an archive holding the primary artifact and a
// sidecar executable pin installs nothing for.
func newFakeEnv(t *testing.T) *fakeEnv {
	t.Helper()
	env := newEnv(t, toolRelease(), nil)
	env.produces = map[string]string{
		toolName:    pinnedVersion,
		toolSidecar: pinnedVersion,
	}
	return env
}

// zipEntry is one entry in a test archive: a file by default, or a directory when
// dir is set (which is how a real archiver emits an explicit "./" or "pkg/" entry).
type zipEntry struct {
	body string
	mode os.FileMode
	dir  bool
}

// namedEntry is a zipEntry with its name attached, for the archives whose ORDER or
// duplicate names matter and a map therefore cannot express.
type namedEntry struct {
	name string
	zipEntry
}

// buildZip builds a real zip in memory, so extraction is exercised for real
// while the runner seam stands in for executing what comes out of it.
func buildZip(t *testing.T, entries map[string]zipEntry) []byte {
	t.Helper()
	ordered := make([]namedEntry, 0, len(entries))
	for _, name := range slices.Sorted(maps.Keys(entries)) {
		ordered = append(ordered, namedEntry{name: name, zipEntry: entries[name]})
	}
	return buildZipOrdered(t, ordered)
}

// buildZipOrdered writes entries in the given order, so a test can express a
// duplicate name or a specific sequence.
func buildZipOrdered(t *testing.T, entries []namedEntry) []byte {
	t.Helper()
	raw, err := encodeZip(entries)
	if err != nil {
		t.Fatalf("building the test archive: %v", err)
	}
	return raw
}

// encodeZip is the writer both builders share, returning an error instead of
// failing a test so a fuzz target can use it on names archive/zip may reject.
func encodeZip(entries []namedEntry) ([]byte, error) {
	var buf bytes.Buffer
	zw := zip.NewWriter(&buf)
	for _, e := range entries {
		h := &zip.FileHeader{Name: e.name, Method: zip.Deflate}
		if e.body == "" {
			// An empty entry has nothing to compress, and a deflate stream for one is
			// pure cost: the entry-ceiling fixtures build tens of thousands of them.
			h.Method = zip.Store
		}
		mode := e.mode
		if e.dir {
			mode |= os.ModeDir
		}
		h.SetMode(mode)
		w, err := zw.CreateHeader(h)
		if err != nil {
			return nil, fmt.Errorf("CreateHeader(%q): %w", e.name, err)
		}
		if _, err := w.Write([]byte(e.body)); err != nil {
			return nil, fmt.Errorf("Write(%q): %w", e.name, err)
		}
	}
	if err := zw.Close(); err != nil {
		return nil, fmt.Errorf("closing the archive: %w", err)
	}
	return buf.Bytes(), nil
}

// manager builds a manager wired to this env, with every seam replaced.
func (e *fakeEnv) manager(mutate ...func(*Config)) *Manager {
	e.t.Helper()
	m, err := New(e.config(mutate...))
	if err != nil {
		e.t.Fatalf("New: %v", err)
	}
	e.wire(m)
	return m
}

// config is the env's Config, before New validates it.
func (e *fakeEnv) config(mutate ...func(*Config)) *Config {
	if e.fixed == nil {
		e.setArchive(e.builtArchive())
	}
	cfg := e.release
	cfg.ArchTokens = maps.Clone(e.release.ArchTokens)
	cfg.ProbeArgs = slices.Clone(e.release.ProbeArgs)
	cfg.Assertions = slices.Clone(e.release.Assertions)
	cfg.Version = pinnedVersion
	cfg.Digests = map[string]string{"amd64": e.digest, "arm64": e.digest}
	cfg.Root = e.root
	cfg.goarch = "amd64"
	cfg.LinkDir = testLinkDir
	cfg.MaxAttempts = 1
	for _, f := range mutate {
		f(&cfg)
	}
	return &cfg
}

// wire replaces every seam on m with this env's double.
func (e *fakeEnv) wire(m *Manager) {
	m.fetch = e.fetch
	m.run = e.run
	m.syncFile = e.sync(syncFile)
	m.syncDir = e.sync(syncDir)
	m.rename = e.rename
	m.writeInRoot = e.writeInRoot
	m.sweep = e.sweep
	m.now = func() time.Time { return time.Unix(1700000000, 0).UTC() }
	m.sleep = e.sleep
}

func (e *fakeEnv) record(format string, args ...any) {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.calls = append(e.calls, fmt.Sprintf(format, args...))
}

func (e *fakeEnv) called() []string {
	e.mu.Lock()
	defer e.mu.Unlock()
	return slices.Clone(e.calls)
}

func (e *fakeEnv) countCalls(substr string) int {
	n := 0
	for _, c := range e.called() {
		if strings.Contains(c, substr) {
			n++
		}
	}
	return n
}

func (e *fakeEnv) fetch(_ context.Context, u weburl.URL, dst io.Writer) error {
	e.mu.Lock()
	e.fetches++
	e.mu.Unlock()
	e.record("fetch %s", u.Raw())
	if e.onFetch != nil {
		return e.onFetch(dst)
	}
	_, err := dst.Write(e.archive)
	return err
}

func (e *fakeEnv) fetchCount() int {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.fetches
}

// run dispatches on the shape of the command: the release's own probe argv, or
// an assertion.
func (e *fakeEnv) run(_ context.Context, c *command) ([]byte, error) {
	switch {
	case slices.Equal(c.Args, e.release.ProbeArgs):
		e.record("probe %s", c.Path)
		if e.onProbe != nil {
			return e.onProbe(c.Path)
		}
		return e.probeAnswer(c.Path)
	default:
		e.record("assert %s on %s", strings.Join(c.Args, " "), c.Path)
		if e.onAssert != nil {
			return nil, e.onAssert(c.Path, c.Args)
		}
		return nil, nil
	}
}

// sync wraps a production barrier: it records the call as "fsync <path>", the
// one form for a file and a directory, and runs onSync before the barrier.
func (e *fakeEnv) sync(barrier func(path string) error) func(path string) error {
	return func(path string) error {
		e.record("fsync %s", path)
		if e.onSync != nil {
			if err := e.onSync(path); err != nil {
				return err
			}
		}
		return barrier(path)
	}
}

// rename stands in for the manager's rename seam. The seam is root-RELATIVE (see
// [renameIn]), and the hook is not: it keeps taking the two ABSOLUTE paths, because
// what a test wants to name is the file it staged, not an offset into a root handle
// it never opened. The join happens here, once, and the rename is the production
// [renameIn], so a test of where a rename lands tests that function.
func (e *fakeEnv) rename(root *os.Root, oldname, newname string) error {
	oldpath := filepath.Join(root.Name(), oldname)
	newpath := filepath.Join(root.Name(), newname)
	e.record("rename %s -> %s", oldpath, newpath)
	if e.onRename != nil {
		if err := e.onRename(oldpath, newpath); err != nil {
			return err
		}
	}
	return renameIn(root, oldname, newname)
}

func (e *fakeEnv) writeInRoot(ctx context.Context, root *os.Root, name string, data []byte, opts ...filesafe.WriteOption) (filesafe.Result, error) {
	path := filepath.Join(root.Name(), name)
	e.record("write %s", path)
	e.mu.Lock()
	e.writeOpts = append(e.writeOpts, opts)
	e.mu.Unlock()
	if e.onWrite != nil {
		return e.onWrite(path)
	}
	return filesafe.WriteFileInRoot(ctx, root, name, data, opts...)
}

func (e *fakeEnv) sweep(ctx context.Context, root *os.Root, maxAge time.Duration, opts ...filesafe.SweepOption) (filesafe.SweepResult, error) {
	e.mu.Lock()
	e.sweepOpts = append(e.sweepOpts, opts)
	e.mu.Unlock()
	return filesafe.CleanupStaleTempsInRoot(ctx, root, maxAge, opts...)
}

func (e *fakeEnv) sleep(_ context.Context, d time.Duration) error {
	e.mu.Lock()
	e.slept = append(e.slept, d)
	e.mu.Unlock()
	return nil
}

func (e *fakeEnv) sleeps() []time.Duration {
	e.mu.Lock()
	defer e.mu.Unlock()
	return slices.Clone(e.slept)
}

// writeFakeBinary writes an executable file that records the version it answers
// the probe with, so a test can "tamper" with an installed artifact by rewriting
// its content.
func writeFakeBinary(path, version string) error {
	// An executable bit is the point: selfContained rejects anything else.
	return os.WriteFile(path, []byte(fakeBinaryBody(version)), 0o755)
}

// fakeBinaryBody is the content of a fake artifact at one version.
func fakeBinaryBody(version string) string {
	return "fake artifact\nversion=" + version + "\n"
}

// probeAnswer reads the version a fake artifact encodes and renders it in the
// shape this profile's probe prints.
func (e *fakeEnv) probeAnswer(path string) ([]byte, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	for line := range strings.SplitSeq(string(raw), "\n") {
		if v, ok := strings.CutPrefix(line, "version="); ok {
			return []byte(e.probeAnswerFor(v)), nil
		}
	}
	return nil, fmt.Errorf("%s is not a fake artifact", path)
}

// placedAt is the activation time placeVersion gives every directory it writes, so
// placed versions share one and retention orders them by version precedence,
// whatever timestamp resolution the filesystem has.
var placedAt = time.Unix(1600000000, 0)

// placeVersion writes a COMPLETE version directory straight onto the volume,
// standing in for an install a previous start finished.
func (e *fakeEnv) placeVersion(version string, names ...string) string {
	e.t.Helper()
	dir := e.versionDir(version)
	if len(names) == 0 {
		names = []string{e.release.Name}
	}
	if err := os.MkdirAll(dir, 0o755); err != nil {
		e.t.Fatalf("MkdirAll(%s): %v", dir, err)
	}
	for _, n := range names {
		if err := writeFakeBinary(filepath.Join(dir, n), version); err != nil {
			e.t.Fatalf("writeFakeBinary(%s): %v", n, err)
		}
	}
	if err := os.WriteFile(filepath.Join(dir, sentinelName), []byte(version+"\n"), 0o600); err != nil {
		e.t.Fatalf("write sentinel: %v", err)
	}
	if err := os.Chtimes(dir, placedAt, placedAt); err != nil {
		e.t.Fatalf("Chtimes(%s): %v", dir, err)
	}
	return dir
}

// placePartial writes a version directory with the artifacts but NO sentinel: the
// shape an interrupted install leaves behind.
func (e *fakeEnv) placePartial(version string) string {
	e.t.Helper()
	dir := e.versionDir(version)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		e.t.Fatalf("MkdirAll(%s): %v", dir, err)
	}
	if err := writeFakeBinary(filepath.Join(dir, e.release.Name), version); err != nil {
		e.t.Fatalf("writeFakeBinary(%s): %v", e.release.Name, err)
	}
	return dir
}

func (e *fakeEnv) versionsRoot() string {
	return filepath.Join(e.root, e.release.Name+versionsSuffix)
}

func (e *fakeEnv) versionDir(version string) string {
	return filepath.Join(e.versionsRoot(), version)
}

func (e *fakeEnv) statePath() string {
	return filepath.Join(e.versionsRoot(), stateFile)
}

// versionDirs lists the non-staging entries under the installation root.
func (e *fakeEnv) versionDirs() []string {
	entries, err := os.ReadDir(e.versionsRoot())
	if err != nil {
		return nil
	}
	out := []string{}
	for _, entry := range entries {
		if !strings.HasPrefix(entry.Name(), ".") {
			out = append(out, entry.Name())
		}
	}
	return out
}

// dirNames lists the names in dir, sorted.
func dirNames(t *testing.T, dir string) []string {
	t.Helper()
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatalf("ReadDir(%s): %v", dir, err)
	}
	names := make([]string, 0, len(entries))
	for _, e := range entries {
		names = append(names, e.Name())
	}
	return names
}

func exists(path string) bool {
	_, err := os.Lstat(path)
	return err == nil
}

// openRoot opens dir as an os.Root closed when the test ends.
func openRoot(t *testing.T, dir string) *os.Root {
	t.Helper()
	root, err := os.OpenRoot(dir)
	if err != nil {
		t.Fatalf("OpenRoot(%s): %v", dir, err)
	}
	t.Cleanup(func() { _ = root.Close() })
	return root
}
