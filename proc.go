package toolbelt

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"syscall"
	"time"
	"unicode/utf8"
	"unsafe"
)

const (
	// stopGrace is how long a stopped child's process group gets between its
	// stop signal and SIGKILL: long enough for a package manager to finish a
	// write.
	stopGrace = 2 * time.Minute
	// readStopGrace is the grace of a query that changes no state, so a stop
	// never turns a short query budget into a stopGrace stall.
	readStopGrace = 2 * time.Second
	// outputDrain bounds the read of a child's output once its process group
	// is gone, so a descendant outside the group holding a pipe cannot hold
	// the run, and bounds the wait for a SIGKILLed group to go.
	outputDrain = 2 * time.Second
	// outputLineCap caps one job output line, its cut note included; the
	// rest of that line is dropped.
	outputLineCap = 4 << 10
	// lineHeadCap is how much of each line lineSink's match sees: more than
	// the longest diagnostic matched (aptDpkgInterrupted's, about 100 bytes).
	lineHeadCap = 256
	// captureCap caps a captured stdout; dpkg-query over every installed
	// package prints about 300 KiB.
	captureCap = 32 << 20
	// groupPoll is how often endGroup checks whether a group is gone.
	groupPoll = 50 * time.Millisecond
)

// MarkerEnv is the environment variable every command the engine runs
// carries, except the xz and zstd decompressors. Its value names the job
// (or the run, outside a job) and the engine, and a value inherited from
// the server's environment is replaced.
const MarkerEnv = "TOOLBELT_JOB"

// procIO is where a child's output goes and how long a stop waits. A
// writer must not block: the drain's deadline cannot release a copy stuck
// in Write.
type procIO struct {
	stdout io.Writer // nil discards
	// stderr nil discards; the same pointer as stdout shares stdout's pipe.
	stderr io.Writer
	grace  time.Duration
	stop   stopMode
}

// stopMode is how a run is asked to stop when its ctx ends first; either way
// the group gets SIGKILL at grace.
type stopMode uint8

const (
	// stopGroup sends the group SIGTERM.
	stopGroup stopMode = iota
	// stopLeader sends the leader alone SIGINT, then the group SIGTERM once
	// the leader has exited (aptStop says why).
	stopLeader
)

// procScope names who a run belongs to: the engine (nonce) and its job.
type procScope struct {
	nonce string
	job   string // "" outside a job
}

type procScopeKey struct{}

// fallbackNonce scopes a run whose context carries no procScope: a unit
// test calling the installer directly. Every engine path sets one.
var fallbackNonce = newProcNonce()

// runSeq numbers the runs outside a job.
var runSeq atomic.Uint64

// newProcNonce is 6 random bytes in hex, minted once per engine, so two
// engines in one process never share a marker.
func newProcNonce() string {
	b := make([]byte, 6)
	_, _ = rand.Read(b) // crypto/rand.Read never fails on Linux
	return hex.EncodeToString(b)
}

func withProcScope(ctx context.Context, s procScope) context.Context {
	return context.WithValue(ctx, procScopeKey{}, s)
}

// runScope gives ctx the engine scope nonce for the runs it starts outside
// a job; a ctx that already carries a scope (a job's) keeps it.
func runScope(ctx context.Context, nonce string) context.Context {
	if _, ok := ctx.Value(procScopeKey{}).(procScope); ok {
		return ctx
	}
	return withProcScope(ctx, procScope{nonce: nonce})
}

func procScopeFrom(ctx context.Context) procScope {
	if s, ok := ctx.Value(procScopeKey{}).(procScope); ok {
		return s
	}
	return procScope{nonce: fallbackNonce}
}

// marker is the MarkerEnv value for one run: <nonce>-<job id> inside a job,
// <nonce>-r<n> (fresh per call) outside one.
func (s procScope) marker() string {
	if s.job != "" {
		return s.nonce + "-" + s.job
	}
	return s.nonce + "-r" + strconv.FormatUint(runSeq.Add(1), 10)
}

