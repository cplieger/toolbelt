package toolbelt

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"testing/iotest"
	"time"
	"unsafe"
)

// lineRecorder collects emitted lines and signals each one, for a test that
// reads a child's output while it still runs.
type lineRecorder struct {
	mu    sync.Mutex
	lines []string
	ch    chan string
}

func newLineRecorder() *lineRecorder { return &lineRecorder{ch: make(chan string, 64)} }

func (r *lineRecorder) emit(l string) {
	r.mu.Lock()
	r.lines = append(r.lines, l)
	r.mu.Unlock()
	select {
	case r.ch <- l:
	default:
	}
}

func (r *lineRecorder) all() []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]string(nil), r.lines...)
}

// next waits for the next emitted line.
func (r *lineRecorder) next(t *testing.T) string {
	t.Helper()
	select {
	case l := <-r.ch:
		return l
	case <-time.After(10 * time.Second):
		t.Fatal("no output line within 10s")
		return ""
	}
}

// pidsOf parses a line of space-separated pids.
func pidsOf(t *testing.T, line string) []int {
	t.Helper()
	var pids []int
	for f := range strings.FieldsSeq(line) {
		pid, err := strconv.Atoi(f)
		if err != nil {
			t.Fatalf("pid line %q: %v", line, err)
		}
		pids = append(pids, pid)
	}
	return pids
}

// procDead reports whether pid is gone or a zombie (testing-go.md).
func procDead(pid int) bool {
	b, err := os.ReadFile(filepath.Join("/proc", strconv.Itoa(pid), "stat"))
	if err != nil {
		return true
	}
	s := string(b)
	i := strings.LastIndexByte(s, ')')
	return i < 0 || strings.HasPrefix(strings.TrimSpace(s[i+1:]), "Z")
}

func assertDead(t *testing.T, pids ...int) {
	t.Helper()
	for _, pid := range pids {
		if !procDead(pid) {
			t.Errorf("pid %d still alive", pid)
			_ = syscall.Kill(pid, syscall.SIGKILL)
		}
	}
}

func shCmd(ctx context.Context, script string) *exec.Cmd {
	return exec.CommandContext(ctx, "sh", "-c", script)
}

func TestRunOwned_NormalExitEndsBackgroundedChild(t *testing.T) {
	t.Parallel()
	rec := newLineRecorder()
	sink := &lineSink{emit: rec.emit}
	cmd := shCmd(t.Context(), `sleep 600 >/dev/null 2>&1 & echo $!`)
	start := time.Now()
	if err := runOwned(t.Context(), cmd, procIO{stdout: sink, stderr: sink, grace: time.Second}); err != nil {
		t.Fatalf("runOwned: %v", err)
	}
	sink.Flush()
	if d := time.Since(start); d > 5*time.Second {
		t.Errorf("run took %v", d)
	}
	lines := rec.all()
	if len(lines) != 1 {
		t.Fatalf("lines = %q, want one pid", lines)
	}
	assertDead(t, pidsOf(t, lines[0])...)
}

func TestRunOwned_PipeHoldingGroupMemberEnded(t *testing.T) {
	t.Parallel()
	rec := newLineRecorder()
	sink := &lineSink{emit: rec.emit}
	cmd := shCmd(t.Context(), `sleep 600 & echo $!`)
	start := time.Now()
	if err := runOwned(t.Context(), cmd, procIO{stdout: sink, stderr: sink, grace: time.Second}); err != nil {
		t.Fatalf("runOwned: %v", err)
	}
	if d := time.Since(start); d > 5*time.Second {
		t.Errorf("run took %v with a group member holding the pipe", d)
	}
	lines := rec.all()
	if len(lines) != 1 {
		t.Fatalf("lines = %q, want one pid", lines)
	}
	assertDead(t, pidsOf(t, lines[0])...)
}

func TestRunOwned_CancelEndsGroupWithinGrace(t *testing.T) {
	t.Parallel()
	const grace = 3 * time.Second
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	rec := newLineRecorder()
	cmd := shCmd(ctx, `sleep 600 & echo $$ $!; sleep 600`)
	done := make(chan error, 1)
	go func() { done <- runOwned(ctx, cmd, procIO{stdout: &lineSink{emit: rec.emit}, grace: grace}) }()
	pids := pidsOf(t, rec.next(t))
	cancelled := time.Now()
	cancel()
	select {
	case err := <-done:
		if !errors.Is(err, context.Canceled) {
			t.Errorf("err = %v, want context.Canceled", err)
		}
	case <-time.After(grace + 5*time.Second):
		t.Fatal("run did not end after cancel")
	}
	// Both sleeps die on SIGTERM, so nothing waits for the grace.
	if d := time.Since(cancelled); d >= grace {
		t.Errorf("cancel took %v, want under the %v grace", d, grace)
	}
	assertDead(t, pids...)
}

