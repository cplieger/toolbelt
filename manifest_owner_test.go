package toolbelt

import (
	"bytes"
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/cplieger/go/core/filesafe"
	"github.com/cplieger/toolbelt/v3/internal/storefault"
)

// manifestDoc is a tools.json document holding rows, a comma-separated list
// of `"name":{...}` members.
func manifestDoc(rows string) []byte {
	return fmt.Appendf(nil, "{\"version\":%d,\"tools\":{%s}}\n", ManifestVersion, rows)
}

// templateRow is a disabled manual row: recorded intent that queues no install.
func templateRow(name string) string {
	return fmt.Sprintf(`%q:{"source":"manual","install":"true","disabled":true}`, name)
}

func readManifestFile(t *testing.T, e *Engine) []byte {
	t.Helper()
	b, err := os.ReadFile(e.store.manifestPath)
	if err != nil {
		t.Fatalf("read tools.json: %v", err)
	}
	return b
}

func writeManifestFile(t *testing.T, e *Engine, data []byte) {
	t.Helper()
	if err := os.WriteFile(e.store.manifestPath, data, 0o644); err != nil {
		t.Fatalf("Setup: write tools.json: %v", err)
	}
}

func removeManifestFile(t *testing.T, e *Engine) {
	t.Helper()
	if err := os.Remove(e.store.manifestPath); err != nil {
		t.Fatalf("Setup: remove tools.json: %v", err)
	}
}

// jobsOf counts the jobs of kind the queue holds, running, queued or finished.
func jobsOf(e *Engine, kind string) int {
	active, waiting, recent := e.Jobs()
	seen := map[string]bool{}
	for _, j := range slices.Concat(waiting, recent, []*Job{active}) {
		if j != nil && j.Kind == kind {
			seen[j.ID] = true
		}
	}
	return len(seen)
}

