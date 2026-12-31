package pin

import (
	"bytes"
	"context"
	"crypto/sha256"
	"crypto/tls"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"time"

	"github.com/cplieger/go/core/filesafe"
	"github.com/cplieger/go/httpclient/v2"
	"github.com/cplieger/go/ssrf/v2"
	"github.com/cplieger/go/unpack"
	"github.com/cplieger/toolbelt/v3/internal/decompressor"
	"github.com/cplieger/toolbelt/v3/internal/errtext"
	"github.com/cplieger/toolbelt/v3/internal/oserr"
	"github.com/cplieger/toolbelt/v3/internal/weburl"
)

// The placeholders a URL template carries.
const (
	versionPlaceholder = "{version}"
	archPlaceholder    = "{arch}"
)

// Transfer ceilings and watchdogs.
const (
	maxArchiveBytes int64 = 2 << 30
	// stallWindow aborts a transfer that makes no progress for this long. A flat
	// absolute deadline on a large download is a BANDWIDTH FLOOR rather than a
	// hang guard, so lack of progress is what bounds it.
	stallWindow = 60 * time.Second
	// connectTimeout bounds only the handshake, never the body.
	connectTimeout = 20 * time.Second
)

// command is one bounded external command execution. It is the manager's only
// path to a subprocess, so replacing the runner removes every process dependency
// from the tests.
type command struct {
	// Path is the absolute program path.
	Path string
	// Env holds extra variables appended to the process environment.
	Env []string
	// Args are passed as separate elements, never through a shell.
	Args []string
	// Timeout bounds the run; every call site sets one.
	Timeout time.Duration
}

// runCommand is the manager's process-execution seam.
type runCommand func(ctx context.Context, c *command) ([]byte, error)

// waitDelay bounds the wait for a killed command's output pipes: a child that
// forked before dying leaves a grandchild holding them, and without the delay a
// wedged one would stall a start despite the timeout. A variable so the tests can
// shorten it.
var waitDelay = 5 * time.Second

// requestWindow bounds client.Do, from the request to the final response's
// headers. net/http drains up to 2 KiB of each redirect's body inside it,
// before the stall watchdog runs. A variable so the tests can shorten it.
var requestWindow = stallWindow

// fetchTLSConfig is nil (the system roots) except in tests, which trust an
// httptest server through it.
var fetchTLSConfig *tls.Config

// fetchTestOptions is nil except in tests, which admit a loopback server's
// address and port through it.
var fetchTestOptions []ssrf.TransportOption

// startError is a command that never started: the system refused to run it,
// or its deadline passed first. Nothing ran, so it says nothing about the
// program, except ENOEXEC, the kernel's verdict on the file itself.
type startError struct{ err error }

func (e *startError) Error() string { return e.err.Error() }

func (e *startError) Unwrap() error { return e.err }

// execRunner is the production runner: one bounded, context-cancellable
// subprocess with no shell in the path. A failure to start it is a
// [startError]; stdout is returned whatever the outcome.
func execRunner(ctx context.Context, c *command) ([]byte, error) {
	ctx, cancel := context.WithTimeout(ctx, c.Timeout)
	defer cancel()
	// #nosec G204 -- the path and args come from the caller's own profile and
	// the operator-supplied pin, never from request data, and they are passed as
	// separate argv elements so no shell parses them.
	cmd := exec.CommandContext(ctx, c.Path, c.Args...)
	cmd.WaitDelay = waitDelay
	if len(c.Env) > 0 {
		cmd.Env = append(os.Environ(), c.Env...)
	}
	var stdout bytes.Buffer
	cmd.Stdout = &stdout
	if err := cmd.Start(); err != nil {
		return nil, &startError{err: err}
	}
	err := cmd.Wait()
	return stdout.Bytes(), err
}