func TestRunOwned_TermIgnoredKilledAfterGrace(t *testing.T) {
	t.Parallel()
	const grace = 300 * time.Millisecond
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	rec := newLineRecorder()
	cmd := shCmd(ctx, `trap '' TERM; sleep 600 & echo $$ $!; wait`)
	done := make(chan error, 1)
	go func() { done <- runOwned(ctx, cmd, procIO{stdout: &lineSink{emit: rec.emit}, grace: grace}) }()
	pids := pidsOf(t, rec.next(t))
	cancelled := time.Now()
	cancel()
	select {
	case err := <-done:
		if !errors.Is(err, context.Canceled) {
			t.Errorf("err = %v, want context.Canceled", err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("run did not end after cancel")
	}
	d := time.Since(cancelled)
	if d < grace {
		t.Errorf("ended after %v, before the %v grace: TERM was not ignored", d, grace)
	}
	if d > grace+outputDrain+2*time.Second {
		t.Errorf("ended after %v, want about the %v grace", d, grace)
	}
	assertDead(t, pids...)
}

// sessionHolder returns a script fragment that starts body in a new session
// holding the run's stdout and stderr, with LEADER set to the run's leader,
// and goes on only once that descendant has acknowledged its own session,
// so the leader's exit cannot beat the setsid. Cleanup kills it.
func sessionHolder(t *testing.T, body string) string {
	t.Helper()
	dir := t.TempDir()
	ack, holder := filepath.Join(dir, "ack"), filepath.Join(dir, "holder.sh")
	script := `set -- $(cat /proc/$$/stat); echo "$1 $6" >"$ACK.tmp"; mv "$ACK.tmp" "$ACK"` + "\n" + body + "\n"
	if err := os.WriteFile(holder, []byte(script), 0o644); err != nil {
		t.Fatalf("Setup: write holder: %v", err)
	}
	t.Cleanup(func() {
		b, err := os.ReadFile(ack)
		if err != nil {
			t.Errorf("holder never acknowledged its session: %v", err)
			return
		}
		ids := pidsOf(t, string(b))
		if len(ids) != 2 || ids[0] != ids[1] {
			t.Errorf("holder pid and session = %v, want a session it leads", ids)
		}
		_ = syscall.Kill(ids[0], syscall.SIGKILL)
	})
	return `ACK=` + ack + ` LEADER=$$ setsid sh ` + holder + ` &
		while [ ! -e ` + ack + ` ]; do sleep 0.01; done`
}

// heldSplitLine is a holder body that writes half a line to each stream,
// and the rest only after the drain deadline.
var heldSplitLine = `printf half; printf errhalf >&2; sleep ` + strconv.Itoa(int(2*outputDrain/time.Second)+1) +
	`; echo " rest"; echo " errrest" >&2; exec sleep 600`

// TestRunOwned_DrainCutsHeldPipes: a descendant in its own session holding
// both pipes is cut at one shared deadline, and the cut is never passed off
// as complete output.
func TestRunOwned_DrainCutsHeldPipes(t *testing.T) {
	t.Parallel()
	t.Run("streamed_note", func(t *testing.T) {
		t.Parallel()
		out, errOut := newLineRecorder(), newLineRecorder()
		outSink, errSink := &lineSink{emit: out.emit}, &lineSink{emit: errOut.emit}
		cmd := shCmd(t.Context(), sessionHolder(t, heldSplitLine))
		start := time.Now()
		err := runOwned(t.Context(), cmd, procIO{stdout: outSink, stderr: errSink, grace: time.Second})
		d := time.Since(start)
		outSink.Flush()
		errSink.Flush()
		if err != nil {
			t.Errorf("runOwned: %v, want a streamed cut accepted", err)
		}
		if d >= 2*outputDrain {
			t.Errorf("run took %v, want one shared %v deadline for both pipes", d, outputDrain)
		}
		if got, want := out.all(), []string{"half" + outputCutNote}; !slices.Equal(got, want) {
			t.Errorf("stdout lines = %q, want %q", got, want)
		}
		if got, want := errOut.all(), []string{"errhalf" + outputCutNote}; !slices.Equal(got, want) {
			t.Errorf("stderr lines = %q, want %q", got, want)
		}
	})
	t.Run("captured_stdout_fails", func(t *testing.T) {
		t.Parallel()
		stdout, stderr, err := runCaptured(t.Context(), shCmd(t.Context(), sessionHolder(t, heldSplitLine)), nil)
		if !errors.Is(err, errOutputCut) {
			t.Errorf("err = %v, want errOutputCut", err)
		}
		if stdout != "half" {
			t.Errorf("stdout = %q, want the part read before the cut", stdout)
		}
		if want := "errhalf" + outputCutNote; stderr != want {
			t.Errorf("stderr tail = %q, want %q", stderr, want)
		}
	})
}

// TestRunOwned_PipeWithoutDeadlineRefused: a pipe the drain could not bound
// is refused before anything spawns.
func TestRunOwned_PipeWithoutDeadlineRefused(t *testing.T) {
	prev := osPipe
	osPipe = func() (*os.File, *os.File, error) {
		var fds [2]int
		if err := syscall.Pipe2(fds[:], syscall.O_CLOEXEC); err != nil {
			return nil, nil, err
		}
		// Blocking descriptors are never registered with the poller.
		return os.NewFile(uintptr(fds[0]), "r"), os.NewFile(uintptr(fds[1]), "w"), nil
	}
	t.Cleanup(func() { osPipe = prev })
	marker := filepath.Join(t.TempDir(), "ran")
	cmd := exec.CommandContext(t.Context(), "touch", marker)
	if err := runOwned(t.Context(), cmd, procIO{stdout: &lineSink{}, grace: time.Second}); !errors.Is(err, os.ErrNoDeadline) {
		t.Errorf("err = %v, want os.ErrNoDeadline", err)
	}
	if cmd.Process != nil {
		t.Error("a process was started")
	}
	if _, err := os.Stat(marker); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("stat %s: %v, want not exist", marker, err)
	}
}

func TestCopyOut_ReadFailureReported(t *testing.T) {
	t.Parallel()
	errRead := errors.New("read failed")
	var got strings.Builder
	cut, err := copyOut(&got, io.MultiReader(strings.NewReader("part"), iotest.ErrReader(errRead)))
	if cut || !errors.Is(err, errRead) {
		t.Errorf("copyOut = cut %v, err %v; want an uncut read failure", cut, err)
	}
	if got.String() != "part" {
		t.Errorf("copied %q, want the bytes read before the failure", got.String())
	}
}

// TestRunOwned_CancelAfterLeaderExit: a cancel accepted while the run is
// still cleaning up after a successful leader is the run's result.
func TestRunOwned_CancelAfterLeaderExit(t *testing.T) {
	t.Run("during_group_grace", func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		prev := sysKill
		sysKill = func(pid int, sig syscall.Signal) error {
			if pid < 0 && sig == syscall.SIGTERM {
				cancel() // the leader has exited: endGroup only then sends TERM
			}
			return prev(pid, sig)
		}
		t.Cleanup(func() { sysKill = prev })
		ack := filepath.Join(t.TempDir(), "ack")
		cmd := shCmd(ctx, `sh -c 'trap "" TERM; : >`+ack+`; exec sleep 600' >/dev/null 2>&1 &
			while [ ! -e `+ack+` ]; do sleep 0.01; done`)
		err := runOwned(ctx, cmd, procIO{grace: 300 * time.Millisecond})
		if !errors.Is(err, context.Canceled) {
			t.Errorf("err = %v, want context.Canceled", err)
		}
	})
	t.Run("during_drain", func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		sink := &lineSink{emit: func(l string) {
			if l == "reaped" {
				cancel()
			}
		}}
		body := `while [ -e /proc/$LEADER ]; do sleep 0.01; done; echo reaped; exec sleep 600`
		err := runOwned(ctx, shCmd(ctx, sessionHolder(t, body)), procIO{stdout: sink, grace: time.Second})
		if !errors.Is(err, context.Canceled) {
			t.Errorf("err = %v, want context.Canceled", err)
		}
	})
}

// markerScript prints every MarkerEnv entry of the shell's real environment.
const markerScript = `tr '\0' '\n' </proc/$$/environ | grep '^TOOLBELT_JOB='`

