package toolbelt

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/cplieger/go/core/filesafe"
)

// anotherServer holds file until release is called, as a server that works does.
func anotherServer(t *testing.T, file string) (release func()) {
	t.Helper()
	lease, err := filesafe.TryLease(file)
	if err != nil {
		t.Fatal(err)
	}
	return sync.OnceFunc(func() { _ = lease.Close() })
}

func manualTool(name string) Tool {
	return Tool{Source: SourceManual, Install: "printf '#!/bin/sh\\n' > \"$BIN/" + name + "\" && chmod +x \"$BIN/" + name + "\"", Version: "1"}
}

// newServer starts an engine as a server on dir does, with a list of one tool that
// needs no network.
func newServer(t *testing.T, dir string, log *slog.Logger) *Engine {
	t.Helper()
	e, err := New(&Config{
		ConfigDir: dir, ToolsDir: filepath.Join(dir, "tools"), Logger: log,
		Seed: &Manifest{Tools: map[string]Tool{"mine": manualTool("mine")}},
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { shutdownForTest(t, e) })
	return e
}

func waitForOutput(t *testing.T, e *Engine, want string) {
	t.Helper()
	for end := time.Now().Add(10 * time.Second); time.Now().Before(end); time.Sleep(5 * time.Millisecond) {
		if active, _, _ := e.Jobs(); active != nil && slices.ContainsFunc(active.OutputTail, func(l string) bool { return strings.Contains(l, want) }) {
			return
		}
	}
	t.Fatalf("no output with %q", want)
}

func TestTwoServers_AJobWaitsForTheOther(t *testing.T) {
	dir := t.TempDir()
	e := newServer(t, dir, slog.New(slog.DiscardHandler))
	release := anotherServer(t, filepath.Join(dir, "tools", workLockFile))
	defer release()
	j, err := e.Install("mine")
	if err != nil {
		t.Fatal(err)
	}
	waitForOutput(t, e, "another server works in this tools folder")
	if _, err := os.Stat(filepath.Join(dir, "tools", "bin", "mine")); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("the tool while another server works: %v, want it not installed", err)
	}
	// A save does not wait for a job.
	if err := e.store.setToolStatus("other", func(s *ToolStatus) { s.LastError = "noted" }); err != nil {
		t.Errorf("a save while another server works = %v", err)
	}
	release()
	if v := waitJob(t, e, j.ID); v.State != JobDone {
		t.Errorf("job = %s %q, want done", v.State, v.Error)
	}
}

func TestTwoServers_AJobThatWaitsCanBeStopped(t *testing.T) {
	dir := t.TempDir()
	e := newServer(t, dir, slog.New(slog.DiscardHandler))
	defer anotherServer(t, filepath.Join(dir, "tools", workLockFile))()
	j, err := e.Install("mine")
	if err != nil {
		t.Fatal(err)
	}
	waitForOutput(t, e, "another server works in this tools folder")
	e.CancelJob(j.ID)
	if v := waitJob(t, e, j.ID); v.State != JobCancelled || v.CancelCause != CancelCaller {
		t.Errorf("job = %s, %v, want cancelled by the caller", v.State, v.CancelCause)
	}
}

// An app waits for this job before it opens, so another server's long one must not
// hold it up.
func TestTwoServers_AStartWithNothingToDoWaitsForNobody(t *testing.T) {
	dir := t.TempDir()
	first := newServer(t, dir, slog.New(slog.DiscardHandler))
	j, _, err := first.Reconcile(ReconcileMissing)
	if err != nil {
		t.Fatal(err)
	}
	if v := waitJob(t, first, j.ID); v.State != JobDone {
		t.Fatalf("first server's job = %s %q", v.State, v.Error)
	}
	defer anotherServer(t, filepath.Join(dir, "tools", workLockFile))()
	second := newServer(t, dir, slog.New(slog.DiscardHandler))
	j, _, err = second.Reconcile(ReconcileMissing)
	if err != nil {
		t.Fatal(err)
	}
	if v := waitJob(t, second, j.ID); v.State != JobDone || !slices.Contains(v.OutputTail, "everything converged") {
		t.Errorf("second server's job = %s %q, output %q, want it done at once", v.State, v.Error, v.OutputTail)
	}
}