// withMarker returns env with every MarkerEnv entry replaced by one carrying
// value. A nil env is the inherited environment, as for exec.Cmd.Env.
func withMarker(env []string, value string) []string {
	if env == nil {
		env = os.Environ()
	}
	out := slices.DeleteFunc(slices.Clone(env), func(kv string) bool {
		return strings.HasPrefix(kv, MarkerEnv+"=")
	})
	return append(out, MarkerEnv+"="+value)
}

// sysKill is kill(2); a test replaces it to watch which signals are sent.
var sysKill = syscall.Kill

// ErrSIGCHLDIgnored is the error of every command the engine would run while
// this process ignores SIGCHLD or sets SA_NOCLDWAIT on it. The kernel then
// reaps each child as it exits, so its number could pass to a new process
// before the engine signals it. Nothing is spawned.
var ErrSIGCHLDIgnored = errors.New("SIGCHLD is ignored or has SA_NOCLDWAIT: the kernel reaps children before the engine waits for them")

// checkSIGCHLD returns ErrSIGCHLDIgnored when SIGCHLD's disposition makes the
// kernel reap children on exit.
func checkSIGCHLD() error {
	var old kernelSigaction
	_, _, errno := syscall.RawSyscall6(syscall.SYS_RT_SIGACTION, uintptr(syscall.SIGCHLD),
		0, uintptr(unsafe.Pointer(&old)), sigsetSize, 0, 0)
	if errno != 0 {
		return os.NewSyscallError("rt_sigaction", errno)
	}
	if old.handler == 1 /* SIG_IGN */ || old.flags&saNoCldWait != 0 {
		return ErrSIGCHLDIgnored
	}
	return nil
}

// sysWaitid is waitid(P_PID, pid, info, WEXITED|WNOWAIT); a test replaces it
// to script the reports.
var sysWaitid = func(pid int, info *childInfo) syscall.Errno {
	_, _, errno := syscall.Syscall6(syscall.SYS_WAITID, 1 /* P_PID */, uintptr(pid),
		uintptr(unsafe.Pointer(info)), syscall.WEXITED|syscall.WNOWAIT, 0, 0)
	return errno
}

// leaderExit reports when pid, a child of this process, exits, without
// reaping it: until cmd.Wait collects the zombie, no new process or group
// can take pid's number, so kill(-pid) reaches only the group pid led.
func leaderExit(pid int) <-chan error {
	ch := make(chan error, 1)
	wait := sysWaitid
	go func() {
		for {
			var info childInfo
			switch errno := wait(pid, &info); {
			case errno == syscall.EINTR:
			case errno == syscall.ECHILD:
				ch <- fmt.Errorf("process group %d: %w: %w", pid, errLeaderReaped, os.NewSyscallError("waitid", errno))
				return
			case errno != 0:
				ch <- fmt.Errorf("process group %d: watching the leader: %w", pid, os.NewSyscallError("waitid", errno))
				return
			case childExited(info.code):
				ch <- nil
				return
			default:
				// A ptrace stop is reported to a tracer in this process even
				// without WSTOPPED, and WNOWAIT leaves it pending, so waiting
				// again at once would spin until the tracer resumes the leader:
				// https://elixir.bootlin.com/linux/v6.12/source/kernel/exit.c#L1307
				time.Sleep(groupPoll)
			}
		}
	}()
	return ch
}

// childExited reports whether a waitid si_code means the child has ended.
func childExited(code int32) bool {
	return code == cldExited || code == cldKilled || code == cldDumped
}

// errGroupOutlived is endGroup's error when a member outlives SIGKILL.
var errGroupOutlived = errors.New("outlived SIGKILL")

// errLeaderReaped is leaderExit's report when another waiter reaped the
// leader: its number may already name a new process or group.
var errLeaderReaped = errors.New("leader reaped by another waiter")