func TestRunOwned_Marker(t *testing.T) {
	t.Setenv(MarkerEnv, "inherited")
	t.Run("job_scope_replaces_inherited", func(t *testing.T) {
		rec := newLineRecorder()
		ctx := withProcScope(t.Context(), procScope{nonce: "abc123", job: "tj-1"})
		if err := runOwned(ctx, shCmd(ctx, markerScript), procIO{stdout: &lineSink{emit: rec.emit}, grace: time.Second}); err != nil {
			t.Fatalf("runOwned: %v", err)
		}
		if got := rec.all(); len(got) != 1 || got[0] != MarkerEnv+"=abc123-tj-1" {
			t.Errorf("marker entries = %q", got)
		}
	})
	t.Run("explicit_env_replaced", func(t *testing.T) {
		rec := newLineRecorder()
		ctx := withProcScope(t.Context(), procScope{nonce: "abc123", job: "tj-2"})
		cmd := shCmd(ctx, markerScript)
		cmd.Env = []string{"PATH=" + os.Getenv("PATH"), MarkerEnv + "=stale"}
		if err := runOwned(ctx, cmd, procIO{stdout: &lineSink{emit: rec.emit}, grace: time.Second}); err != nil {
			t.Fatalf("runOwned: %v", err)
		}
		if got := rec.all(); len(got) != 1 || got[0] != MarkerEnv+"=abc123-tj-2" {
			t.Errorf("marker entries = %q", got)
		}
	})
	t.Run("no_scope_is_a_fresh_run_marker", func(t *testing.T) {
		rec := newLineRecorder()
		for range 2 {
			if err := runOwned(t.Context(), shCmd(t.Context(), markerScript), procIO{stdout: &lineSink{emit: rec.emit}, grace: time.Second}); err != nil {
				t.Fatalf("runOwned: %v", err)
			}
		}
		got := rec.all()
		re := regexp.MustCompile(`^` + MarkerEnv + `=` + fallbackNonce + `-r\d+$`)
		if len(got) != 2 || !re.MatchString(got[0]) || !re.MatchString(got[1]) || got[0] == got[1] {
			t.Errorf("marker entries = %q, want two distinct %s", got, re)
		}
	})
}

func TestRunScope_KeepsAJobScope(t *testing.T) {
	t.Parallel()
	job := withProcScope(t.Context(), procScope{nonce: "abc123", job: "tj-1"})
	if got := procScopeFrom(runScope(job, "other")); got != (procScope{nonce: "abc123", job: "tj-1"}) {
		t.Errorf("job ctx scope = %+v", got)
	}
	if got := procScopeFrom(runScope(t.Context(), "def456")); got != (procScope{nonce: "def456"}) {
		t.Errorf("bare ctx scope = %+v", got)
	}
}

// stageMarkerStubs points the trusted set at stubs for names that each log
// "<name> <MarkerEnv value>" to the returned file. Not parallel-safe
// (stubSystemBin).
func stageMarkerStubs(t *testing.T, names ...string) string {
	t.Helper()
	dir := t.TempDir()
	log := filepath.Join(dir, "markers.log")
	for _, name := range names {
		script := "#!/bin/sh\nprintf '%s %s\\n' \"${0##*/}\" \"$" + MarkerEnv + "\" >> " + log + "\n"
		if err := os.WriteFile(filepath.Join(dir, name), []byte(script), 0o755); err != nil {
			t.Fatalf("Setup: stage %s stub: %v", name, err)
		}
	}
	prev := systemBinDirs
	systemBinDirs = []string{dir}
	t.Cleanup(func() { systemBinDirs = prev })
	return log
}

// TestRunScope_EveryRunOutsideAJobNamesTheEngine: each engine path that
// spawns outside a job carries the engine's nonce, never fallbackNonce.
func TestRunScope_EveryRunOutsideAJobNamesTheEngine(t *testing.T) {
	cases := []struct {
		name string
		want string // a command the path must have run
		run  func(t *testing.T, e *Engine)
	}{
		{"search candidates", "apt-cache", func(t *testing.T, e *Engine) {
			e.aptHitsWithCandidate([]AptHit{{Name: "jq"}})
		}},
		{"inventory", "dpkg-query", func(t *testing.T, e *Engine) {
			e.aptSeen = &aptDiscovery{}
			setAptRow(t, e, false, true)
			if _, err := e.Inventory(); err != nil {
				t.Fatalf("Inventory: %v", err)
			}
		}},
		{"index refresh", "apt-cache", func(t *testing.T, e *Engine) {
			idx := newAptIndex(slog.New(slog.DiscardHandler), e.procNonce)
			idx.refresh()
			idx.refreshing.Wait() // Close would cancel the refresh first
			idx.Close()
		}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			fakeRoot(t)
			log := stageMarkerStubs(t, "apt-get", "apt-cache", "dpkg-query")
			e := newTestEngine(t, nil)
			tc.run(t, e)
			data, err := os.ReadFile(log)
			if err != nil {
				t.Fatalf("no stub ran: %v", err)
			}
			ran := false
			for line := range strings.Lines(strings.TrimSpace(string(data))) {
				cmd, marker, _ := strings.Cut(strings.TrimSpace(line), " ")
				ran = ran || cmd == tc.want
				if !strings.HasPrefix(marker, e.procNonce+"-r") {
					t.Errorf("%s marker = %q, want the engine nonce %q and a run number", cmd, marker, e.procNonce)
				}
			}
			if !ran {
				t.Errorf("%s never ran; stub log:\n%s", tc.want, data)
			}
		})
	}
}

func TestRunOwned_DoneContextSpawnsNothing(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	marker := filepath.Join(t.TempDir(), "ran")
	cmd := exec.CommandContext(ctx, "touch", marker)
	if err := runOwned(ctx, cmd, procIO{grace: time.Second}); !errors.Is(err, context.Canceled) {
		t.Errorf("err = %v, want context.Canceled", err)
	}
	if cmd.Process != nil {
		t.Error("a process was started")
	}
	if _, err := os.Stat(marker); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("stat %s: %v, want not exist", marker, err)
	}
}

// setSIGCHLD applies edit to this process's SIGCHLD disposition until the
// test ends. Every child reaped meanwhile is lost to its waiter, so the test
// must not run in parallel with one that spawns.
func setSIGCHLD(t *testing.T, edit func(*kernelSigaction)) {
	t.Helper()
	var saved kernelSigaction
	sigaction := func(act, old *kernelSigaction) {
		t.Helper()
		_, _, errno := syscall.RawSyscall6(syscall.SYS_RT_SIGACTION, uintptr(syscall.SIGCHLD),
			uintptr(unsafe.Pointer(act)), uintptr(unsafe.Pointer(old)), sigsetSize, 0, 0)
		if errno != 0 {
			t.Fatalf("rt_sigaction: %v", errno)
		}
	}
	sigaction(nil, &saved)
	next := saved
	edit(&next)
	sigaction(&next, nil)
	t.Cleanup(func() { sigaction(&saved, nil) })
}

func TestRunOwned_AutoReapingSIGCHLDRefused(t *testing.T) {
	for name, edit := range map[string]func(*kernelSigaction){
		"ignored":   func(a *kernelSigaction) { a.handler = 1 /* SIG_IGN */ },
		"nocldwait": func(a *kernelSigaction) { a.flags |= saNoCldWait },
	} {
		t.Run(name, func(t *testing.T) {
			setSIGCHLD(t, edit)
			marker := filepath.Join(t.TempDir(), "ran")
			cmd := exec.CommandContext(t.Context(), "touch", marker)
			if err := runOwned(t.Context(), cmd, procIO{grace: time.Second}); !errors.Is(err, ErrSIGCHLDIgnored) {
				t.Errorf("err = %v, want ErrSIGCHLDIgnored", err)
			}
			if cmd.Process != nil {
				t.Error("a process was started")
			}
			if _, err := os.Stat(marker); !errors.Is(err, os.ErrNotExist) {
				t.Errorf("stat %s: %v, want not exist", marker, err)
			}
		})
	}
}