// httpFetch is the production archive fetcher: https redirects to hosts the
// ssrf URL policy accepts as written, a bounded body and a stall watchdog instead of an absolute deadline. A non-200
// body is closed unread, so a stalled error body cannot hold the caller. Its
// errors carry no part of the
// URL or of the server's answer beyond the status code: net/http quotes the
// URL, a redirect's Location and a reason phrase, any of which can carry a
// credential.
func httpFetch(ctx context.Context, u weburl.URL, dst io.Writer, proxy func(*http.Request) (*url.URL, error), log *slog.Logger) error {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u.Raw(), http.NoBody)
	if err != nil {
		return fetchFailure("building the archive request failed", err)
	}
	// Every hop dials through the address check, and a proxy gets a CONNECT
	// to the checked IP address.
	base := ssrf.SafeTransport(append([]ssrf.TransportOption{
		ssrf.WithAllowedPorts(443), ssrf.WithProxy(proxy), ssrf.WithLogger(log),
	}, fetchTestOptions...)...)
	base.TLSHandshakeTimeout = connectTimeout
	base.ResponseHeaderTimeout = connectTimeout
	base.TLSClientConfig = fetchTLSConfig
	transport := &lastTripTransport{next: base}
	// A redirect must be https to a host that is not a private address or
	// localhost as written, within ten hops; the dial still checks the
	// address it reaches. The policy also deletes the Referer net/http has
	// already set to the previous URL, whose path and query can carry a
	// credential.
	client := &http.Client{Transport: transport, CheckRedirect: ssrf.NewURLPolicy().WithLogger(log).RedirectPolicy(nil)}
	defer client.CloseIdleConnections()
	timer := time.AfterFunc(requestWindow, cancel)
	resp, err := client.Do(req)
	if !timer.Stop() && err != nil {
		return fmt.Errorf("fetching the archive: no response within %s", requestWindow)
	}
	if err != nil {
		what := "fetching the archive failed"
		if transport.err == nil || transport.redirected {
			// With every round trip answered, the client refused the redirect.
			what += " at a redirect"
		} else if _, ok := errors.AsType[*ssrf.Error](err); ok && u.Hostname() != "" {
			what = "fetching the archive from " + u.Hostname() + " failed"
		}
		return transferError(what, err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return transferError(fmt.Sprintf("fetching the archive: HTTP %d", resp.StatusCode), &httpclient.StatusError{Code: resp.StatusCode})
	}
	return copyWithStallGuard(cancel, dst, io.LimitReader(resp.Body, maxArchiveBytes), stallWindow)
}

// lastTripTransport records the last round trip's error and whether a redirect
// asked for it, so a failure is told of the right server.
type lastTripTransport struct {
	next       *http.Transport
	err        error
	redirected bool
}

func (t *lastTripTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	resp, err := t.next.RoundTrip(req)
	t.err, t.redirected = err, req.Response != nil
	return resp, err
}

func (t *lastTripTransport) CloseIdleConnections() { t.next.CloseIdleConnections() }

// transferError renders a failed transfer as what and [errtext.Why] alone:
// LastError can reach the app's own clients.
func transferError(what string, err error) error {
	return fetchFailure(what+". "+errtext.Why(err), err)
}

// fetchError is a failed fetch: a fixed message, and a cause that errors.Is
// can match but nothing can reach. The cause's text can quote the URL, the
// proxy's address or password, the proxy's answer or a server's GOAWAY debug
// data, so it has no Unwrap and every format verb prints the message. The
// cause sits behind a pointer as well, so a reflective dump of a dereferenced
// fetchError, which skips Format, prints an address.
type fetchError struct {
	cause *fetchCause
	msg   string
}

type fetchCause struct{ err error }

func fetchFailure(msg string, cause error) error {
	return &fetchError{msg: msg, cause: &fetchCause{err: cause}}
}

func (e *fetchError) Error() string { return e.msg }

// Is reports whether the cause matches target, such as context.Canceled or
// syscall.ECONNRESET.
func (e *fetchError) Is(target error) bool { return errors.Is(e.cause.err, target) }

// Format prints the message for every verb, %#v included.
func (e *fetchError) Format(f fmt.State, _ rune) { _, _ = io.WriteString(f, e.msg) }