// ownedGroup is the process group a run's leader, pgid, leads; the leader
// stays unreaped while it is signalled (leaderExit).
type ownedGroup struct {
	exited <-chan error
	// blind is leaderExit's failure other than a reap: the leader is still
	// unreaped, so pgid is still ours, but its exit can no longer be seen.
	blind      error
	pgid       int
	leaderGone bool
	lost       bool // leaderExit reported errLeaderReaped
}

// endGroup starts the group's shutdown once, when the leader exits, ctx ends
// or leaderExit fails, whichever is first: group SIGTERM, or under stopLeader
// with the leader still running the leader's SIGINT and group SIGTERM once it
// exits; then group SIGKILL at grace after that start whether or not the
// leader has exited, then outputDrain for the group to go. It returns whether
// the leader exited, so cmd.Wait will not block, and an error naming any
// process left, wrapping syscall.EPERM when this process may not signal it.
// After errLeaderReaped nothing more is signalled; after another leaderExit
// failure (blind) the SIGKILL is the last signal and the error is that failure.
func (g *ownedGroup) endGroup(ctx context.Context, grace time.Duration, stop stopMode) (bool, error) {
	if err := g.awaitStart(ctx); err != nil {
		return false, err
	}
	killAt := time.Now().Add(grace)
	if stop == stopLeader && !g.leaderGone {
		if err := g.interruptLeader(killAt); err != nil {
			return false, err
		}
	}
	if stop == stopGroup || g.leaderGone {
		if err := g.signal(-g.pgid, syscall.SIGTERM); err != nil {
			return g.leaderGone, err
		}
	}
	if gone, err := g.waitGone(killAt); gone || err != nil {
		return g.leaderGone, err
	}
	if err := g.signal(-g.pgid, syscall.SIGKILL); err != nil {
		return g.leaderGone, err
	}
	if g.blind != nil {
		return false, g.blind
	}
	if gone, err := g.waitGone(time.Now().Add(outputDrain)); gone || err != nil {
		return g.leaderGone, err
	}
	return g.leaderGone, g.survivors()
}

// signal sends sig to target, the group (-pgid) or its leader (pgid). It
// first records a report leaderExit has queued, which a select won by a timer
// or ctx can leave, and after an error report sends nothing: errLeaderReaped
// means target may no longer be ours. The unreaped leader keeps both targets
// present, so ESRCH means the group is gone; EPERM means no target may be
// signalled, and survivors reports which.
func (g *ownedGroup) signal(target int, sig syscall.Signal) error {
	if err := g.observe(); err != nil {
		return err
	}
	err := sysKill(target, sig)
	if err != nil && !errors.Is(err, syscall.ESRCH) && !errors.Is(err, syscall.EPERM) {
		return fmt.Errorf("signalling process group %d: %w", g.pgid, err)
	}
	return nil
}

// awaitStart waits until the leader exits or ctx ends. A report queued when
// ctx won still decides how the shutdown starts.
func (g *ownedGroup) awaitStart(ctx context.Context) error {
	select {
	case err := <-g.exited:
		return g.exit(err)
	case <-ctx.Done():
		return g.observe()
	}
}

// observe records leaderExit's report if one is queued.
func (g *ownedGroup) observe() error {
	select {
	case err := <-g.exited:
		return g.exit(err)
	default:
		return nil
	}
}

// interruptLeader sends the leader SIGINT and waits until it exits or
// deadline.
func (g *ownedGroup) interruptLeader(deadline time.Time) error {
	if err := g.signal(g.pgid, syscall.SIGINT); err != nil || g.leaderGone {
		return err
	}
	timer := time.NewTimer(time.Until(deadline))
	defer timer.Stop()
	select {
	case err := <-g.exited:
		return g.exit(err)
	case <-timer.C:
		return nil
	}
}

// exit records leaderExit's report: nil means the leader exited. Only
// errLeaderReaped is returned, to stop every signal; any other failure is
// kept as blind and the shutdown goes on.
func (g *ownedGroup) exit(err error) error {
	switch {
	case err == nil:
		g.leaderGone = true
	case errors.Is(err, errLeaderReaped):
		g.lost = true
		return err
	default:
		g.blind = err
	}
	return nil
}