func TestCheckSIGCHLD_RuntimeHandlerAllowed(t *testing.T) {
	t.Parallel()
	if err := checkSIGCHLD(); err != nil {
		t.Errorf("checkSIGCHLD = %v, want nil under Go's own handler", err)
	}
}

func TestChildExited(t *testing.T) {
	t.Parallel()
	for code, want := range map[int32]bool{
		cldExited: true, cldKilled: true, cldDumped: true,
		0: false, 4 /* CLD_TRAPPED */ : false, 5 /* CLD_STOPPED */ : false, 6 /* CLD_CONTINUED */ : false,
	} {
		if got := childExited(code); got != want {
			t.Errorf("childExited(%d) = %v, want %v", code, got, want)
		}
	}
}

func TestLeaderExit_StopReportKeepsLeaderOwned(t *testing.T) {
	for name, code := range map[string]int32{"trapped": 4, "stopped": 5} {
		t.Run(name, func(t *testing.T) {
			var calls atomic.Int32
			ended := make(chan struct{})
			prev := sysWaitid
			sysWaitid = func(_ int, info *childInfo) syscall.Errno {
				calls.Add(1)
				select {
				case <-ended:
					info.code = cldExited
				default:
					info.code = code
				}
				return 0
			}
			exited := leaderExit(1)
			sysWaitid = prev
			window := 10 * groupPoll
			select {
			case err := <-exited:
				t.Fatalf("leaderExit reported %v on a stop", err)
			case <-time.After(window):
			}
			if n := calls.Load(); n > int32(window/groupPoll)+2 {
				t.Errorf("%d waitid calls in %s, want at most one per %s", n, window, groupPoll)
			}
			close(ended)
			select {
			case err := <-exited:
				if err != nil {
					t.Errorf("leaderExit = %v after the exit report, want nil", err)
				}
			case <-time.After(5 * time.Second):
				t.Fatal("no report within 5s of the exit")
			}
		})
	}
}

