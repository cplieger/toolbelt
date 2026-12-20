//go:build linux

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

	"github.com/cplieger/go/filesafe"
	"github.com/cplieger/go/httpclient/v2"
	"github.com/cplieger/go/ssrf/v2"
	"github.com/cplieger/go/systembin"
	"github.com/cplieger/toolbelt/v3/internal/unpack"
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
		if transport.err == nil {
			// Every round trip answered, so the client refused a redirect.
			return fetchFailure("fetching the archive failed at a redirect", err)
		}
		if se, ok := errors.AsType[*ssrf.Error](err); ok {
			// The host is the configured one, never a redirect's.
			host, _ := u.Hostname()
			verb := "refused"
			if se.Kind == ssrf.KindDNSFailed {
				verb = "failed"
			}
			return fetchFailure(fmt.Sprintf("fetching the archive from %s %s: %s", host, verb, se.Kind), err)
		}
		if pe, ok := errors.AsType[*ssrf.ProxyError](err); ok {
			// The reason alone: LastError can reach the app's own clients.
			return fetchFailure("fetching the archive failed at the outbound proxy: "+pe.Reason.String(), err)
		}
		return transferError("fetching the archive", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("fetching the archive: unexpected status %d", resp.StatusCode)
	}
	return copyWithStallGuard(cancel, dst, io.LimitReader(resp.Body, maxArchiveBytes), stallWindow)
}

// lastTripTransport records the last round trip's error, so a failed request
// can be told apart as a transport failure or a refused redirect.
type lastTripTransport struct {
	next *http.Transport
	err  error
}

func (t *lastTripTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	resp, err := t.next.RoundTrip(req)
	t.err = err
	return resp, err
}

func (t *lastTripTransport) CloseIdleConnections() { t.next.CloseIdleConnections() }