// settleJobs waits until the queue runs nothing, so a later count sees every
// job a step queued and a queued reconcile is not shared with the next step.
func settleJobs(t *testing.T, e *Engine) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for {
		if active, _, _ := e.Jobs(); active == nil {
			return
		}
		if time.Now().After(deadline) {
			t.Fatal("the job queue did not drain within 10s")
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func addTemplate(t *testing.T, e *Engine, name string) {
	t.Helper()
	if _, err := e.Add(t.Context(), &AddRequest{Name: name, Source: SourceManual, Install: "true", Disabled: true}); err != nil {
		t.Fatalf("Setup: Add(%s) = %v", name, err)
	}
}

func TestReplaceManifest_WaitsForTheStoreLock(t *testing.T) {
	e := newTestEngine(t, nil)
	doc := manifestDoc(templateRow("x"))
	before := jobsOf(e, JobKindReconcile)

	e.store.mu.Lock()
	done := make(chan error, 1)
	go func() { done <- e.ReplaceManifest(doc, nil) }()
	select {
	case err := <-done:
		e.store.mu.Unlock()
		t.Fatalf("ReplaceManifest returned %v while the store lock was held", err)
	case <-time.After(100 * time.Millisecond):
	}
	e.store.mu.Unlock()
	if err := <-done; err != nil {
		t.Fatalf("ReplaceManifest = %v", err)
	}
	if got := readManifestFile(t, e); !bytes.Equal(got, doc) {
		t.Errorf("tools.json = %q, want the replaced bytes %q", got, doc)
	}
	if got := jobsOf(e, JobKindReconcile); got != before+1 {
		t.Errorf("reconcile jobs = %d, want %d", got, before+1)
	}
}

// An edit made while a save waits for the lock is the one the digest is
// compared with, so the save does not write over it.
func TestReplaceManifest_ComparesUnderTheStoreLock(t *testing.T) {
	e := newTestEngine(t, nil)
	read := digestOf(readManifestFile(t, e))
	edit := manifestDoc(templateRow("edited"))

	e.store.mu.Lock()
	done := make(chan error, 1)
	go func() { done <- e.ReplaceManifest(manifestDoc(templateRow("x")), read) }()
	select {
	case err := <-done:
		e.store.mu.Unlock()
		t.Fatalf("ReplaceManifest returned %v while the store lock was held", err)
	case <-time.After(100 * time.Millisecond):
	}
	writeManifestFile(t, e, edit)
	e.store.mu.Unlock()
	if err := <-done; !errors.Is(err, ErrManifestStale) {
		t.Errorf("ReplaceManifest = %v, want ErrManifestStale", err)
	}
	if got := readManifestFile(t, e); !bytes.Equal(got, edit) {
		t.Errorf("tools.json = %q, want the edit %q kept", got, edit)
	}
}

func digestOf(b []byte) *[sha256.Size]byte {
	sum := sha256.Sum256(b)
	return &sum
}

func TestReplaceManifest_WritesOverTheFileTheCallerRead(t *testing.T) {
	e := newTestEngine(t, nil)
	doc := manifestDoc(templateRow("x"))
	if err := e.ReplaceManifest(doc, digestOf(readManifestFile(t, e))); err != nil {
		t.Fatalf("ReplaceManifest = %v", err)
	}
	if got := readManifestFile(t, e); !bytes.Equal(got, doc) {
		t.Errorf("tools.json = %q, want the replaced bytes %q", got, doc)
	}
}

func TestReplaceManifest_ARefusalWritesNothing(t *testing.T) {
	e := newTestEngine(t, nil)
	orig := readManifestFile(t, e)

	t.Run("another file than the caller read", func(t *testing.T) {
		// A hand edit the engine has not adopted: only the disk holds it.
		read := orig
		orig = manifestDoc(templateRow("edited"))
		writeManifestFile(t, e, orig)
		err := e.ReplaceManifest(manifestDoc(templateRow("x")), digestOf(read))
		stale, ok := errors.AsType[*StaleManifestError](err)
		if !ok || !errors.Is(err, ErrManifestStale) {
			t.Fatalf("ReplaceManifest = %v, want a *StaleManifestError matching ErrManifestStale", err)
		}
		if !bytes.Equal(stale.Current, orig) {
			t.Errorf("Current = %q, want the bytes on disk %q", stale.Current, orig)
		}
		if err.Error() != ErrManifestStale.Error() {
			t.Errorf("error = %q, want fixed text that quotes nothing of the file", err)
		}
	})
	for name, doc := range map[string]string{
		"truncated":     `{"version":2,"tools":{`,
		"wrong version": `{"version":1,"tools":{}}`,
		"invalid name":  `{"version":2,"tools":{"..":{}}}`,
	} {
		t.Run(name, func(t *testing.T) {
			if err := e.ReplaceManifest([]byte(doc), nil); !errors.Is(err, ErrManifestInvalid) {
				t.Errorf("ReplaceManifest(%s) = %v, want ErrManifestInvalid", doc, err)
			}
		})
	}
	if got := readManifestFile(t, e); !bytes.Equal(got, orig) {
		t.Errorf("tools.json = %q after refusals, want it unchanged %q", got, orig)
	}
	if got := jobsOf(e, JobKindReconcile); got != 0 {
		t.Errorf("reconcile jobs = %d after refusals, want 0", got)
	}
}

func TestSyncManifest_IgnoresTheEnginesOwnWrites(t *testing.T) {
	e := newTestEngine(t, nil)
	addTemplate(t, e, "x")
	changed, err := e.SyncManifest(readManifestFile(t, e), SeenValid)
	if changed || err != nil {
		t.Errorf("SyncManifest(the engine's own write) = %v, %v; want false, nil", changed, err)
	}
	if got := jobsOf(e, JobKindReconcile); got != 0 {
		t.Errorf("reconcile jobs = %d, want 0", got)
	}
}

func TestSyncManifest_ConvergesOnAnEditFoldedIntoAnEngineWrite(t *testing.T) {
	e := newTestEngine(t, nil)
	addTemplate(t, e, "x")
	writeManifestFile(t, e, manifestDoc(templateRow("x")+","+templateRow("hand")))
	desc := "patched"
	if _, err := e.Patch("x", PatchRequest{Description: &desc}); err != nil {
		t.Fatalf("Setup: Patch = %v", err)
	}
	settleJobs(t, e)
	written := readManifestFile(t, e)
	if !bytes.Contains(written, []byte(`"hand"`)) {
		t.Fatalf("Setup: the engine write dropped the hand edit: %q", written)
	}
	before := jobsOf(e, JobKindReconcile)

	changed, err := e.SyncManifest(written, SeenValid)
	if !changed || err != nil {
		t.Errorf("SyncManifest(an engine write over a hand edit) = %v, %v; want true, nil", changed, err)
	}
	if got := jobsOf(e, JobKindReconcile); got != before+1 {
		t.Errorf("reconcile jobs = %d, want %d", got, before+1)
	}
	settleJobs(t, e)
	if changed, err := e.SyncManifest(written, SeenValid); changed || err != nil {
		t.Errorf("a second SyncManifest = %v, %v; want false, nil", changed, err)
	}
}

func TestParseManifest_ErrorsMatchErrManifestInvalid(t *testing.T) {
	for name, tc := range map[string]struct{ doc, text string }{
		"bad json":    {`{"version":2,"tools":{`, "parse: malformed at byte 22 in tools"},
		"bad version": {`{"version":1,"tools":{}}`, "unsupported manifest schema version, want 2"},
		"bad name":    {`{"version":2,"tools":{"..":{}}}`, "invalid tool name: a key must be one path segment of 1 to 80 ASCII letters, digits or '.', '-', '_', '+', '@', and not '.' or '..' (keep an npm scope in the source, as in npm:@scope/name)"},
		"scoped name": {`{"version":2,"tools":{"@scope/name":{"source":"npm:@scope/name"}}}`, "invalid tool name: a key must be one path segment of 1 to 80 ASCII letters, digits or '.', '-', '_', '+', '@', and not '.' or '..' (keep an npm scope in the source, as in npm:@scope/name)"},
	} {
		t.Run(name, func(t *testing.T) {
			_, err := ParseManifest([]byte(tc.doc))
			if !errors.Is(err, ErrManifestInvalid) {
				t.Errorf("ParseManifest(%s) = %v, want ErrManifestInvalid", tc.doc, err)
			}
			if err == nil || err.Error() != tc.text {
				t.Errorf("ParseManifest(%s).Error() = %v, want %q", tc.doc, err, tc.text)
			}
			dir := t.TempDir()
			if err := os.WriteFile(filepath.Join(dir, "tools.json"), []byte(tc.doc), 0o644); err != nil {
				t.Fatal(err)
			}
			e, err := New(&Config{ConfigDir: dir, ToolsDir: filepath.Join(dir, "tools")})
			if err != nil {
				t.Fatalf("New over %s = %v, want an engine that waits", tc.doc, err)
			}
			defer shutdownForTest(t, e)
			if err := e.ManifestProblem(); !errors.Is(err, ErrManifestInvalid) {
				t.Errorf("ManifestProblem over %s = %v, want ErrManifestInvalid", tc.doc, err)
			}
		})
	}
}

func TestSyncManifest_AnAdoptedAbsenceIsReplacedByTheSeed(t *testing.T) {
	seed := &Manifest{Version: ManifestVersion, Comment: []string{"seeded"}, Tools: map[string]Tool{"gopls": {Disabled: true}}}
	e := newTestEngineClient(t, nil, http.DefaultClient, seed)
	addManual(t, e, "extra", nil)
	want := readManifestFile(t, newTestEngineClient(t, nil, http.DefaultClient, seed))
	removeManifestFile(t, e)
	before := jobsOf(e, JobKindReconcile)

	t.Run("absent", func(t *testing.T) {
		changed, err := e.SyncManifest(nil, SeenAbsent)
		if !changed || err != nil {
			t.Fatalf("SyncManifest(nil, SeenAbsent) = %v, %v; want true, nil", changed, err)
		}
		if got := readManifestFile(t, e); !bytes.Equal(got, want) {
			t.Errorf("tools.json = %q, want the seed as New writes it %q", got, want)
		}
		if got := jobsOf(e, JobKindReconcile); got != before+1 {
			t.Errorf("reconcile jobs = %d, want %d", got, before+1)
		}
		settleJobs(t, e)
		if _, ok := mustState(t, e.store).Tools["extra"]; ok {
			t.Error("the reconcile kept the row the seed does not list")
		}
		if changed, err := e.SyncManifest(want, SeenValid); changed || err != nil {
			t.Errorf("SyncManifest(the seeded bytes) = %v, %v; want false, nil", changed, err)
		}
	})
	t.Run("moved on", func(t *testing.T) {
		before := jobsOf(e, JobKindReconcile)
		if changed, err := e.SyncManifest(nil, SeenAbsent); changed || err != nil {
			t.Errorf("SyncManifest(nil, SeenAbsent) over a valid file = %v, %v; want false, nil", changed, err)
		}
		writeManifestFile(t, e, manifestDoc(templateRow("other")))
		if changed, err := e.SyncManifest(want, SeenValid); changed || err != nil {
			t.Errorf("SyncManifest(old bytes) over other bytes = %v, %v; want false, nil", changed, err)
		}
		if got := jobsOf(e, JobKindReconcile); got != before {
			t.Errorf("reconcile jobs = %d, want %d", got, before)
		}
	})
	t.Run("directory", func(t *testing.T) {
		removeManifestFile(t, e)
		if err := os.Mkdir(e.store.manifestPath, 0o755); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = os.Remove(e.store.manifestPath) })
		if changed, err := e.SyncManifest(nil, SeenAbsent); changed || err != nil {
			t.Errorf("SyncManifest(nil, SeenAbsent) over a directory = %v, %v; want false, nil", changed, err)
		}
		if changed, err := e.SyncManifest([]byte{}, SeenUnreadable); changed || err != nil {
			t.Errorf("SyncManifest(empty, SeenUnreadable) over a directory = %v, %v; want false, nil", changed, err)
		}
		changed, err := e.SyncManifest(nil, SeenUnreadable)
		if changed || !errors.Is(err, filesafe.ErrNotRegular) {
			t.Errorf("SyncManifest(nil, SeenUnreadable) over a directory = %v, %v; want false, ErrNotRegular", changed, err)
		}
	})
	t.Run("empty file", func(t *testing.T) {
		writeManifestFile(t, e, []byte{})
		if changed, err := e.SyncManifest(nil, SeenUnreadable); changed || err != nil {
			t.Errorf("SyncManifest(nil, SeenUnreadable) over an empty file = %v, %v; want false, nil", changed, err)
		}
		_, err := e.SyncManifest([]byte{}, SeenUnreadable)
		if !errors.Is(err, ErrManifestInvalid) {
			t.Errorf("SyncManifest(empty, SeenUnreadable) over an empty file = %v, want ErrManifestInvalid", err)
		}
	})
}