func TestLeaderExit_RealTracedLeaderStaysOwned(t *testing.T) {
	t.Parallel()
	// The tracer is the thread that forks; it must outlive the tracee.
	runtime.LockOSThread()
	defer runtime.UnlockOSThread()
	cmd := exec.Command("sleep", "30")
	cmd.SysProcAttr = &syscall.SysProcAttr{Ptrace: true, Setpgid: true}
	if err := cmd.Start(); err != nil {
		t.Fatalf("start traced child: %v", err)
	}
	t.Cleanup(func() {
		_ = cmd.Process.Kill()
		_ = cmd.Wait()
	})
	exited := leaderExit(cmd.Process.Pid)
	select {
	case err := <-exited:
		t.Fatalf("leaderExit reported %v while the leader sat in its exec ptrace stop", err)
	case <-time.After(5 * groupPoll):
	}
	if err := cmd.Process.Kill(); err != nil {
		t.Fatalf("kill: %v", err)
	}
	select {
	case err := <-exited:
		if err != nil {
			t.Errorf("leaderExit = %v after SIGKILL, want nil", err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("no exit report within 10s of SIGKILL")
	}
}

func TestRunOwned_SeparateStreams(t *testing.T) {
	t.Parallel()
	out, errOut := newLineRecorder(), newLineRecorder()
	cmd := shCmd(t.Context(), `echo out; echo err >&2; exit 3`)
	err := runOwned(t.Context(), cmd, procIO{stdout: &lineSink{emit: out.emit}, stderr: &lineSink{emit: errOut.emit}, grace: time.Second})
	if ee, ok := errors.AsType[*exec.ExitError](err); !ok || ee.ExitCode() != 3 {
		t.Errorf("err = %v, want exit status 3", err)
	}
	if got := out.all(); len(got) != 1 || got[0] != "out" {
		t.Errorf("stdout = %q", got)
	}
	if got := errOut.all(); len(got) != 1 || got[0] != "err" {
		t.Errorf("stderr = %q", got)
	}
}

func TestRunOwned_DiscardsNilStreams(t *testing.T) {
	t.Parallel()
	if err := runOwned(t.Context(), shCmd(t.Context(), `echo out; echo err >&2`), procIO{grace: time.Second}); err != nil {
		t.Errorf("runOwned: %v", err)
	}
}

func TestRunOwned_StartFailure(t *testing.T) {
	t.Parallel()
	cmd := exec.CommandContext(t.Context(), filepath.Join(t.TempDir(), "missing"))
	if err := runOwned(t.Context(), cmd, procIO{stdout: &lineSink{}, grace: time.Second}); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("err = %v, want not exist", err)
	}
}

func TestLineSink(t *testing.T) {
	t.Parallel()
	collect := func(writes ...string) ([]string, *lineSink) {
		var got []string
		s := &lineSink{emit: func(l string) { got = append(got, l) }}
		for _, w := range writes {
			if n, err := s.Write([]byte(w)); n != len(w) || err != nil {
				t.Errorf("Write(%d bytes) = %d, %v", len(w), n, err)
			}
		}
		s.Flush()
		return got, s
	}
	t.Run("lines_split_across_writes", func(t *testing.T) {
		got, _ := collect("one\r\ntw", "o\n\n\r\nthr", "ee  ")
		if want := []string{"one", "two", "three"}; !slices.Equal(got, want) {
			t.Errorf("lines = %q, want %q", got, want)
		}
	})
	t.Run("long_line_cut_then_next_line_kept", func(t *testing.T) {
		got, _ := collect(strings.Repeat("a", 3000), strings.Repeat("b", 3000), strings.Repeat("c", 3000)+"\nnext\n")
		if len(got) != 2 || got[1] != "next" {
			t.Fatalf("lines = %d, want the cut line and next", len(got))
		}
		if want := strings.Repeat("a", 3000) + strings.Repeat("b", outputLineCap-len(lineCutNote)-3000) + lineCutNote; got[0] != want {
			t.Errorf("cut line has %d bytes, want %d", len(got[0]), len(want))
		}
	})
	t.Run("one_mib_without_newline_bounded", func(t *testing.T) {
		got, s := collect(strings.Repeat("x", 1<<20))
		if len(got) != 1 || len(got[0]) != outputLineCap {
			t.Errorf("got %d lines, first %d bytes", len(got), len(got[0]))
		}
		if len(s.tail()) > 2*maxCommandOutput || len(s.partial) > outputLineCap {
			t.Errorf("tail %d bytes, partial %d bytes", len(s.tail()), len(s.partial))
		}
	})
	t.Run("cut_on_rune_boundary", func(t *testing.T) {
		keep := outputLineCap - len(lineCutNote)
		got, _ := collect(strings.Repeat("a", keep-1) + "é" + strings.Repeat("b", 100) + "\n")
		if want := strings.Repeat("a", keep-1) + lineCutNote; len(got) != 1 || got[0] != want {
			t.Errorf("lines = %q", got)
		}
	})
	t.Run("exact_cap_not_cut", func(t *testing.T) {
		line := strings.Repeat("a", outputLineCap)
		got, _ := collect(line + "\n")
		if len(got) != 1 || got[0] != line {
			t.Errorf("got %d lines", len(got))
		}
	})
	t.Run("drain_cut_within_the_cap", func(t *testing.T) {
		var got []string
		s := &lineSink{emit: func(l string) { got = append(got, l) }}
		_, _ = s.Write([]byte(strings.Repeat("a", outputLineCap)))
		_ = s.cut()
		if len(got) != 1 || len(got[0]) > outputLineCap || !strings.HasSuffix(got[0], outputCutNote) {
			t.Errorf("lines = %d, first %d bytes, want one line of at most %d ending in the cut note",
				len(got), len(got[0]), outputLineCap)
		}
	})
	t.Run("match_sees_line_heads_past_the_cut", func(t *testing.T) {
		var seen []string
		s := &lineSink{emit: func(string) {}, match: func(l string) { seen = append(seen, l) }}
		long := strings.Repeat("x", 2*outputLineCap)
		_, _ = s.Write([]byte(long + "\rE: one\n" + long))
		_, _ = s.Write([]byte("\nE: two"))
		s.Flush()
		head := long[:lineHeadCap]
		if !slices.Equal(seen, []string{head, "E: one", head, "E: two"}) {
			t.Errorf("seen = %.40q", seen)
		}
	})
	t.Run("match_sees_lines_without_emit", func(t *testing.T) {
		var seen []string
		s := &lineSink{match: func(l string) { seen = append(seen, l) }}
		_, _ = s.Write([]byte("a\nb"))
		s.Flush()
		if !slices.Equal(seen, []string{"a", "b"}) {
			t.Errorf("seen = %q", seen)
		}
		if s.tail() != "a\nb" {
			t.Errorf("tail = %q", s.tail())
		}
	})
}

func TestLineSink_RealChildNoNewlineBounded(t *testing.T) {
	t.Parallel()
	var lines, bytesOut int
	sink := &lineSink{emit: func(l string) { lines++; bytesOut += len(l) }}
	cmd := shCmd(t.Context(), `head -c 67108864 /dev/zero | tr '\0' a`)
	if err := runOwned(t.Context(), cmd, procIO{stdout: sink, grace: time.Second}); err != nil {
		t.Fatalf("runOwned: %v", err)
	}
	sink.Flush()
	if lines != 1 || bytesOut != outputLineCap {
		t.Errorf("emitted %d lines, %d bytes", lines, bytesOut)
	}
}

func TestWithMarker(t *testing.T) {
	t.Parallel()
	env := []string{"A=1", MarkerEnv + "=x", "B=2", MarkerEnv + "=y"}
	got := withMarker(env, "v")
	if want := []string{"A=1", "B=2", MarkerEnv + "=v"}; !slices.Equal(got, want) {
		t.Errorf("withMarker = %q, want %q", got, want)
	}
	if env[1] != MarkerEnv+"=x" {
		t.Error("withMarker changed its input")
	}
}

// groupSignal is one signal runOwned sent to a group, and whether the
// leader was still unreaped (its /proc entry present) when it went.
type groupSignal struct {
	sig      syscall.Signal
	unreaped bool
}

// recordGroupSignals makes sysKill log every group signal. Not
// parallel-safe.
func recordGroupSignals(t *testing.T) func(pgid int) []groupSignal {
	t.Helper()
	var mu sync.Mutex
	sent := map[int][]groupSignal{}
	prev := sysKill
	sysKill = func(pid int, sig syscall.Signal) error {
		if pid < 0 && sig != 0 {
			_, err := os.Stat("/proc/" + strconv.Itoa(-pid))
			mu.Lock()
			sent[-pid] = append(sent[-pid], groupSignal{sig, err == nil})
			mu.Unlock()
		}
		return prev(pid, sig)
	}
	t.Cleanup(func() { sysKill = prev })
	return func(pgid int) []groupSignal {
		mu.Lock()
		defer mu.Unlock()
		return sent[pgid]
	}
}

// TestRunOwned_GroupSignalledOnceBeforeReap: shutdown starts once, and no
// group signal is sent once the leader's number is reaped and reusable.
func TestRunOwned_GroupSignalledOnceBeforeReap(t *testing.T) {
	sent := recordGroupSignals(t)
	t.Run("normal_exit", func(t *testing.T) {
		cmd := shCmd(t.Context(), `sleep 600 >/dev/null 2>&1 &`)
		if err := runOwned(t.Context(), cmd, procIO{grace: time.Second}); err != nil {
			t.Fatalf("runOwned: %v", err)
		}
		if got := sent(cmd.Process.Pid); !slices.Equal(got, []groupSignal{{syscall.SIGTERM, true}}) {
			t.Errorf("group signals = %+v, want one SIGTERM before the reap", got)
		}
	})
	t.Run("cancel", func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		rec := newLineRecorder()
		cmd := shCmd(ctx, `sh -c 'trap "" TERM; echo ready; exec sleep 600' & sleep 600`)
		done := make(chan error, 1)
		go func() {
			done <- runOwned(ctx, cmd, procIO{stdout: &lineSink{emit: rec.emit}, grace: 300 * time.Millisecond})
		}()
		rec.next(t)
		cancel()
		if err := <-done; !errors.Is(err, context.Canceled) {
			t.Errorf("err = %v, want context.Canceled", err)
		}
		want := []groupSignal{{syscall.SIGTERM, true}, {syscall.SIGKILL, true}}
		if got := sent(cmd.Process.Pid); !slices.Equal(got, want) {
			t.Errorf("group signals = %+v, want %+v", got, want)
		}
	})
}

// sentSignal is one signal sysKill sent: target is a pid, or -pgid for a group.
type sentSignal struct {
	target int
	sig    syscall.Signal
}

// recordSignals makes sysKill log every signal it sends. Not parallel-safe.
func recordSignals(t *testing.T) func() []sentSignal {
	t.Helper()
	var mu sync.Mutex
	var sent []sentSignal
	prev := sysKill
	sysKill = func(pid int, sig syscall.Signal) error {
		if sig != 0 {
			mu.Lock()
			sent = append(sent, sentSignal{pid, sig})
			mu.Unlock()
		}
		return prev(pid, sig)
	}
	t.Cleanup(func() { sysKill = prev })
	return func() []sentSignal {
		mu.Lock()
		defer mu.Unlock()
		return slices.Clone(sent)
	}
}