func TestTwoServers_AStartLeavesTheOthersDownload(t *testing.T) {
	dir := t.TempDir()
	download := filepath.Join(dir, "tools", downloadPrefix+"1")
	if err := os.MkdirAll(download, 0o700); err != nil {
		t.Fatal(err)
	}
	release := anotherServer(t, filepath.Join(dir, "tools", workLockFile))
	newServer(t, dir, slog.New(slog.DiscardHandler))
	if _, err := os.Stat(download); err != nil {
		t.Errorf("the other server's download after a start: %v, want it untouched", err)
	}
	release()
	newServer(t, dir, slog.New(slog.DiscardHandler))
	if _, err := os.Stat(download); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("a left-over download after a start: %v, want it deleted", err)
	}
}

func TestTwoServers_NoSaveIsLost(t *testing.T) {
	dir := t.TempDir()
	const each = 25
	var wg sync.WaitGroup
	for _, server := range []string{"a", "b"} {
		s := newStore(dir, nil, slog.New(slog.DiscardHandler))
		if err := s.initFiles(); err != nil {
			t.Fatal(err)
		}
		wg.Go(func() {
			for i := range each {
				name := fmt.Sprintf("%s%d", server, i)
				if err := s.MutateManifest(func(m *Manifest) error { m.Tools[name] = manualTool(name); return nil }); err != nil {
					t.Errorf("save of tools.json: %v", err)
				}
				if err := s.setToolStatus(name, func(st *ToolStatus) { st.InstalledVersion = "1" }); err != nil {
					t.Errorf("save of tools-state.json: %v", err)
				}
			}
		})
	}
	wg.Wait()
	s := newStore(dir, nil, slog.New(slog.DiscardHandler))
	m, merr := s.LoadManifest()
	st, serr := s.State()
	if err := errors.Join(merr, serr); err != nil {
		t.Fatal(err)
	}
	if len(m.Tools) != 2*each || len(st.Tools) != 2*each {
		t.Errorf("%d tools and %d states are saved, want %d of each", len(m.Tools), len(st.Tools), 2*each)
	}
}

func TestLockToSave_EndsBesideAServerThatHangs(t *testing.T) {
	usual := listLockWait
	listLockWait = 50 * time.Millisecond
	t.Cleanup(func() { listLockWait = usual })
	dir := t.TempDir()
	s := newStore(dir, nil, slog.New(slog.DiscardHandler))
	defer anotherServer(t, filepath.Join(dir, listLockFile))()
	for range 2 { // the second finds nothing held by the first
		if err := s.MutateManifest(func(*Manifest) error { return nil }); err == nil || !strings.Contains(err.Error(), "another server has been saving") {
			t.Errorf("save = %v, want it refused", err)
		}
	}
	if _, err := os.Stat(filepath.Join(dir, manifestFile)); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("tools.json: %v, want nothing written", err)
	}
}

func TestServerLock_AFolderWithoutLocksIsUsedWithOneWarning(t *testing.T) {
	dir := t.TempDir()
	if err := os.MkdirAll(filepath.Join(dir, "tools", workLockFile), 0o755); err != nil {
		t.Fatal(err)
	}
	var log lockedBuffer
	e := newServer(t, dir, slog.New(slog.NewTextHandler(&log, nil)))
	for range 2 {
		j, err := e.Install("mine")
		if err != nil {
			t.Fatal(err)
		}
		if v := waitJob(t, e, j.ID); v.State != JobDone {
			t.Errorf("job = %s %q, want done", v.State, v.Error)
		}
	}
	const want = "this file cannot be locked"
	if got := log.String(); strings.Count(got, want) != 1 || !strings.Contains(got, "file="+workLockFile) || strings.Contains(got, dir) {
		t.Errorf("log = %q, want one line with %q and no path", got, want)
	}
}