// failedFetch is err as the attributes of a log line: its text, and beside a
// failed fetch the word for its cause.
func failedFetch(err error) []any {
	attrs := []any{"reason", err.Error()}
	if e, ok := errors.AsType[*fetchError](err); ok {
		if cause := httpclient.CauseWord(e.cause.err); cause != "" {
			attrs = append(attrs, "cause", cause)
		}
	}
	return attrs
}

// copyWithStallGuard streams src into dst, cancelling the transfer when no bytes
// arrive for window, and names a failure of dst as the archive file's, not
// the transfer's. It refuses an empty body: a zero-length "success" is a
// partial download, and the digest check would otherwise report it as a mismatch
// and hide the real cause.
func copyWithStallGuard(cancel context.CancelFunc, dst io.Writer, src io.Reader, window time.Duration) error {
	progress := make(chan struct{}, 1)
	done := make(chan struct{})
	stalled := make(chan struct{})
	go func() {
		timer := time.NewTimer(window)
		defer timer.Stop()
		for {
			select {
			case <-done:
				return
			case <-progress:
				timer.Reset(window)
			case <-timer.C:
				close(stalled)
				cancel()
				return
			}
		}
	}()

	out := &destination{w: dst}
	written, err := io.Copy(out, readerFunc(func(p []byte) (int, error) {
		n, rerr := src.Read(p)
		if n > 0 {
			select {
			case progress <- struct{}{}:
			default:
			}
		}
		return n, rerr
	}))
	close(done)

	select {
	case <-stalled:
		return fmt.Errorf("archive transfer made no progress for %s and was aborted", window)
	default:
	}
	if out.err != nil {
		return oserr.Failure("writing the archive file", out.err)
	}
	if err != nil {
		return transferError("reading the archive body failed", err)
	}
	if written == 0 {
		return errors.New("archive body was empty, which suggests a partial download")
	}
	return nil
}

// readerFunc adapts a function to io.Reader so the copy can observe progress
// without a bespoke type.
type readerFunc func(p []byte) (int, error)

func (f readerFunc) Read(p []byte) (int, error) { return f(p) }

// destination keeps the first failure of w, a short write included, so the
// copy can tell its destination's failure from its source's.
type destination struct {
	w   io.Writer
	err error
}

func (d *destination) Write(p []byte) (int, error) {
	n, err := d.w.Write(p)
	if err == nil && n < len(p) {
		err = io.ErrShortWrite
	}
	if err != nil && d.err == nil {
		d.err = err
	}
	return n, err
}

// The staging tree's fixed layout under its own root. Named so the absolute paths
// below and the root-relative names [Manager.assemble] and [Manager.publish] hand
// to an [os.Root] have one source rather than two spellings that can drift.
const (
	stageExtractDir = "x"
	stageVersionDir = "v"
)

// extractLimits bound one extraction: a pinned archive is commonly hundreds of
// megabytes, so these are sanity bounds against a hostile or corrupt response.
var extractLimits = unpack.Limits{MaxBytes: 3 << 30, MaxEntries: 20000, MaxEntryBytes: 3 << 30, MaxDict: decompressor.MaxDict}

// stageTree is one in-progress installation: the extracted archive and the
// version directory that will be renamed into place. Both live under the
// installation root, so the publish stays a same-filesystem rename.
type stageTree struct {
	root string
	// rel is root's own name relative to the installation root, which is what
	// [Manager.publish] needs to name the staged version directory to an [os.Root]
	// on that root.
	rel        string
	extract    string
	versionDir string
}

// archiveFile starts an install attempt in the operation slot: it logs it and
// creates the unlinked file [Manager.downloadArchive] fetches the archive into
// outside the slot.
func (m *Manager) archiveFile() (*os.File, error) {
	m.log.Info("pin.install.started", "detail", "The app's own program is being installed.", "package", m.cfg.Name, "version", m.cfg.Version, "arch", m.cfg.goarch)
	if m.cfg.Notice != "" {
		m.log.Info("pin.install.notice", "detail", "The app has a notice about the program that is being installed.", "notice", m.cfg.Notice, "package", m.cfg.Name, "version", m.cfg.Version)
	}
	return m.anonymousFile()
}