// TestRunOwned_StopLeader: under stopLeader a cancel sends the leader alone
// SIGINT; once the leader exits the group gets SIGTERM at once, and a leader
// ignoring SIGINT gets nothing more until the group's SIGKILL at grace. That
// SIGKILL comes at grace after the cancel however late the leader exits. A
// leader that exits on its own still ends its group with SIGTERM.
func TestRunOwned_StopLeader(t *testing.T) {
	cases := []struct {
		name   string
		script string
		grace  time.Duration
		cancel bool
		// within bounds the run from the cancel, or from the first line when
		// there is none; zero leaves it unbounded.
		within time.Duration
		want   func(pid int) []sentSignal
	}{
		{
			name:   "leader_exits_on_sigint",
			script: `trap 'exit 130' INT; sleep 600 & echo $!; wait`,
			grace:  time.Minute,
			cancel: true,
			within: 30 * time.Second,
			want:   func(pid int) []sentSignal { return []sentSignal{{pid, syscall.SIGINT}, {-pid, syscall.SIGTERM}} },
		},
		{
			// The leader exits 0.6s into the 1s grace: a SIGKILL deadline
			// taken from that exit would end the run past 1.6s.
			name:   "leader_exits_late_member_ignores_sigterm",
			script: `trap 'sleep 0.6; exit 130' INT; (trap '' TERM; exec sleep 600) & echo $!; wait`,
			grace:  time.Second,
			cancel: true,
			within: 1300 * time.Millisecond,
			want: func(pid int) []sentSignal {
				return []sentSignal{{pid, syscall.SIGINT}, {-pid, syscall.SIGTERM}, {-pid, syscall.SIGKILL}}
			},
		},
		{
			name:   "leader_ignores_sigint",
			script: `trap '' INT; sleep 600 & echo $!; while :; do sleep 0.05; done`,
			grace:  300 * time.Millisecond,
			cancel: true,
			want:   func(pid int) []sentSignal { return []sentSignal{{pid, syscall.SIGINT}, {-pid, syscall.SIGKILL}} },
		},
		{
			name:   "leader_exits_itself",
			script: `sleep 600 >/dev/null 2>&1 & echo $!`,
			grace:  time.Minute,
			within: 30 * time.Second,
			want:   func(pid int) []sentSignal { return []sentSignal{{-pid, syscall.SIGTERM}} },
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			sent := recordSignals(t)
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			rec := newLineRecorder()
			cmd := shCmd(ctx, tc.script)
			done := make(chan error, 1)
			go func() {
				done <- runOwned(ctx, cmd, procIO{stdout: &lineSink{emit: rec.emit}, grace: tc.grace, stop: stopLeader})
			}()
			member := pidsOf(t, rec.next(t))
			if tc.cancel {
				cancel()
			}
			start := time.Now()
			err := <-done
			if d := time.Since(start); tc.within > 0 && d > tc.within {
				t.Errorf("run took %v, want within %v", d, tc.within)
			}
			if tc.cancel != errors.Is(err, context.Canceled) {
				t.Errorf("err = %v, want context.Canceled %v", err, tc.cancel)
			}
			if got, want := sent(), tc.want(cmd.Process.Pid); !slices.Equal(got, want) {
				t.Errorf("signals = %+v, want %+v", got, want)
			}
			assertDead(t, member...)
		})
	}
}

// TestRunOwned_StopLeaderLateShutdownStillKills: a shutdown that runs late,
// here a SIGINT held past grace plus outputDrain, still ends a leader
// ignoring SIGINT by the group's SIGKILL. exec must not kill the leader on its
// own, or the leader reads as exited on SIGINT and the group gets SIGTERM.
// Once such a kill and the SIGKILL deadline are both due, endGroup's choice
// between them is random, so the loop gives it several draws.
func TestRunOwned_StopLeaderLateShutdownStillKills(t *testing.T) {
	const grace = 200 * time.Millisecond
	sent := recordSignals(t)
	prev := sysKill
	sysKill = func(pid int, sig syscall.Signal) error {
		if sig == syscall.SIGINT {
			time.Sleep(grace + outputDrain + 500*time.Millisecond)
		}
		return prev(pid, sig)
	}
	t.Cleanup(func() { sysKill = prev })
	for i := range 8 {
		before := len(sent())
		ctx, cancel := context.WithCancel(t.Context())
		rec := newLineRecorder()
		cmd := shCmd(ctx, `trap '' INT; sleep 600 & echo $!; while :; do sleep 0.05; done`)
		done := make(chan error, 1)
		go func() {
			done <- runOwned(ctx, cmd, procIO{stdout: &lineSink{emit: rec.emit}, grace: grace, stop: stopLeader})
		}()
		member := pidsOf(t, rec.next(t))
		cancel()
		if err := <-done; !errors.Is(err, context.Canceled) {
			t.Fatalf("draw %d: err = %v, want context.Canceled", i, err)
		}
		pid := cmd.Process.Pid
		if got, want := sent()[before:], []sentSignal{{pid, syscall.SIGINT}, {-pid, syscall.SIGKILL}}; !slices.Equal(got, want) {
			t.Fatalf("draw %d: signals = %+v, want %+v", i, got, want)
		}
		assertDead(t, member...)
	}
}

// TestEndGroup_ExitedLeaderBeatsTheCancel: a leader that has exited when ctx
// is also done ends its group with SIGTERM under stopLeader too, well before
// the grace. Both are ready before endGroup starts, so either may start the
// shutdown; the loop gives that random choice many draws.
func TestEndGroup_ExitedLeaderBeatsTheCancel(t *testing.T) {
	sent := recordSignals(t)
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	for i := range 20 {
		cmd := exec.Command("sh", "-c", `sleep 600 >/dev/null 2>&1 &`)
		cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
		if err := cmd.Start(); err != nil {
			t.Fatalf("Start: %v", err)
		}
		pid := cmd.Process.Pid
		exited := make(chan error, 1)
		awaitZombie(t, pid)
		exited <- nil
		members, err := groupMembers(pid)
		if err != nil || len(members) != 1 {
			t.Fatalf("Setup: group %d members = %v, %v; want the backgrounded sleep", pid, members, err)
		}
		before := len(sent())
		g := &ownedGroup{pgid: pid, exited: exited}
		start := time.Now()
		gone, err := g.endGroup(ctx, time.Minute, stopLeader)
		d := time.Since(start)
		_ = cmd.Wait()
		if !gone || err != nil {
			t.Fatalf("draw %d: endGroup = %v, %v; want the leader gone and no error", i, gone, err)
		}
		if d > 10*time.Second {
			t.Fatalf("draw %d: endGroup took %v of its 1m grace", i, d)
		}
		if got := sent()[before:]; !slices.Contains(got, sentSignal{-pid, syscall.SIGTERM}) {
			t.Fatalf("draw %d: signals = %+v, want a group SIGTERM", i, got)
		}
		assertDead(t, members...)
	}
}