// TestInitFiles_AdoptsAValidFile pins that the manifest valid at start is the
// applied one: an absence after it answers its rows, not the seed, and the
// same bytes coming back are no change.
func TestInitFiles_AdoptsAValidFile(t *testing.T) {
	dir := t.TempDir()
	seed := &Manifest{Version: ManifestVersion, Tools: map[string]Tool{"seedtool": {Disabled: true}}}
	body := manifestDoc(templateRow("hand"))
	st := newStore(dir, seed, slog.Default())
	if err := os.WriteFile(st.manifestPath, body, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := st.initFiles(); err != nil {
		t.Fatalf("initFiles = %v", err)
	}
	if err := os.Remove(st.manifestPath); err != nil {
		t.Fatal(err)
	}
	m, err := st.LoadManifest()
	if err != nil {
		t.Fatalf("LoadManifest = %v", err)
	}
	if got := sortedToolNames(m); got != "hand" {
		t.Errorf("LoadManifest over an absence after adopting a valid file = %s, want hand", got)
	}
	if _, err := os.Stat(st.manifestPath); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("LoadManifest wrote tools.json: %v", err)
	}
	if err := os.WriteFile(st.manifestPath, body, 0o600); err != nil {
		t.Fatal(err)
	}
	if changed, err := st.sync(body, SeenValid); changed || err != nil {
		t.Errorf("sync of the adopted bytes = %v, %v; want false, nil", changed, err)
	}
}