// waitGone polls until the leader has exited and the group has no live
// member (true), or deadline (false).
func (g *ownedGroup) waitGone(deadline time.Time) (bool, error) {
	tick := time.NewTicker(groupPoll)
	defer tick.Stop()
	timer := time.NewTimer(time.Until(deadline))
	defer timer.Stop()
	for {
		if g.leaderGone {
			members, err := groupMembers(g.pgid)
			if err != nil || len(members) == 0 {
				return err == nil, err
			}
		}
		select {
		case err := <-g.exited:
			if g.exit(err) != nil {
				return false, err
			}
		case <-tick.C:
		case <-timer.C:
			return false, nil
		}
	}
}

// survivors is the error naming the processes still in the group.
func (g *ownedGroup) survivors() error {
	left, err := groupMembers(g.pgid)
	if err != nil {
		return err
	}
	if !g.leaderGone {
		left = append([]int{g.pgid}, left...)
	}
	var denied []int
	for _, pid := range left {
		// Signal 0 delivers nothing, so a reused number costs no harm.
		if errors.Is(sysKill(pid, 0), syscall.EPERM) {
			denied = append(denied, pid)
		}
	}
	if len(denied) > 0 {
		return fmt.Errorf("process group %d: pids %v may not be signalled: %w", g.pgid, denied, syscall.EPERM)
	}
	return fmt.Errorf("process group %d: pids %v %w", g.pgid, left, errGroupOutlived)
}

// groupMembers lists the live processes in group pgid other than its
// leader; a zombie is dead and not listed.
func groupMembers(pgid int) ([]int, error) {
	ents, err := os.ReadDir("/proc")
	if err != nil {
		return nil, err
	}
	var out []int
	for _, e := range ents {
		pid, err := strconv.Atoi(e.Name())
		if err != nil || pid == pgid {
			continue
		}
		b, err := os.ReadFile("/proc/" + e.Name() + "/stat")
		if err != nil {
			continue // exited since the listing
		}
		// Fields after the parenthesised name: state, ppid, pgrp.
		i := bytes.LastIndexByte(b, ')')
		f := strings.Fields(string(b[i+1:]))
		if len(f) < 3 || f[0] == "Z" || f[0] == "X" {
			continue
		}
		if g, err := strconv.Atoi(f[2]); err == nil && g == pgid {
			out = append(out, pid)
		}
	}
	return out, nil
}

// runOwned runs cmd, built with ctx (exec.CommandContext), in its own session
// and process group with stdin on /dev/null and MarkerEnv from ctx's
// procScope. On every return, a panic included, the group is ended
// (ownedGroup.endGroup), the leader reaped once and the output pipes
// closed. A ctx already done spawns nothing and returns ctx.Err(), as
// checkSIGCHLD's error does; a ctx ending before runOwned returns, cleanup
// and drain included, makes the error wrap ctx.Err(). A process left in the
// group fails the run, and so does a leader that never exits: then runOwned
// returns without reaping it and a goroutine reaps it later. A leaderExit
// failure other than a reap fails the run and starts the shutdown at once.
func runOwned(ctx context.Context, cmd *exec.Cmd, pio procIO) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := checkSIGCHLD(); err != nil {
		return err
	}
	cmd.Env = withMarker(cmd.Env, procScopeFrom(ctx).marker())
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	pipes, err := attachOutput(cmd, pio)
	if err != nil {
		return err
	}
	// endGroup signals the group; nil still makes cmd.Wait report ctx.Err().
	cmd.Cancel = func() error { return nil }
	err = cmd.Start()
	pipes.closeChildEnds()
	if err != nil {
		pipes.closeAll()
		return err
	}
	g := &ownedGroup{pgid: cmd.Process.Pid, exited: leaderExit(cmd.Process.Pid)}
	reaping := false
	defer func() {
		pipes.closeAll()
		if reaping {
			return
		}
		// Unwinding a panic with the leader unreaped: its number is still
		// ours to kill, and the reap goes last.
		if g.observe() == nil && !g.lost {
			_ = sysKill(-g.pgid, syscall.SIGKILL)
		}
		go func() { _ = cmd.Wait() }()
	}()
	pipes.copy()
	exited, gerr := g.endGroup(ctx, pio.grace, pio.stop)
	reaping = true
	var werr error
	switch {
	case exited:
		werr = cmd.Wait()
	case g.blind != nil:
		werr = waitAtMost(cmd, outputDrain)
	default:
		werr = ctx.Err() // gerr says why the leader is unseen
		go func() { _ = cmd.Wait() }()
	}
	copyErr := pipes.drain()
	if cerr := ctx.Err(); cerr != nil {
		switch {
		case werr == nil:
			werr = cerr
		case !errors.Is(werr, cerr):
			werr = fmt.Errorf("%w: %w", cerr, werr)
		}
	}
	return errors.Join(werr, gerr, copyErr)
}