// transferError renders a failed transfer as op with its cancellation or its
// failure's class.
func transferError(op string, err error) error {
	cause := withoutURL(err)
	if errors.Is(cause, context.Canceled) {
		return fetchFailure(op+" canceled", cause)
	}
	msg := op + " failed"
	if c := httpclient.CauseOf(cause); c != httpclient.CauseUnknown {
		msg = fmt.Sprintf("%s: %s", msg, c)
	}
	return fetchFailure(msg, cause)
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

// withoutURL unwraps a *url.Error, which renders the raw request URL with
// its userinfo username and query intact, to its cause.
func withoutURL(err error) error {
	if urlErr, ok := errors.AsType[*url.Error](err); ok {
		return urlErr.Err
	}
	return err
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
		return osFailure("writing the archive file", out.err)
	}
	if err != nil {
		return transferError("reading the archive body", err)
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
var extractLimits = unpack.Limits{MaxBytes: 3 << 30, MaxEntries: 20000}

// systemCommand is a variable so a test can point the decompressor at a stub.
var systemCommand = systembin.Command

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

// install performs one complete installation attempt; on every failure path
// nothing outside the staging tree is left and the versions on the volume keep
// serving. Custody of the installation root is proved before a byte is fetched,
// the archive's bytes go from one unlinked descriptor through the digest check
// into the extraction, and nothing staged runs before the directory it runs
// from is judged.
func (m *Manager) install(ctx context.Context) error {
	m.log.Info("installing", "package", m.cfg.Name, "version", m.cfg.Version, "arch", m.cfg.goarch)
	if m.cfg.Notice != "" {
		m.log.Info(m.cfg.Notice, "package", m.cfg.Name, "version", m.cfg.Version)
	}

	if err := m.ensureVersionsDir(); err != nil {
		return err
	}
	if err := m.requireCustody(); err != nil {
		return err
	}

	archive, dlErr := m.downloadArchive(ctx)
	if dlErr != nil {
		return dlErr
	}
	// Closed as soon as the extraction is done; the defer only covers the failure
	// paths between here and there. Closing twice is harmless.
	defer func() { _ = archive.close() }()

	stage, stageErr := m.newStage()
	if stageErr != nil {
		return stageErr
	}
	defer os.RemoveAll(stage.root)

	if err := m.extract(ctx, archive, stage); err != nil {
		return err
	}
	// The archive's blocks are the caller's disk, and nothing after the extraction
	// reads them. Release them before the gates and the publish run,
	// rather than holding a copy of the download alongside the extracted tree and
	// the version directory for the rest of the install.
	if err := archive.close(); err != nil {
		return osFailure("closing the archive", err)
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
	m.mu.Lock()
	m.installed[m.cfg.Version] = true
	m.mu.Unlock()
	m.log.Info("installed", "package", m.cfg.Name, "version", m.cfg.Version,
		"dir", m.rootRel(m.versionDir(m.cfg.Version)))
	return nil
}

// extract unpacks the verified archive into the staging tree through
// internal/unpack, which confines every entry to the extraction directory.
func (m *Manager) extract(ctx context.Context, archive *verifiedArchive, stage *stageTree) error {
	dst, err := os.OpenRoot(stage.extract)
	if err != nil {
		return osFailure("opening the extraction directory", err)
	}
	defer func() { _ = dst.Close() }()
	if err := unpack.Archive(ctx, archive.reader(), m.format, dst, extractLimits, systemCommand); err != nil {
		return fmt.Errorf("unpacking the archive: %w", err)
	}
	return nil
}

// downloadArchive fetches the pinned archive and proves it is the artifact the
// pin names; nothing downstream re-checks the digest. The file is created in the
// installation root, whose custody was just proved, and unlinked at once, so its
// bytes have no name another principal could repoint and nothing to clean up. It
// returns the archive still open: the descriptor that was hashed is the one the
// unpacker reads, so the proof and the extraction are about the same bytes.
func (m *Manager) downloadArchive(ctx context.Context) (*verifiedArchive, error) {
	f, err := m.anonymousFile()
	if err != nil {
		return nil, err
	}
	sum := sha256.New()
	// Digest the bytes as they land, so a large archive is read once.
	if fetchErr := m.fetch(ctx, m.archiveURL, io.MultiWriter(f, sum)); fetchErr != nil {
		_ = f.Close()
		return nil, fetchErr
	}
	// The verified length is the descriptor's own write offset, not a stat of the
	// path: it counts the bytes that went through the hash, so the reader handed
	// out below cannot reach past what was proved.
	size, err := f.Seek(0, io.SeekCurrent)
	if err != nil {
		_ = f.Close()
		return nil, osFailure("measuring the archive that was written", err)
	}
	got := hex.EncodeToString(sum.Sum(nil))
	if got != m.digest {
		_ = f.Close()
		return nil, fmt.Errorf("archive SHA-256 mismatch: arch=%s expected=%s actual=%s. Bump the version and every digest literal together",
			m.cfg.goarch, m.digest, got)
	}
	m.log.Info("archive SHA-256 verified against the pinned digest",
		"package", m.cfg.Name, "arch", m.cfg.goarch, "sha256", got)
	return &verifiedArchive{file: f, size: size}, nil
}

// anonymousFile returns an open, writable file under the installation root that
// is already unlinked, so only the descriptor reaches it. Create-then-unlink
// rather than O_TMPFILE, whose value is architecture-dependent; the instant
// between the two is inside a directory whose custody was just proved, and the
// dot prefix keeps the name out of every scan meanwhile.
func (m *Manager) anonymousFile() (*os.File, error) {
	f, err := os.CreateTemp(m.versionsDir, ".download-*")
	if err != nil {
		return nil, osFailure("creating the archive file", err)
	}
	if err := os.Remove(f.Name()); err != nil {
		_ = f.Close()
		return nil, osFailure("unlinking the archive file", err)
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
// extraction directory and the staged version directory. No mode is repaired:
// the version directory is judged before anything in it runs
// ([Manager.stageArtifact]), and the extraction directory is never judged, so
// nothing in it runs.
func (m *Manager) newStage() (*stageTree, error) {
	root, err := os.MkdirTemp(m.versionsDir, stagePrefix+"*")
	if err != nil {
		return nil, osFailure("creating the staging tree", err)
	}
	stage := &stageTree{
		root:       root,
		rel:        filepath.Base(root),
		extract:    filepath.Join(root, stageExtractDir),
		versionDir: filepath.Join(root, stageVersionDir),
	}
	if err := os.Mkdir(stage.extract, dirMode); err != nil {
		return nil, osFailure("creating the staging tree's extraction directory", err)
	}
	if err := os.Mkdir(stage.versionDir, dirMode); err != nil {
		return nil, osFailure("creating the staged version directory", err)
	}
	return stage, nil
}

// ensureVersionsDir creates the installation root, so custody can be judged on the
// directory that will actually hold the tree rather than on the deepest ancestor
// that happened to exist. It requests dirMode and does not read the result back:
// what the filesystem stored is the custody check's question, and its answer is a
// verdict rather than a repair.
func (m *Manager) ensureVersionsDir() error {
	if err := os.MkdirAll(m.versionsDir, dirMode); err != nil {
		return osFailure("creating the installation root", err)
	}
	return nil
}

// gateStaged refuses a staged artifact that does not answer the pinned version,
// and refuses one whose required assertions do not hold. staged is the
// artifact [Manager.stageArtifact] moved and judged.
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
// and returns its path there, which is what the staged gate runs. That
// directory and every directory above it pass the custody check first, so no
// other principal can replace the moved artifact. A refusal of the installation
// root itself ends the operation ([Manager.requireCustody]); one below it
// refuses this install. The move goes through an [os.Root] on the staging tree,
// so an archive symlink at ArtifactDir cannot pull a file from outside it.
func (m *Manager) stageArtifact(stage *stageTree) (string, error) {
	if err := m.trust.CheckCustody(stage.versionDir, true); err != nil {
		if rootErr := m.requireCustody(); rootErr != nil {
			return "", rootErr
		}
		return "", fmt.Errorf("refusing to run the staged artifact, because the staged version directory fails the custody check: %w", err)
	}
	root, err := os.OpenRoot(stage.root)
	if err != nil {
		return "", osFailure("opening the staging tree", err)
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
		return osFailure("syncing "+m.primary, err)
	}
	if err := m.writeSentinel(stage.versionDir); err != nil {
		return err
	}
	// The last point at which the directory itself and the sentinel, which this
	// package created, can be refused, by the predicate selection applies: a
	// filesystem may store a wider mode than requested (an inherited NFSv4 ACE on
	// OpenZFS), and publishing it would install a version selection refuses forever,
	// each attempt reporting success.
	wide, refusal, inspectErr := m.wideArtifact(stage.versionDir)
	if inspectErr != nil {
		return fmt.Errorf("refusing to publish the staged version directory, which could not be inspected: %w", inspectErr)
	}
	if wide != "" {
		// Same wording discipline as selectActive's refusal in versions.go, because
		// this is the same verdict reached one step earlier: name what is wrong in terms
		// the operator can act on rather than echoing wideArtifact's "." marker.
		what := fmt.Sprintf("an entry in it (%s)", wide)
		if wide == "." {
			what = "the directory itself"
		}
		return fmt.Errorf("refusing to publish the staged version directory, which selection would never activate, because %s %w", what, refusal)
	}
	if err := m.syncDir(stage.versionDir); err != nil {
		return osFailure("syncing the staged version directory", err)
	}
	return nil
}

// moveArtifact moves the primary artifact out of srcRel into the staged version
// directory, both inside root, and returns its absolute path. The extraction
// directory was never judged, so what it holds proves nothing until it is
// moved: the type and the custody that count are the moved entry's, read
// through root so they judge a file inside the staging tree. The read before
// the move only names a missing or wrong artifact.
func (m *Manager) moveArtifact(root *os.Root, srcRel string) (string, error) {
	fromRel := filepath.Join(srcRel, m.primary)
	fi, err := root.Lstat(fromRel)
	switch {
	case errors.Is(err, fs.ErrNotExist), err == nil && !executableFile(fi):
		return "", fmt.Errorf("no self-contained executable at %s. It is absent, not executable, or a symlink whose target is removed during staging cleanup",
			m.rootRel(filepath.Join(root.Name(), fromRel)))
	case err != nil:
		return "", m.artifactFailure(osFailure("is not reachable inside the staging tree", err))
	}
	toRel := filepath.Join(stageVersionDir, m.primary)
	if err := m.rename(root, fromRel, toRel); err != nil {
		return "", m.artifactFailure(osFailure("moving it into the staged version directory", err))
	}
	moved, err := root.Lstat(toRel)
	switch {
	case err != nil:
		return "", m.artifactFailure(osFailure("could not be examined in the staged version directory", err))
	case !executableFile(moved):
		return "", m.artifactFailure(errors.New("not executable, or a symlink into the staging tree"))
	}
	to := filepath.Join(root.Name(), toRel)
	// The last point at which the archive's chosen modes can be refused: a
	// writable artifact is a binary another principal can rewrite. It is
	// refused, not repaired, with the predicate's own diagnosis.
	if err := m.trust.CheckCustodyEntry(to); err != nil {
		return "", m.artifactFailure(fmt.Errorf("this package will not publish an artifact it executes that it cannot prove is private: %w", err))
	}
	return to, nil
}

// artifactFailure names the primary artifact in a failure to stage it.
func (m *Manager) artifactFailure(err error) error {
	return fmt.Errorf("artifact %s: %w", m.primary, err)
}

// writeSentinel writes the ".complete" marker LAST, holding the version of the
// artifact the directory contains. It lives inside the directory it describes,
// so it cannot drift from that artifact.
//
// It is a plain file and therefore forgeable by anyone who can write into the
// tree, which is exactly what the custody check excludes ([Manager.checkCustody]):
// that check, not the sentinel's own mode, is the defence.
func (m *Manager) writeSentinel(dir string) error {
	path := filepath.Join(dir, sentinelName)
	if err := os.WriteFile(path, []byte(m.cfg.Version+"\n"), fileMode); err != nil {
		return osFailure("writing the completion sentinel", err)
	}
	if err := m.syncFile(path); err != nil {
		return osFailure("syncing the completion sentinel", err)
	}
	return nil
}

// publish renames the staged version directory to its final name and syncs the
// parent, completing the durability protocol. Pruning may only run after this
// returns nil. The delete and the rename go through one [os.Root], because both
// land at the same name in a directory another principal may write.
func (m *Manager) publish(stage *stageTree) error {
	// Ensure installs only on selection's verdict on the pin's NAME: nothing there,
	// an incomplete directory, or one refused on what was inspected (a failed
	// probe, a wide entry, a replaced artifact), never one it could not inspect.
	// This delete and the rename act on that name. The retained predecessor covers
	// the crash window between the two. The delete goes through an [os.Root], since this is the one entry
	// here another principal may have replaced.
	root, err := os.OpenRoot(m.versionsDir)
	if err != nil {
		return osFailure("opening the installation root to clear the previous "+m.cfg.Version+" directory", err)
	}
	defer root.Close()
	if err := root.RemoveAll(m.cfg.Version); err != nil {
		return osFailure("clearing the previous "+m.cfg.Version+" directory", err)
	}
	if err := m.rename(root, filepath.Join(stage.rel, stageVersionDir), m.cfg.Version); err != nil {
		return osFailure("publishing the version directory", err)
	}
	if err := m.syncDir(m.versionsDir); err != nil {
		return osFailure("syncing the installation root", err)
	}
	return nil
}

// writeFileDurably writes data to the single path component name directly under
// [Config.Root] at fileMode, through an [os.Root] on Root so neither the temp nor the
// record can be redirected out of the tree, and refuses a write it cannot commit.
func (m *Manager) writeFileDurably(name string, data []byte) error {
	if err := os.MkdirAll(m.cfg.Root, dirMode); err != nil {
		return osFailure("creating the root directory", err)
	}
	root, err := os.OpenRoot(m.cfg.Root)
	if err != nil {
		return osFailure("opening the root directory to write "+name, err)
	}
	defer root.Close()
	// Each write stages under a fresh temp name, so a crash orphan accumulates
	// unless a later write sweeps it.
	swept, err := filesafe.CleanupStaleTempsInRoot(context.Background(), root, staleTempAge)
	switch {
	case err != nil:
		m.log.Warn("failed to sweep stale temps beside the state record",
			"package", m.cfg.Name, "failed", swept.Failed, "reason", osReason(err))
	case swept.Failed > 0:
		m.log.Warn("could not inspect or reclaim some stale temps beside the state record",
			"package", m.cfg.Name, "failed", swept.Failed)
	}
	res, err := m.writeInRoot(context.Background(), root, name, data, filesafe.WithMode(fileMode))
	if err != nil {
		return osFailure("writing "+name, err)
	}
	if !res.Durable {
		return fmt.Errorf("writing %s: %w", name, errNotDurable)
	}
	return nil
}

// renameIn is the production rename: root-relative, so the kernel resolves both
// names inside root and refuses either one that leaves it.
//
// The seam is root-relative rather than [os.Rename] over two absolute paths
// because three of this package's four renames land in territory something else
// wrote (the convenience links' directory, the state record's directory and the
// extracted archive), where a symlink at any component would move the rename
// outside Root.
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