// install publishes one downloaded archive, or returns why the download
// failed. The archive's bytes go from one unlinked descriptor through the
// digest check into the extraction.
func (m *Manager) install(ctx context.Context, dl *download) error {
	if dl.err != nil {
		return dl.err
	}
	stage, stageErr := m.newStage()
	if stageErr != nil {
		return stageErr
	}
	defer os.RemoveAll(stage.root)

	if err := m.extract(ctx, dl.archive, stage); err != nil {
		return err
	}
	// The archive's blocks are the caller's disk, and nothing after the extraction
	// reads them. Release them before the gates and the publish run,
	// rather than holding a copy of the download alongside the extracted tree and
	// the version directory for the rest of the install.
	if err := dl.archive.close(); err != nil {
		return oserr.Failure("closing the archive", err)
	}
	staged, err := m.stageArtifact(stage)
	if err != nil {
		return err
	}
	if err := m.gateStaged(ctx, staged); err != nil {
		return err
	}
	if err := m.assemble(stage, staged); err != nil {
		return err
	}
	if err := m.publish(stage); err != nil {
		return err
	}
	m.log.Info("pin.install.done", "detail", "The app's own program is installed.", "package", m.cfg.Name, "version", m.cfg.Version,
		"dir", m.rootRel(m.versionDir(m.cfg.Version)))
	return nil
}

// extract unpacks the verified archive into the staging tree. unpack confines
// every entry to the extraction directory.
func (m *Manager) extract(ctx context.Context, archive *verifiedArchive, stage *stageTree) error {
	dst, err := os.OpenRoot(stage.extract)
	if err != nil {
		return oserr.Failure("opening the extraction directory", err)
	}
	defer func() { _ = dst.Close() }()
	with, err := decompressor.For(m.format)
	if err == nil {
		_, err = unpack.Extract(ctx, dst, archive.reader(), m.format, extractLimits, with...)
		err = decompressor.Failure(m.format, err)
	}
	if err != nil {
		return fmt.Errorf("unpacking the archive: %w", err)
	}
	return nil
}

// download is the archive Ensure fetches outside the slot, between its two
// passes: the unlinked file it lands in, the verified archive or why there is
// none, what the first pass could not inspect, and which turn that pass was.
type download struct {
	file    *os.File
	archive *verifiedArchive
	err     error
	unknown map[string]error
	turn    int
}

// close releases the file. Closing twice is harmless.
func (d *download) close() { _ = d.file.Close() }

// downloadArchive fetches the pinned archive into d's file and proves it is
// the artifact the pin names; nothing downstream re-checks the digest. The
// archive stays open: the descriptor that was hashed is the one the unpacker
// reads, so the proof and the extraction are about the same bytes. It runs
// outside the operation slot.
func (m *Manager) downloadArchive(ctx context.Context, d *download) {
	fail := func(err error) {
		_ = d.file.Close()
		d.err = err
	}
	sum := sha256.New()
	// Digest the bytes as they land, so a large archive is read once.
	if err := m.fetch(ctx, m.archiveURL, io.MultiWriter(d.file, sum)); err != nil {
		fail(err)
		return
	}
	// The verified length is the descriptor's own write offset, not a stat of the
	// path: it counts the bytes that went through the hash, so the reader handed
	// out below cannot reach past what was proved.
	size, err := d.file.Seek(0, io.SeekCurrent)
	if err != nil {
		fail(oserr.Failure("measuring the archive that was written", err))
		return
	}
	got := hex.EncodeToString(sum.Sum(nil))
	if got != m.digest {
		fail(fmt.Errorf("archive SHA-256 mismatch: arch=%s expected=%s actual=%s. Bump the version and every digest literal together",
			m.cfg.goarch, m.digest, got))
		return
	}
	m.log.Info("pin.archive.verified", "detail", "The download has the checksum this app expects.",
		"package", m.cfg.Name, "arch", m.cfg.goarch, "sha256", got)
	d.archive = &verifiedArchive{file: d.file, size: size}
}