// waitAtMost is cmd.Wait's error if it returns within d; otherwise the wait
// goes on in a goroutine and the result is nil. Nothing may signal the group
// after this is called.
func waitAtMost(cmd *exec.Cmd, d time.Duration) error {
	done := make(chan error, 1)
	go func() { done <- cmd.Wait() }()
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case err := <-done:
		return err
	case <-timer.C:
		return nil
	}
}

// exitCode is the status of a runOwned error whose one failure is the
// leader's own non-zero exit; false when ctx ended, cleanup or the drain
// failed too, or a signal ended the leader, so a caller never classifies a
// cancelled or half-read run.
func exitCode(err error) (int, bool) {
	if j, ok := err.(interface{ Unwrap() []error }); ok && len(j.Unwrap()) == 1 {
		err = j.Unwrap()[0] // errors.Join of one error
	}
	exitErr, ok := err.(*exec.ExitError)
	if !ok || !exitErr.Exited() {
		return 0, false
	}
	return exitErr.ExitCode(), true
}

// outPipe copies one pipe's read end into dst.
type outPipe struct {
	r, w *os.File
	dst  io.Writer
	done chan copyResult
}

// copyResult is how a copy ended: err is a read or write failure, cut that
// the drain deadline stopped it before EOF.
type copyResult struct {
	err error
	cut bool
}

// osPipe is os.Pipe; a test replaces it with a pipe that has no deadlines.
var osPipe = os.Pipe

type outPipes []*outPipe

// attachOutput gives cmd one pipe per distinct non-nil writer of pio. The
// child gets *os.File write ends, so exec starts no copy goroutine of its own.
// A read end without deadline support is refused before anything spawns,
// since the drain could not bound it.
func attachOutput(cmd *exec.Cmd, pio procIO) (outPipes, error) {
	var pipes outPipes
	open := func(dst io.Writer) (*os.File, error) {
		if dst == nil {
			return nil, nil
		}
		r, w, err := osPipe()
		if err != nil {
			pipes.closeAll()
			return nil, err
		}
		pipes = append(pipes, &outPipe{r: r, w: w, dst: dst, done: make(chan copyResult, 1)})
		if err := r.SetReadDeadline(time.Time{}); err != nil {
			pipes.closeAll()
			return nil, fmt.Errorf("output pipe: %w", err)
		}
		return w, nil
	}
	stdout, err := open(pio.stdout)
	if err != nil {
		return nil, err
	}
	if pio.stdout != nil {
		cmd.Stdout = stdout
	}
	switch pio.stderr {
	case nil:
	case pio.stdout:
		cmd.Stderr = stdout
	default:
		w, err := open(pio.stderr)
		if err != nil {
			return nil, err
		}
		cmd.Stderr = w
	}
	return pipes, nil
}

// closeChildEnds closes the write ends once the child holds its own copies.
func (ps outPipes) closeChildEnds() {
	for _, p := range ps {
		_ = p.w.Close()
	}
}

func (ps outPipes) closeAll() {
	for _, p := range ps {
		_ = p.w.Close()
		_ = p.r.Close()
	}
}