func TestMutateManifest_AHeldAbsenceStartsFromTheAppliedManifest(t *testing.T) {
	seed := &Manifest{Version: ManifestVersion, Tools: map[string]Tool{"gopls": {Disabled: true}}}

	t.Run("held absence", func(t *testing.T) {
		e := newTestEngineClient(t, nil, http.DefaultClient, seed)
		if err := e.store.MutateManifest(func(m *Manifest) error {
			m.Tools = map[string]Tool{"a": {Source: SourceManual, Disabled: true}, "b": {Source: SourceManual, Disabled: true}}
			return nil
		}); err != nil {
			t.Fatalf("Setup: %v", err)
		}
		removeManifestFile(t, e)
		m, err := e.store.LoadManifest()
		if err != nil {
			t.Fatalf("LoadManifest = %v", err)
		}
		if got := sortedToolNames(m); got != "a,b" {
			t.Errorf("LoadManifest over a held absence = %s, want the applied rows a,b", got)
		}
		if _, err := os.Stat(e.store.manifestPath); !errors.Is(err, os.ErrNotExist) {
			t.Errorf("LoadManifest wrote tools.json: %v", err)
		}
		addTemplate(t, e, "c")
		got, err := ParseManifest(readManifestFile(t, e))
		if err != nil {
			t.Fatal(err)
		}
		if names := sortedToolNames(got); names != "a,b,c" {
			t.Errorf("Add over a held absence wrote %s, want a,b,c", names)
		}
	})
	t.Run("absence whose seed write failed", func(t *testing.T) {
		e := newTestEngineClient(t, nil, http.DefaultClient, seed)
		addTemplate(t, e, "a")
		removeManifestFile(t, e)
		errDisk := errors.New("disk full")
		write := publishFile
		publishFile = func(ctx context.Context, path string, data []byte, opts ...filesafe.WriteOption) (filesafe.Result, error) {
			if path == e.store.manifestPath {
				return filesafe.Result{}, errDisk
			}
			return write(ctx, path, data, opts...)
		}
		t.Cleanup(func() { publishFile = write })
		changed, err := e.SyncManifest(nil, SeenAbsent)
		if changed || !errors.Is(err, errDisk) || errors.Is(err, ErrManifestInvalid) {
			t.Errorf("SyncManifest over a failed seed write = %v, %v; want false and the write error", changed, err)
		}
		m, err := e.store.LoadManifest()
		if err != nil {
			t.Fatalf("LoadManifest = %v", err)
		}
		if got := sortedToolNames(m); got != "a,gopls" {
			t.Errorf("LoadManifest after a failed seed write = %s, want the applied a,gopls", got)
		}
		publishFile = write
		if changed, err := e.SyncManifest(nil, SeenAbsent); !changed || err != nil {
			t.Errorf("SyncManifest with the write working = %v, %v; want true, nil", changed, err)
		}
		got, err := ParseManifest(readManifestFile(t, e))
		if err != nil || sortedToolNames(got) != "gopls" {
			t.Errorf("tools.json after the retried seed write = %v, %v; want the seed gopls", got, err)
		}
	})
	t.Run("adopted absence, nil seed", func(t *testing.T) {
		e := newTestEngine(t, nil)
		addTemplate(t, e, "a")
		removeManifestFile(t, e)
		if _, err := e.SyncManifest(nil, SeenAbsent); err != nil {
			t.Fatalf("SyncManifest = %v", err)
		}
		m, err := e.store.LoadManifest()
		if err != nil || len(m.Tools) != 0 {
			t.Errorf("LoadManifest after an adopted absence with a nil seed = %v, %v; want an empty manifest", m, err)
		}
	})
	t.Run("absence after an adopted unparseable file", func(t *testing.T) {
		e := newTestEngineClient(t, nil, http.DefaultClient, seed)
		addTemplate(t, e, "a")
		bad := []byte(`{"version":`)
		writeManifestFile(t, e, bad)
		if _, err := e.SyncManifest(bad, SeenUnreadable); !errors.Is(err, ErrManifestInvalid) {
			t.Fatalf("Setup: SyncManifest(unparseable) = %v, want ErrManifestInvalid", err)
		}
		removeManifestFile(t, e)
		if m, err := e.store.LoadManifest(); !errors.Is(err, ErrManifestInvalid) {
			t.Errorf("LoadManifest = %v, %v; want ErrManifestInvalid", m, err)
		}
		_, err := e.Add(t.Context(), &AddRequest{Name: "c", Source: SourceManual, Install: "true", Disabled: true})
		if !errors.Is(err, ErrManifestInvalid) {
			t.Errorf("Add = %v, want ErrManifestInvalid", err)
		}
		if _, err := os.Stat(e.store.manifestPath); !errors.Is(err, os.ErrNotExist) {
			t.Errorf("tools.json exists after the refusals: %v", err)
		}
	})
}