// awaitZombie waits until pid, a child of this process, has exited unreaped.
func awaitZombie(t *testing.T, pid int) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for {
		b, err := os.ReadFile("/proc/" + strconv.Itoa(pid) + "/stat")
		if err == nil {
			st := string(b)
			if f := strings.Fields(st[strings.LastIndexByte(st, ')')+1:]); len(f) > 0 && f[0] == "Z" {
				return
			}
		}
		if time.Now().After(deadline) {
			t.Fatalf("pid %d did not exit within 5s", pid)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// noKillEnv names the file where TestRunOwned_Unsignallable's child run
// records each group it starts, for the parent to end.
const noKillEnv = "TOOLBELT_TEST_NOKILL"

// TestRunOwned_Unsignallable runs its checks in a child without CAP_KILL,
// where a process that changed its uid may not be signalled.
func TestRunOwned_Unsignallable(t *testing.T) {
	if groups := os.Getenv(noKillEnv); groups != "" {
		unsignallableChecks(t, groups)
		return
	}
	if os.Geteuid() != 0 {
		t.Skip("needs root to start a process under another uid")
	}
	if _, err := exec.LookPath("setpriv"); err != nil {
		t.Skip("needs setpriv to drop CAP_KILL")
	}
	groups := filepath.Join(t.TempDir(), "groups")
	t.Cleanup(func() {
		// A live member still holds each recorded number, so the group is ours.
		b, _ := os.ReadFile(groups)
		for _, pgid := range pidsOf(t, string(b)) {
			_ = syscall.Kill(-pgid, syscall.SIGKILL)
		}
	})
	cmd := exec.CommandContext(t.Context(), "setpriv", "--bounding-set=-kill", "--inh-caps=-kill",
		os.Args[0], "-test.run=^TestRunOwned_Unsignallable$", "-test.v", "-test.count=1")
	cmd.Env = append(os.Environ(), noKillEnv+"="+groups)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("child run: %v\n%s", err, out)
	}
}

func unsignallableChecks(t *testing.T, groups string) {
	const grace = 300 * time.Millisecond
	asOther := `echo $$ >>` + groups + `; setpriv --reuid=65534 --regid=65534 --clear-groups`
	run := func(t *testing.T, ctx context.Context, cmd *exec.Cmd) error {
		t.Helper()
		done := make(chan error, 1)
		go func() { done <- runOwned(ctx, cmd, procIO{grace: grace}) }()
		select {
		case err := <-done:
			return err
		case <-time.After(grace + outputDrain + 5*time.Second):
			t.Fatal("runOwned did not return after its kill deadline")
			return nil
		}
	}
	t.Run("member", func(t *testing.T) {
		cmd := shCmd(t.Context(), asOther+` sleep 600 >/dev/null 2>&1 &
			while ! grep -q '^Uid:[[:space:]]*65534' /proc/$!/status; do sleep 0.01; done`)
		if err := run(t, t.Context(), cmd); !errors.Is(err, syscall.EPERM) {
			t.Errorf("err = %v, want EPERM for the member", err)
		}
	})
	t.Run("leader", func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		time.AfterFunc(200*time.Millisecond, cancel)
		err := run(t, ctx, shCmd(ctx, `exec 2>/dev/null; `+asOther+` sleep 600`))
		if !errors.Is(err, syscall.EPERM) || !errors.Is(err, context.Canceled) {
			t.Errorf("err = %v, want EPERM for the leader and context.Canceled", err)
		}
	})
}

// fakePgid is no process's number: above the kernel's largest pid_max.
const fakePgid = 1 << 30

// stubSignals makes sysKill record every signal and deliver none, for an
// ownedGroup whose leader is scripted. onSend runs after each record. Not
// parallel-safe.
func stubSignals(t *testing.T, onSend func(sentSignal)) func() []sentSignal {
	t.Helper()
	var mu sync.Mutex
	var sent []sentSignal
	prev := sysKill
	sysKill = func(pid int, sig syscall.Signal) error {
		if sig != 0 {
			mu.Lock()
			sent = append(sent, sentSignal{pid, sig})
			mu.Unlock()
			if onSend != nil {
				onSend(sentSignal{pid, sig})
			}
		}
		return nil
	}
	t.Cleanup(func() { sysKill = prev })
	return func() []sentSignal {
		mu.Lock()
		defer mu.Unlock()
		return slices.Clone(sent)
	}
}

var errReapedReport = fmt.Errorf("process group %d: %w", fakePgid, errLeaderReaped)

// TestEndGroup_QueuedReportOrdering: a leader report already queued when a
// ctx or a timer wins endGroup's select decides the next signal: an exit
// sends the group SIGTERM and never the leader SIGINT, and a reaped leader
// gets no signal at all. Where both arms are ready the choice is random, so
// those cases take many draws.
func TestEndGroup_QueuedReportOrdering(t *testing.T) {
	done, cancel := context.WithCancel(t.Context())
	cancel()
	cases := []struct {
		name   string
		ctx    context.Context
		stop   stopMode
		grace  time.Duration
		queued error // queued before endGroup; nil queues nothing
		exit   bool  // queue an exit before endGroup
		onSend func(chan<- error, sentSignal)
		want   []sentSignal
		gone   bool
		reaped bool
	}{
		{
			name: "exit_before_cancel", ctx: t.Context(), stop: stopLeader, grace: time.Minute, exit: true,
			want: []sentSignal{{-fakePgid, syscall.SIGTERM}}, gone: true,
		},
		{
			name: "exit_queued_with_cancel", ctx: done, stop: stopLeader, grace: time.Minute, exit: true,
			want: []sentSignal{{-fakePgid, syscall.SIGTERM}}, gone: true,
		},
		{
			name: "cancel_before_exit", ctx: done, stop: stopLeader, grace: time.Minute,
			onSend: func(exited chan<- error, s sentSignal) {
				if s.sig == syscall.SIGINT {
					exited <- nil
				}
			},
			want: []sentSignal{{fakePgid, syscall.SIGINT}, {-fakePgid, syscall.SIGTERM}}, gone: true,
		},
		{
			name: "reaped_queued_with_cancel", ctx: done, stop: stopLeader, grace: time.Minute,
			queued: errReapedReport, reaped: true,
		},
		{
			name: "reaped_queued_with_cancel_group", ctx: done, stop: stopGroup, grace: time.Minute,
			queued: errReapedReport, reaped: true,
		},
		{
			name: "reaped_after_sigint", ctx: done, stop: stopLeader, grace: time.Minute,
			onSend: func(exited chan<- error, s sentSignal) { exited <- errReapedReport },
			want:   []sentSignal{{fakePgid, syscall.SIGINT}}, reaped: true,
		},
		{
			// grace 0: the kill timer is ready as the reap report arrives.
			name: "reaped_racing_kill_timer", ctx: done, stop: stopGroup,
			onSend: func(exited chan<- error, s sentSignal) { exited <- errReapedReport },
			want:   []sentSignal{{-fakePgid, syscall.SIGTERM}}, reaped: true,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			for i := range 40 {
				exited := make(chan error, 1)
				report := make(chan error, 1)
				sent := stubSignals(t, func(s sentSignal) {
					if tc.onSend != nil {
						tc.onSend(report, s)
					}
					// A full channel already holds a report endGroup missed.
					select {
					case err := <-report:
						select {
						case exited <- err:
						default:
						}
					default:
					}
				})
				switch {
				case tc.exit:
					exited <- nil
				case tc.queued != nil:
					exited <- tc.queued
				}
				g := &ownedGroup{pgid: fakePgid, exited: exited}
				gone, err := g.endGroup(tc.ctx, tc.grace, tc.stop)
				if got := sent(); !slices.Equal(got, tc.want) {
					t.Fatalf("draw %d: signals = %+v, want %+v", i, got, tc.want)
				}
				if gone != tc.gone {
					t.Fatalf("draw %d: leader gone = %v, want %v", i, gone, tc.gone)
				}
				if errors.Is(err, errLeaderReaped) != tc.reaped || (!tc.reaped && err != nil) {
					t.Fatalf("draw %d: err = %v, want errLeaderReaped %v", i, err, tc.reaped)
				}
			}
		})
	}
}