func (ps outPipes) copy() {
	for _, p := range ps {
		go func() {
			cut, err := copyOut(p.dst, p.r)
			p.done <- copyResult{err: err, cut: cut}
		}()
	}
}

// drain arms every read end with one outputDrain deadline before joining any
// copy, so the drain is bounded once however many pipes a descendant holds.
// A cut copy fails the run unless its writer accepts the cut (cutter).
func (ps outPipes) drain() error {
	deadline := time.Now().Add(outputDrain)
	for _, p := range ps {
		_ = p.r.SetReadDeadline(deadline) // supported: attachOutput checked
	}
	var errs []error
	for _, p := range ps {
		res := <-p.done
		_ = p.r.Close()
		errs = append(errs, res.err)
		if res.cut {
			errs = append(errs, cutOutput(p.dst))
		}
	}
	return errors.Join(errs...)
}

// cutter is a writer that takes the end of output the drain cut short; cut
// returns nil to accept the cut.
type cutter interface{ cut() error }

// errOutputCut fails a run whose output the drain cut, unless its writer
// accepts the cut (cutter).
var errOutputCut = fmt.Errorf("output cut: a pipe was still open %s after the process group ended", outputDrain)

func cutOutput(w io.Writer) error {
	if c, ok := w.(cutter); ok {
		return c.cut()
	}
	return errOutputCut
}

// copyOut copies r into dst until EOF, the read deadline (cut) or a read
// failure. After a write error it keeps reading into nothing, so a child is
// never blocked on a full pipe, and returns that error.
func copyOut(dst io.Writer, r io.Reader) (cut bool, err error) {
	buf := make([]byte, 32<<10)
	var werr error
	for {
		n, rerr := r.Read(buf)
		if n > 0 && werr == nil {
			werr = writeOut(dst, buf[:n])
		}
		switch {
		case rerr == nil:
		case errors.Is(rerr, io.EOF):
			return false, werr
		case errors.Is(rerr, os.ErrDeadlineExceeded):
			return true, werr
		default:
			return false, errors.Join(werr, fmt.Errorf("reading command output: %w", rerr))
		}
	}
}

// writeOut is dst.Write with a panic turned into its error, so the copy
// keeps reading and the run fails instead of the process.
func writeOut(dst io.Writer, p []byte) (err error) {
	defer func() {
		if r := recover(); r != nil {
			err = fmt.Errorf("writing command output: panic: %v", r)
		}
	}()
	if _, err = dst.Write(p); err != nil {
		err = fmt.Errorf("writing command output: %w", err)
	}
	return err
}

// lineSink is an io.Writer that splits a child's output into lines: emit
// gets each line trimmed, blank ones dropped, at most outputLineCap bytes
// (cutLine past it, the rest dropped); tail keeps the end of the raw output.
// match (optional) gets the first lineHeadCap bytes of every \n- or
// \r-ended line, independent of emit's cut and the tail. Write never fails,
// so copyOut never stops reading. Output the drain cuts ends with
// outputCutNote. Call Flush once the run has returned.
type lineSink struct {
	emit    func(string)
	match   func(string)
	partial []byte
	head    []byte // match's view of the current line
	raw     []byte
	cutting bool // dropping the rest of a line already emitted cut
}

var (
	_ io.Writer = (*lineSink)(nil)
	_ cutter    = (*lineSink)(nil)
)

var lineCutNote = fmt.Sprintf(" [line cut at %d bytes]", outputLineCap)

// cutLine ends a line longer than outputLineCap: its head, on a rune
// boundary, then lineCutNote, outputLineCap bytes in all. The result is a
// copy, so it pins no larger buffer the line came from.
func cutLine(b []byte) string {
	return string(runeSafeHead(b[:min(len(b), outputLineCap-len(lineCutNote))])) + lineCutNote
}

// capLine is line, or cutLine's form of it when it is longer than
// outputLineCap.
func capLine(line string) string {
	if len(line) <= outputLineCap {
		return line
	}
	return cutLine([]byte(line[:outputLineCap]))
}