func sortedToolNames(m *Manifest) string {
	names := make([]string, 0, len(m.Tools))
	for n := range m.Tools {
		names = append(names, n)
	}
	slices.Sort(names)
	return strings.Join(names, ",")
}

// TestReadManifest_AnOversizeFileIsRefusedUnread pins the read bound: a
// tools.json past maxStoreFileBytes is refused as too large, never parsed.
func TestReadManifest_AnOversizeFileIsRefusedUnread(t *testing.T) {
	dir := t.TempDir()
	doc := append(manifestDoc(templateRow("x")), bytes.Repeat([]byte(" "), maxStoreFileBytes)...)
	if err := os.WriteFile(filepath.Join(dir, "tools.json"), doc, 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := newStore(dir, nil, slog.Default()).LoadManifest(); !errors.Is(err, filesafe.ErrFileTooLarge) || !errors.Is(err, ErrManifestInvalid) {
		t.Errorf("LoadManifest of a %d-byte tools.json = %v, want ErrFileTooLarge and ErrManifestInvalid", len(doc), err)
	}
}

// TestSyncManifest_RefusesAnOversizeFileTheCallerRead pins that a caller
// which read a tools.json past the store's bound whole, and passes it as
// unreadable, gets the refusal rather than a stale-read no-op.
func TestSyncManifest_RefusesAnOversizeFileTheCallerRead(t *testing.T) {
	e := newTestEngine(t, nil)
	doc := append(manifestDoc(templateRow("x")), bytes.Repeat([]byte(" "), maxStoreFileBytes)...)
	writeManifestFile(t, e, doc)
	if _, err := e.SyncManifest(doc, SeenUnreadable); !errors.Is(err, ErrManifestInvalid) {
		t.Errorf("SyncManifest(the %d-byte file, SeenUnreadable) = %v, want ErrManifestInvalid", len(doc), err)
	}
	if _, err := e.SyncManifest(doc[:maxStoreFileBytes], SeenUnreadable); err != nil {
		t.Errorf("SyncManifest(a shorter read than the file) = %v, want the stale-read nil", err)
	}
	err := e.ReplaceManifest(manifestDoc(templateRow("y")), digestOf(doc))
	if !errors.Is(err, ErrManifestInvalid) || storefault.Is(err) {
		t.Errorf("ReplaceManifest with a digest over the oversize file = %v, want ErrManifestInvalid, not a store fault", err)
	}
}

func TestReadManifest_AFIFOIsRefusedWithoutBlocking(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "tools.json")
	if err := syscall.Mkfifo(path, 0o644); err != nil {
		t.Fatalf("Setup: mkfifo: %v", err)
	}
	t.Cleanup(func() {
		// Releases a reader still blocked in open or read.
		if f, err := os.OpenFile(path, os.O_WRONLY|syscall.O_NONBLOCK, 0); err == nil {
			_ = f.Close()
		}
	})
	st := newStore(dir, nil, slog.Default())
	done := make(chan error, 1)
	go func() {
		_, err := st.LoadManifest()
		done <- err
	}()
	select {
	case err := <-done:
		if !errors.Is(err, filesafe.ErrNotRegular) || errors.Is(err, ErrManifestInvalid) {
			t.Errorf("LoadManifest over a FIFO = %v, want ErrNotRegular and not ErrManifestInvalid", err)
		}
	case <-time.After(time.Second):
		t.Fatal("LoadManifest over a FIFO has not returned after 1s")
	}

	t.Run("symlink to a regular file", func(t *testing.T) {
		dir := t.TempDir()
		target := filepath.Join(dir, "real.json")
		if err := os.WriteFile(target, manifestDoc(templateRow("x")), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(target, filepath.Join(dir, "tools.json")); err != nil {
			t.Fatal(err)
		}
		m, err := newStore(dir, nil, slog.Default()).LoadManifest()
		if err != nil || sortedToolNames(m) != "x" {
			t.Errorf("LoadManifest through a symlink = %v, %v; want the row x", m, err)
		}
	})
}

func TestReplaceManifest_AFileItCannotReadRefusesASaveWithADigest(t *testing.T) {
	e := newTestEngine(t, nil)
	orig := readManifestFile(t, e)
	e.store.mu.Lock()
	e.store.open = func(path string) (*os.File, error) {
		return nil, &fs.PathError{Op: "open", Path: path, Err: syscall.EIO}
	}
	e.store.mu.Unlock()
	t.Cleanup(func() {
		e.store.mu.Lock()
		e.store.open = nil
		e.store.mu.Unlock()
	})

	err := e.ReplaceManifest(manifestDoc(templateRow("x")), digestOf(orig))
	if !errors.Is(err, syscall.EIO) {
		t.Errorf("ReplaceManifest = %v, want the read's EIO", err)
	}
	if got := readManifestFile(t, e); !bytes.Equal(got, orig) {
		t.Errorf("tools.json = %q after the refusal, want it unchanged %q", got, orig)
	}
	doc := manifestDoc(templateRow("x"))
	if err := e.ReplaceManifest(doc, nil); err != nil {
		t.Errorf("ReplaceManifest with no digest = %v, want the write", err)
	}
	if got := readManifestFile(t, e); !bytes.Equal(got, doc) {
		t.Errorf("tools.json = %q, want the unchecked write %q", got, doc)
	}
}

// TestManifestStoreErrorsNameNoHostPath: a returned store error names
// tools.json by base name, as the state store's do, since its text reaches
// job records and the engine's log lines, and errors.As reaches no path
// error under it.
func TestManifestStoreErrorsNameNoHostPath(t *testing.T) {
	readOnly := func(path string) (*os.File, error) { return os.OpenFile(path, os.O_RDONLY|syscall.O_NONBLOCK, 0) }
	for name, setup := range map[string]func(t *testing.T, st *store){
		"open error": func(_ *testing.T, st *store) {
			st.open = func(path string) (*os.File, error) {
				return nil, &fs.PathError{Op: "open", Path: path, Err: syscall.EACCES}
			}
		},
		"system call error": func(_ *testing.T, st *store) {
			st.open = func(string) (*os.File, error) {
				return nil, &os.SyscallError{Syscall: "openat2", Err: syscall.EIO}
			}
		},
		"stat error": func(_ *testing.T, st *store) {
			st.open = func(path string) (*os.File, error) {
				f, err := readOnly(path)
				if err == nil {
					_ = f.Close()
				}
				return f, err
			}
		},
		"read error": func(_ *testing.T, st *store) {
			st.open = func(path string) (*os.File, error) { return os.OpenFile(path, os.O_WRONLY, 0) }
		},
		"directory": func(t *testing.T, st *store) {
			if err := errors.Join(os.Remove(st.manifestPath), os.Mkdir(st.manifestPath, 0o755)); err != nil {
				t.Fatalf("Setup: %v", err)
			}
		},
		"socket": func(t *testing.T, st *store) {
			if err := errors.Join(os.Remove(st.manifestPath), syscall.Mknod(st.manifestPath, syscall.S_IFSOCK|0o644, 0)); err != nil {
				t.Fatalf("Setup: %v", err)
			}
		},
		"invalid": func(t *testing.T, st *store) {
			if err := os.WriteFile(st.manifestPath, []byte("{"), 0o600); err != nil {
				t.Fatalf("Setup: %v", err)
			}
		},
		"past the read bound": func(t *testing.T, st *store) {
			if err := os.Truncate(st.manifestPath, maxStoreFileBytes+1); err != nil {
				t.Fatalf("Setup: %v", err)
			}
		},
	} {
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			if err := os.WriteFile(filepath.Join(dir, manifestFile), manifestDoc(""), 0o600); err != nil {
				t.Fatalf("Setup: %v", err)
			}
			st := newStore(dir, nil, slog.Default())
			setup(t, st)
			err := st.initFiles()
			if err == nil || strings.Contains(err.Error(), dir) || !strings.Contains(err.Error(), manifestFile) {
				t.Errorf("initFiles() = %v, want an error naming %s and no host path", err, manifestFile)
			}
			if _, ok := errors.AsType[*fs.PathError](err); ok {
				t.Errorf("errors.As reaches an *fs.PathError in initFiles() = %v", err)
			}
			if _, ok := errors.AsType[*os.SyscallError](err); ok {
				t.Errorf("errors.As reaches an *os.SyscallError in initFiles() = %v", err)
			}
			if name == "system call error" && !errors.Is(err, syscall.EIO) {
				t.Errorf("initFiles() = %v, want the system call's EIO", err)
			}
			if err := st.MutateManifest(func(*Manifest) error { return nil }); err == nil || strings.Contains(err.Error(), dir) || !strings.Contains(err.Error(), manifestFile) {
				t.Errorf("MutateManifest() = %v, want an error naming %s and no host path", err, manifestFile)
			}
		})
	}
}