// TestLeaderExit_ReapedLeaderIsAKnownLoss: ECHILD, another waiter having
// reaped the leader, is reported as errLeaderReaped; any other waitid
// failure is not, since the leader may still be unreaped and its number ours.
func TestLeaderExit_ReapedLeaderIsAKnownLoss(t *testing.T) {
	for name, tc := range map[string]struct {
		errno  syscall.Errno
		reaped bool
	}{
		"echild": {syscall.ECHILD, true},
		"eperm":  {syscall.EPERM, false},
	} {
		t.Run(name, func(t *testing.T) {
			prev := sysWaitid
			sysWaitid = func(int, *childInfo) syscall.Errno { return tc.errno }
			exited := leaderExit(fakePgid)
			sysWaitid = prev
			select {
			case err := <-exited:
				if !errors.Is(err, tc.errno) || errors.Is(err, errLeaderReaped) != tc.reaped {
					t.Errorf("report = %v, want %v with errLeaderReaped %v", err, tc.errno, tc.reaped)
				}
			case <-time.After(5 * time.Second):
				t.Fatal("no report within 5s")
			}
		})
	}
}

// awaitReaped waits until pid has no /proc entry: exited and reaped.
func awaitReaped(t *testing.T, pid int) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for {
		if _, err := os.Stat("/proc/" + strconv.Itoa(pid)); errors.Is(err, os.ErrNotExist) {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("pid %d not reaped within 5s", pid)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// TestRunOwned_ObserverFailureStillEndsGroup: a waitid failure other than
// ECHILD (EPERM from a syscall filter) leaves the leader unreaped, so its
// group is still ours: the run fails with that error, the TERM-ignoring
// group gets SIGKILL at grace, and the leader is reaped. The failure comes
// once the child is ready, with or without a cancel first. Not parallel:
// sysWaitid.
func TestRunOwned_ObserverFailureStillEndsGroup(t *testing.T) {
	const grace = 300 * time.Millisecond
	for _, tc := range []struct {
		name   string
		cancel bool
	}{{"no_cancel", false}, {"after_cancel", true}} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			fail := make(chan struct{})
			prev := sysWaitid
			sysWaitid = func(int, *childInfo) syscall.Errno {
				<-fail
				return syscall.EPERM
			}
			t.Cleanup(func() { sysWaitid = prev })
			sent := recordSignals(t)
			rec := newLineRecorder()
			cmd := shCmd(ctx, `trap '' TERM; sleep 600 & echo $$ $!; wait`)
			done := make(chan error, 1)
			go func() { done <- runOwned(ctx, cmd, procIO{stdout: &lineSink{emit: rec.emit}, grace: grace}) }()
			pids := pidsOf(t, rec.next(t))
			if tc.cancel {
				cancel()
			}
			close(fail)
			select {
			case err := <-done:
				if !errors.Is(err, syscall.EPERM) || !strings.Contains(err.Error(), "watching the leader") {
					t.Errorf("err = %v, want the waitid EPERM", err)
				}
			case <-time.After(grace + 10*time.Second):
				t.Fatal("run did not end after the observer failed")
			}
			if got := sent(); !slices.Contains(got, sentSignal{-pids[0], syscall.SIGKILL}) {
				t.Errorf("signals = %+v, want the group SIGKILL", got)
			}
			awaitReaped(t, pids[0])
			assertDead(t, pids[1])
		})
	}
}

type panicWriter struct{}

func (panicWriter) Write([]byte) (int, error) { panic("writer bug") }

// TestRunOwned_WriterPanicFailsTheRun: a panic in an output writer becomes
// the run's error, with the group ended and the leader reaped.
func TestRunOwned_WriterPanicFailsTheRun(t *testing.T) {
	t.Parallel()
	cmd := shCmd(t.Context(), `echo out`)
	err := runOwned(t.Context(), cmd, procIO{stdout: panicWriter{}, grace: time.Second})
	if err == nil || !strings.Contains(err.Error(), "panic: writer bug") {
		t.Fatalf("err = %v, want the writer's panic", err)
	}
	awaitReaped(t, cmd.Process.Pid)
}

// TestRunOwned_PanicAfterStartEndsAndReaps: a panic unwinding runOwned after
// Start still kills the group and reaps the leader, and propagates. Not
// parallel: sysKill.
func TestRunOwned_PanicAfterStartEndsAndReaps(t *testing.T) {
	var once sync.Once
	prev := sysKill
	sysKill = func(pid int, sig syscall.Signal) error {
		if sig != 0 {
			once.Do(func() { panic("signal bug") })
		}
		return prev(pid, sig)
	}
	t.Cleanup(func() { sysKill = prev })
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	rec := newLineRecorder()
	cmd := shCmd(ctx, `sleep 600 & echo $$ $!; wait`)
	done := make(chan any, 1)
	go func() {
		defer func() { done <- recover() }()
		_ = runOwned(ctx, cmd, procIO{stdout: &lineSink{emit: rec.emit}, grace: time.Minute})
	}()
	pids := pidsOf(t, rec.next(t))
	cancel()
	select {
	case r := <-done:
		if r != "signal bug" {
			t.Fatalf("recovered %v, want the signal bug panic", r)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("runOwned did not unwind")
	}
	awaitReaped(t, pids[0])
	awaitZombieOrGone(t, pids[1])
}

// awaitZombieOrGone waits until pid, not this process's child, is dead.
func awaitZombieOrGone(t *testing.T, pid int) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for !procDead(pid) {
		if time.Now().After(deadline) {
			t.Fatalf("pid %d still alive after 5s", pid)
		}
		time.Sleep(10 * time.Millisecond)
	}
}