// outputCutNote ends a lineSink's output the drain cut short.
var outputCutNote = fmt.Sprintf(" [output cut: the pipe was still open %s after the process group ended]", outputDrain)

// sinkTailKeep is lineSink's raw tail: twice maxCommandOutput, headroom for
// the blank lines trimming drops and the rune-safe cut.
const sinkTailKeep = 2 * maxCommandOutput

func (s *lineSink) Write(p []byte) (int, error) {
	n := len(p)
	s.heads(p)
	s.raw = keepTail(append(s.raw, p[max(0, len(p)-sinkTailKeep-utf8.UTFMax):]...), sinkTailKeep)
	for len(p) > 0 {
		chunk, rest, ended := bytes.Cut(p, []byte{'\n'})
		p = rest
		switch {
		case s.cutting:
		case len(s.partial)+len(chunk) > outputLineCap:
			s.partial = append(s.partial, chunk[:outputLineCap-len(s.partial)]...)
			s.line(cutLine(s.partial))
			s.cutting = true
		case ended:
			s.partial = append(s.partial, chunk...)
			s.line(string(bytes.TrimSpace(s.partial)))
		default:
			s.partial = append(s.partial, chunk...)
		}
		if ended {
			s.partial, s.cutting = s.partial[:0], false
		}
	}
	return n, nil
}

// cut emits the pending partial line, which the drain left unfinished, with
// outputCutNote, or the note alone, and adds the note to the tail. The line
// stays within outputLineCap, the note included.
func (s *lineSink) cut() error {
	l := ""
	if !s.cutting {
		l = string(runeSafeHead(s.partial[:min(len(s.partial), outputLineCap-len(outputCutNote))]))
	}
	s.partial, s.cutting = s.partial[:0], false
	s.endHead()
	s.raw = keepTail(append(s.raw, outputCutNote...), sinkTailKeep)
	s.line(strings.TrimSpace(l + outputCutNote))
	return nil
}

// Flush emits a final line that has no newline.
func (s *lineSink) Flush() {
	if !s.cutting {
		s.line(strings.TrimSpace(string(s.partial)))
	}
	s.partial, s.cutting = s.partial[:0], false
	s.endHead()
}

// heads feeds p to match a line head at a time.
func (s *lineSink) heads(p []byte) {
	if s.match == nil {
		return
	}
	for {
		i := bytes.IndexAny(p, "\r\n")
		chunk := p
		if i >= 0 {
			chunk = p[:i]
		}
		s.head = append(s.head, chunk[:min(len(chunk), lineHeadCap-len(s.head))]...)
		if i < 0 {
			return
		}
		s.endHead()
		p = p[i+1:]
	}
}

func (s *lineSink) endHead() {
	if s.match != nil && len(s.head) > 0 {
		s.match(string(s.head))
	}
	s.head = s.head[:0]
}

func (s *lineSink) line(l string) {
	if l == "" {
		return
	}
	if s.emit != nil {
		s.emit(l)
	}
}

// tail is the end of the output, for commandFailed.
func (s *lineSink) tail() string { return string(s.raw) }

// runeSafeHead drops a trailing incomplete UTF-8 sequence left by a byte cut.
func runeSafeHead(b []byte) []byte {
	for i := len(b) - 1; i >= 0 && i >= len(b)-utf8.UTFMax; i-- {
		if utf8.RuneStart(b[i]) {
			if !utf8.FullRune(b[i:]) {
				return b[:i]
			}
			break
		}
	}
	return b
}

// captureBuffer keeps a child's stdout up to captureCap; past it, it keeps
// nothing more and records the overflow. Write never fails (see lineSink).
type captureBuffer struct {
	buf  []byte
	over bool
}

var _ io.Writer = (*captureBuffer)(nil)

func (c *captureBuffer) Write(p []byte) (int, error) {
	if !c.over && len(c.buf)+len(p) > captureCap {
		c.over, c.buf = true, nil
	}
	if !c.over {
		c.buf = append(c.buf, p...)
	}
	return len(p), nil
}