func TestReplaceManifest_NothingToLoseIsNeverStale(t *testing.T) {
	for name, plant := range map[string]func(path string) error{
		"absent":    os.Remove,
		"directory": func(path string) error { return errors.Join(os.Remove(path), os.Mkdir(path, 0o755)) },
		"FIFO":      func(path string) error { return errors.Join(os.Remove(path), syscall.Mkfifo(path, 0o644)) },
		"socket": func(path string) error {
			return errors.Join(os.Remove(path), syscall.Mknod(path, syscall.S_IFSOCK|0o644, 0))
		},
	} {
		t.Run(name, func(t *testing.T) {
			e := newTestEngine(t, nil)
			if err := plant(e.store.manifestPath); err != nil {
				t.Fatalf("Setup: %v", err)
			}
			err := e.ReplaceManifest(manifestDoc(templateRow("x")), digestOf([]byte("what the caller read")))
			if errors.Is(err, ErrManifestStale) {
				t.Errorf("ReplaceManifest = %v, want no stale refusal without a file", err)
			}
			if name == "absent" && err != nil {
				t.Errorf("ReplaceManifest over an absent tools.json = %v, want the write", err)
			}
		})
	}
}

func TestReplaceManifest_RefusesDroppingAnEssentialRow(t *testing.T) {
	cat := &Catalog{Entries: map[string]CatalogEntry{"node": {Name: "node", Source: SourceManual, Essential: true}}}
	e := newTestEngine(t, cat)
	writeManifestFile(t, e, manifestDoc(templateRow("node")+","+templateRow("x")))
	orig := readManifestFile(t, e)

	err := e.ReplaceManifest(manifestDoc(templateRow("x")), nil)
	if !errors.Is(err, ErrEssential) || !strings.Contains(err.Error(), "node") {
		t.Errorf("ReplaceManifest without node = %v, want ErrEssential naming node", err)
	}
	if got := readManifestFile(t, e); !bytes.Equal(got, orig) {
		t.Errorf("tools.json = %q after the refusal, want it unchanged", got)
	}
	if got := jobsOf(e, JobKindReconcile); got != 0 {
		t.Errorf("reconcile jobs = %d after the refusal, want 0", got)
	}
	disabled := manifestDoc(templateRow("node"))
	if err := e.ReplaceManifest(disabled, nil); err != nil {
		t.Errorf("ReplaceManifest with node disabled = %v, want it written", err)
	}
	if err := WriteManifest(t.TempDir(), manifestDoc(templateRow("x"))); err != nil {
		t.Errorf("WriteManifest without node = %v, want it written (no catalog)", err)
	}
}