// anonymousFile returns an open, writable file under the installation root that
// is already unlinked, so only the descriptor reaches it. Create-then-unlink
// rather than O_TMPFILE, whose value is architecture-dependent; the dot prefix
// keeps the name out of every scan meanwhile.
func (m *Manager) anonymousFile() (*os.File, error) {
	f, err := os.CreateTemp(m.versionsDir, ".download-*")
	if err != nil {
		return nil, oserr.Failure("creating the archive file", err)
	}
	if err := os.Remove(f.Name()); err != nil {
		_ = f.Close()
		return nil, oserr.Failure("unlinking the archive file", err)
	}
	return f, nil
}

// verifiedArchive is a downloaded archive whose digest matched, held open on the
// descriptor its bytes were written and hashed through, with the exact length
// that hash covers.
//
// It has no path field because it has no path: the file was unlinked before the
// first byte arrived. Nothing downstream re-checks the digest, so the only thing
// making the extraction trustworthy is that it reads these bytes.
type verifiedArchive struct {
	file *os.File
	size int64
}

// reader returns a reader over exactly the verified bytes. Each call builds a
// fresh one: an [io.SectionReader] carries its own offset, so sequential reading
// by an unpacker moves nothing on the shared descriptor.
func (a *verifiedArchive) reader() *io.SectionReader {
	return io.NewSectionReader(a.file, 0, a.size)
}

// close releases the descriptor, which is also what frees the archive's disk
// space: the file is already unlinked, so this is its last reference.
func (a *verifiedArchive) close() error { return a.file.Close() }

// newStage creates the staging tree under the installation root: the
// extraction directory and the staged version directory.
func (m *Manager) newStage() (*stageTree, error) {
	root, err := os.MkdirTemp(m.versionsDir, stagePrefix+"*")
	if err != nil {
		return nil, oserr.Failure("creating the staging tree", err)
	}
	stage := &stageTree{
		root:       root,
		rel:        filepath.Base(root),
		extract:    filepath.Join(root, stageExtractDir),
		versionDir: filepath.Join(root, stageVersionDir),
	}
	if err := os.Mkdir(stage.extract, dirMode); err != nil {
		return nil, oserr.Failure("creating the staging tree's extraction directory", err)
	}
	if err := os.Mkdir(stage.versionDir, dirMode); err != nil {
		return nil, oserr.Failure("creating the staged version directory", err)
	}
	return stage, nil
}

// gateStaged refuses a staged artifact that does not answer the pinned version,
// and refuses one whose required assertions do not hold. staged is the
// artifact [Manager.stageArtifact] moved.
func (m *Manager) gateStaged(ctx context.Context, staged string) error {
	got, err := m.probeVersion(ctx, staged)
	if err != nil {
		return fmt.Errorf("probing the staged artifact: %w", err)
	}
	if got != m.cfg.Version {
		return fmt.Errorf("staged artifact reports version %q, want %q", got, m.cfg.Version)
	}
	// The required assertions are asserted against the STAGED artifact before
	// publication, so a candidate they cannot hold on never becomes a version
	// directory. This is not a substitute for the every-start reassertion in
	// finish: an assertion's effect lives in the package's mutable
	// configuration, so it has to be re-proved on every start too.
	return m.applyRequiredAssertions(ctx, staged)
}

// stageArtifact moves the primary artifact into the staged version directory
// and returns its path there, which is what the staged gate runs. The move goes
// through an [os.Root] on the staging tree, so an archive symlink at ArtifactDir
// cannot pull a file from outside it.
func (m *Manager) stageArtifact(stage *stageTree) (string, error) {
	root, err := os.OpenRoot(stage.root)
	if err != nil {
		return "", oserr.Failure("opening the staging tree", err)
	}
	defer root.Close()
	return m.moveArtifact(root, filepath.Join(stageExtractDir, m.cfg.ArtifactDir))
}