// An app's log handler may save the list itself.
func TestLockToSave_ItsWarningIsLoggedWithNoLockHeld(t *testing.T) {
	dir := t.TempDir()
	if err := os.Mkdir(filepath.Join(dir, listLockFile), 0o755); err != nil {
		t.Fatal(err)
	}
	var s *store
	warned := 0
	s = newStore(dir, nil, slog.New(onWarning(func() {
		warned++
		if err := s.setToolStatus("from-the-log", func(*ToolStatus) {}); err != nil {
			t.Errorf("a save from the log handler = %v", err)
		}
	})))
	done := make(chan error, 1)
	go func() { done <- s.initFiles() }()
	select {
	case err := <-done:
		if err != nil || warned != 1 {
			t.Errorf("initFiles = %v after %d warnings, want one", err, warned)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("the save waits for its own log line")
	}
}

type onWarning func()

func (onWarning) Enabled(_ context.Context, l slog.Level) bool { return l >= slog.LevelWarn }
func (f onWarning) Handle(context.Context, slog.Record) error  { f(); return nil }
func (f onWarning) WithAttrs([]slog.Attr) slog.Handler         { return f }
func (f onWarning) WithGroup(string) slog.Handler              { return f }

// A start with a list on disk waits for nobody, a save included.
func TestTwoServers_AStartDoesNotWaitForASave(t *testing.T) {
	dir := t.TempDir()
	shutdownForTest(t, newServer(t, dir, slog.New(slog.DiscardHandler)))
	defer anotherServer(t, filepath.Join(dir, listLockFile))()
	begun := time.Now()
	newServer(t, dir, slog.New(slog.DiscardHandler))
	if took := time.Since(begun); took > listLockWait/2 {
		t.Errorf("New took %v beside a save", took)
	}
}

// Another server enables a tool while the job that removes it still waits here. That
// server found it in place, so nobody else would install it.
func TestTwoServers_ARemovalThatComesLateIsMadeGood(t *testing.T) {
	dir := t.TempDir()
	e := newServer(t, dir, slog.New(slog.DiscardHandler))
	j, _, err := e.Reconcile(ReconcileMissing)
	if err != nil {
		t.Fatal(err)
	}
	waitJob(t, e, j.ID)
	release := anotherServer(t, filepath.Join(dir, "tools", workLockFile))
	if j, err = e.Patch("mine", PatchRequest{Disabled: new(true)}); err != nil {
		t.Fatal(err)
	}
	waitForOutput(t, e, "another server works in this tools folder")
	other := newStore(dir, nil, slog.New(slog.DiscardHandler))
	if err := other.MutateManifest(func(m *Manifest) error {
		row := m.Tools["mine"]
		row.Disabled = false
		m.Tools["mine"] = row
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	release()
	waitJob(t, e, j.ID)
	bin := filepath.Join(dir, "tools", "bin", "mine")
	for end := time.Now().Add(10 * time.Second); time.Now().Before(end); time.Sleep(5 * time.Millisecond) {
		if _, err := os.Stat(bin); err == nil {
			if active, _, _ := e.Jobs(); active == nil {
				return
			}
		}
	}
	t.Error("the tool that the list wants is not installed")
}

// Two servers that start together both find a tool missing from the list.
func TestEnsureJob_AnotherServerAddedItFirst(t *testing.T) {
	e := newServer(t, t.TempDir(), slog.New(slog.DiscardHandler))
	for name, row := range map[string]*Tool{"added": nil, "enabled": {Disabled: true}} {
		j, err := e.ensureJob(t.Context(), "mine", row)
		if err != nil {
			t.Errorf("%s by another server: ensureJob = %v, want a job", name, err)
			continue
		}
		if v := waitJob(t, e, j.ID); v.State != JobDone {
			t.Errorf("%s by another server: job = %s %q, want done", name, v.State, v.Error)
		}
	}
}