func TestWriteManifest_ValidatesAndWritesVerbatim(t *testing.T) {
	dir := t.TempDir()
	doc := []byte(utf8BOM + string(manifestDoc(templateRow("x"))))
	if err := WriteManifest(dir, doc); err != nil {
		t.Fatalf("WriteManifest = %v", err)
	}
	got, err := os.ReadFile(filepath.Join(dir, "tools.json"))
	if err != nil || !bytes.Equal(got, doc) {
		t.Errorf("tools.json = %q, %v; want the bytes verbatim", got, err)
	}
	if info, err := os.Stat(filepath.Join(dir, "tools.json")); err != nil || info.Mode().Perm() != 0o600 {
		t.Errorf("tools.json mode = %v, %v; want 0600", info, err)
	}
	if err := WriteManifest(dir, []byte(`{"version":1}`)); !errors.Is(err, ErrManifestInvalid) {
		t.Errorf("WriteManifest(wrong version) = %v, want ErrManifestInvalid", err)
	}
	if err := WriteManifest(dir, []byte(`{"version":2,"tool":{}}`)); !errors.Is(err, ErrManifestInvalid) {
		t.Errorf("WriteManifest(unknown member) = %v, want ErrManifestInvalid", err)
	}
	if got2, _ := os.ReadFile(filepath.Join(dir, "tools.json")); !bytes.Equal(got2, doc) {
		t.Errorf("a refused WriteManifest changed tools.json to %q", got2)
	}
}