// assemble makes the staged version directory durable: the moved artifact
// synced, then the ".complete" sentinel written and synced last, then the
// directory synced; only then may publish rename it. Any sync failure fails the
// install and leaves every complete version untouched.
func (m *Manager) assemble(stage *stageTree, moved string) error {
	if err := m.syncFile(moved); err != nil {
		return oserr.Failure("syncing "+m.primary, err)
	}
	if err := m.writeSentinel(stage.versionDir); err != nil {
		return err
	}
	if err := m.syncDir(stage.versionDir); err != nil {
		return oserr.Failure("syncing the staged version directory", err)
	}
	return nil
}

// moveArtifact moves the primary artifact out of srcRel into the staged version
// directory, both inside root, and returns its absolute path. What the
// extraction directory holds proves nothing until it is moved, so the type that
// counts is the moved entry's. The read before the move only names a missing or
// wrong artifact.
func (m *Manager) moveArtifact(root *os.Root, srcRel string) (string, error) {
	fromRel := filepath.Join(srcRel, m.primary)
	fi, err := root.Lstat(fromRel)
	switch {
	case errors.Is(err, fs.ErrNotExist), err == nil && !executableFile(fi):
		return "", fmt.Errorf("no self-contained executable at %s. It is absent, not executable, or a symlink whose target is removed during staging cleanup",
			m.rootRel(filepath.Join(root.Name(), fromRel)))
	case err != nil:
		return "", m.artifactFailure(oserr.Failure("is not reachable inside the staging tree", err))
	}
	toRel := filepath.Join(stageVersionDir, m.primary)
	if err = m.rename(root, fromRel, toRel); err != nil {
		return "", m.artifactFailure(oserr.Failure("moving it into the staged version directory", err))
	}
	moved, err := root.Lstat(toRel)
	switch {
	case err != nil:
		return "", m.artifactFailure(oserr.Failure("could not be examined in the staged version directory", err))
	case !executableFile(moved):
		return "", m.artifactFailure(errors.New("not executable, or a symlink into the staging tree"))
	}
	return filepath.Join(root.Name(), toRel), nil
}

// artifactFailure names the primary artifact in a failure to stage it.
func (m *Manager) artifactFailure(err error) error {
	return fmt.Errorf("artifact %s: %w", m.primary, err)
}

// writeSentinel writes the ".complete" marker LAST, holding the version of the
// artifact the directory contains. It lives inside the directory it describes,
// so it cannot drift from that artifact. It guards against an interrupted
// install, not against an account that can write in the tree.
func (m *Manager) writeSentinel(dir string) error {
	path := filepath.Join(dir, sentinelName)
	// #nosec G306 -- a later start as another account has to read it, and it holds a version.
	if err := os.WriteFile(path, []byte(m.cfg.Version+"\n"), 0o644); err != nil {
		return oserr.Failure("writing the completion sentinel", err)
	}
	if err := m.syncFile(path); err != nil {
		return oserr.Failure("syncing the completion sentinel", err)
	}
	return nil
}

// publish renames the staged version directory to its final name and syncs the
// parent, completing the durability protocol. Pruning may only run after this
// returns nil. The delete and the rename go through one [os.Root], because both
// land at the same name in a directory another principal may write.
func (m *Manager) publish(stage *stageTree) error {
	// Ensure installs only on selection's verdict on the pin's name, and this acts
	// on that name. The retained predecessor covers a crash between the two steps.
	root, err := os.OpenRoot(m.versionsDir)
	if err != nil {
		return oserr.Failure("opening the installation root to clear the previous "+m.cfg.Version+" directory", err)
	}
	defer root.Close()
	if err := m.clearPin(root); err != nil {
		return oserr.Failure("clearing the previous "+m.cfg.Version+" directory", err)
	}
	if err := m.rename(root, filepath.Join(stage.rel, stageVersionDir), m.cfg.Version); err != nil {
		return oserr.Failure("publishing the version directory", err)
	}
	if err := m.syncDir(m.versionsDir); err != nil {
		return oserr.Failure("syncing the installation root", err)
	}
	return nil
}