// Who deletes tools.json asks for the seed. A folder that went away is no such wish: a
// disk can come back, and the tools that a person added would be gone.
func TestSyncManifest_AFolderThatWentAwayIsNoWishForTheSeed(t *testing.T) {
	for name, tc := range map[string]struct {
		goes  func(config string) error
		stays bool
		saves bool // a job writes down its result before the app looks
	}{
		"the folder is deleted":        {os.RemoveAll, true, false},
		"while a job runs":             {os.RemoveAll, true, true},
		"its disk goes away, so empty": {func(d string) error { return errors.Join(os.RemoveAll(d), os.Mkdir(d, 0o700)) }, true, false},
		"the file alone is deleted":    {func(d string) error { return os.Remove(filepath.Join(d, manifestFile)) }, false, true},
	} {
		t.Run(name, func(t *testing.T) {
			root := t.TempDir()
			config := filepath.Join(root, "config")
			var log lockedBuffer
			e, err := New(&Config{ConfigDir: config, ToolsDir: filepath.Join(root, "tools"), Logger: slog.New(slog.NewTextHandler(&log, nil))})
			if err != nil {
				t.Fatal(err)
			}
			defer shutdownForTest(t, e)
			addManual(t, e, "mine", nil)
			kept := filepath.Join(root, "kept")
			if err := os.CopyFS(kept, os.DirFS(config)); err != nil {
				t.Fatal(err)
			}
			if err := tc.goes(config); err != nil {
				t.Fatal(err)
			}
			if tc.saves {
				if err := e.store.MutateState(func(*State) {}); err != nil {
					t.Fatal(err)
				}
			}
			if changed, err := e.SyncManifest(nil, SeenAbsent); changed == tc.stays || err != nil {
				t.Errorf("SyncManifest = %v, %v, want changed %v", changed, err, !tc.stays)
			}
			if told := strings.Contains(log.String(), "gone with all else in its folder"); told != (tc.stays && !tc.saves) {
				t.Errorf("the log tells of a folder that went away: %v", told)
			}
			reconcileJob(t, e)
			inv, err := e.Inventory()
			if err != nil || (len(inv.Tools) == 1 && inv.Tools[0].Installed) != tc.stays {
				t.Errorf("Inventory = %+v, %v, want the tool there: %v", inv, err, tc.stays)
			}
			if !tc.stays {
				return
			}
			// The disk is back, and what was on it counts as before.
			if err := errors.Join(os.RemoveAll(config), os.Rename(kept, config)); err != nil {
				t.Fatal(err)
			}
			addManual(t, e, "next", nil)
			b, err := os.ReadFile(filepath.Join(config, manifestFile))
			if m, perr := ParseManifest(b); err != nil || perr != nil || len(m.Tools) != 2 {
				t.Errorf("tools.json after the next change = %s, %v, %v, want both tools", b, err, perr)
			}
		})
	}
}