// clearPin frees the pin's name in root, the versions directory. What an install
// or its cut-short removal left is removed. Anything else is a person's, and is
// moved into a new dot-prefixed directory, which no scan reads.
func (m *Manager) clearPin(root *os.Root) error {
	version := m.cfg.Version
	info, err := root.Lstat(version)
	switch {
	case errors.Is(err, fs.ErrNotExist):
		return nil
	case err != nil:
		return err
	case info.IsDir():
		found, scanErr := m.inspectVersion(version)
		if scanErr != nil {
			return scanErr
		}
		if !found.foreign {
			return m.removeVersion(root, version)
		}
	}
	dir, err := os.MkdirTemp(m.versionsDir, keptPrefix+"*")
	if err != nil {
		return err
	}
	kept := filepath.Join(filepath.Base(dir), version)
	if err := m.rename(root, version, kept); err != nil {
		return err
	}
	m.log.Warn("pin.folder.moved_aside", "detail", "A folder that is no complete version stood in the place of the wanted one and was moved aside unchanged.",
		"package", m.cfg.Name, "from", m.rootRel(m.versionDir(version)), "to", m.rootRel(m.versionDir(kept)))
	return nil
}

// writeState writes data as the state record in the versions directory at
// fileMode, through an [os.Root] on that directory, so neither the temp nor the
// record can be redirected out of it, and refuses a write it cannot commit.
func (m *Manager) writeState(data []byte) error {
	root, err := os.OpenRoot(m.versionsDir)
	if err != nil {
		return oserr.Failure("opening the installation root to write "+stateFile, err)
	}
	defer root.Close()
	// Each write stages under a fresh temp name, so a crash orphan accumulates
	// unless a later write sweeps it.
	logTo := filesafe.WithLogger(m.log)
	swept, err := m.sweep(context.Background(), root, staleTempAge, logTo)
	switch {
	case err != nil:
		m.log.Warn("pin.state.sweep_failed", "detail", "Left-over files beside the saved state could not all be deleted.",
			"package", m.cfg.Name, "failed", swept.Failed, "reason", oserr.Reduce(err).Error())
	case swept.Failed > 0:
		m.log.Warn("pin.state.sweep_failed", "detail", "Left-over files beside the saved state could not all be deleted.",
			"package", m.cfg.Name, "failed", swept.Failed)
	}
	// filesafe would warn at each write that others reach the file, which
	// makeTree says once.
	res, err := m.writeInRoot(context.Background(), root, stateFile, data, filesafe.WithMode(fileMode), filesafe.WithLogger(slog.New(slog.DiscardHandler)))
	if err != nil {
		return oserr.Failure("writing "+stateFile, err)
	}
	if !res.Durable {
		return fmt.Errorf("writing %s: %w", stateFile, errNotDurable)
	}
	return nil
}

// renameIn is the production rename: root-relative, so the kernel resolves both
// names inside root and refuses either one that leaves it. Every rename this
// package makes lands beside entries something else may have written (the
// extracted archive, the version directory it replaces, the co-owned link
// directory), where a symlink in either pathname would move the rename.
func renameIn(root *os.Root, oldname, newname string) error {
	return root.Rename(oldname, newname)
}

// syncFile commits the contents of the file at path to stable storage. fsync
// on a read-only descriptor is valid on Linux.
func syncFile(path string) error {
	f, err := os.Open(path) // #nosec G304 -- path is always built from Root and this package's own constants.
	if err != nil {
		return err
	}
	defer f.Close()
	return f.Sync()
}

// flushDir is filesafe.SyncDir, a package var so a test can return the
// not-Durable verdict filesafe never gives on Linux.
var flushDir = filesafe.SyncDir

// syncDir commits dir's entries, which makes a rename or removal in it
// durable. The path is resolved first because filesafe.SyncDir refuses a final
// symlink, and a symlinked Root, LinkDir or versions directory is a supported
// layout; dir is built from the absolute Root, so the resolved path is too.
func syncDir(dir string) error {
	resolved, err := filepath.EvalSymlinks(dir)
	if err != nil {
		return err
	}
	res, err := flushDir(resolved)
	if err != nil {
		return err
	}
	if !res.Durable {
		return errNotDurable
	}
	return nil
}
