package toolbelt

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"sync"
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
	// the longest diagnostic matched (dpkgInterrupted's, about 100 bytes).
	lineHeadCap = 256
	// captureCap caps a captured stdout; dpkg-query over every installed
	// package prints about 300 KiB.
	captureCap = 32 << 20
	// groupPoll is how often endGroup checks whether a group is gone.
	groupPoll = 50 * time.Millisecond
)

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

// killSwitch ends the stop grace of the runs whose ctx carries it (withKill):
// after fire no run spawns, and each running one's cleanup owner sends its
// group SIGKILL at once, the owner being the one that knows the leader is
// still unreaped. fire returns once every run has sent it or returned.
type killSwitch struct {
	fired  chan struct{}
	unsent sync.WaitGroup // armed runs that have not sent their SIGKILL or returned
	mu     sync.Mutex     // orders arm's Add before fire's Wait
}

func newKillSwitch() *killSwitch { return &killSwitch{fired: make(chan struct{})} }

// noKill is the switch of a run whose ctx carries none; it never fires.
var noKill = newKillSwitch()

type killKey struct{}

func withKill(ctx context.Context, k *killSwitch) context.Context {
	return context.WithValue(ctx, killKey{}, k)
}

func killFrom(ctx context.Context) *killSwitch {
	if k, ok := ctx.Value(killKey{}).(*killSwitch); ok {
		return k
	}
	return noKill
}

// arm counts a run about to spawn and returns the call that uncounts it,
// which later calls ignore; false once fire has run.
func (k *killSwitch) arm() (func(), bool) {
	k.mu.Lock()
	defer k.mu.Unlock()
	select {
	case <-k.fired:
		return nil, false
	default:
	}
	k.unsent.Add(1)
	return sync.OnceFunc(k.unsent.Done), true
}

// fire ends every armed run's grace and waits for each to send its group
// SIGKILL or return; a later call only waits.
func (k *killSwitch) fire() {
	k.mu.Lock()
	select {
	case <-k.fired:
	default:
		close(k.fired)
	}
	k.mu.Unlock()
	k.unsent.Wait()
}

// sysKill is kill(2); a test replaces it to watch which signals are sent.
var sysKill = syscall.Kill

// sysWaitid is waitid(P_PID, pid, WEXITED|WNOWAIT); a test replaces it to
// make the watch fail.
var sysWaitid = func(pid int) syscall.Errno {
	var info [128]byte // siginfo_t
	_, _, errno := syscall.Syscall6(syscall.SYS_WAITID, 1 /* P_PID */, uintptr(pid),
		uintptr(unsafe.Pointer(&info)), syscall.WEXITED|syscall.WNOWAIT, 0, 0)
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
			if errno := wait(pid); errno != syscall.EINTR {
				if errno != 0 {
					ch <- os.NewSyscallError("waitid", errno)
				} else {
					ch <- nil
				}
				return
			}
		}
	}()
	return ch
}

// errGroupOutlived is endGroup's error when a member outlives SIGKILL.
var errGroupOutlived = errors.New("outlived SIGKILL")

// ownedGroup is the process group a run's leader, pgid, leads; the leader
// stays unreaped while it is signalled (leaderExit).
type ownedGroup struct {
	exited <-chan error
	// kill ends the grace early (killSwitch); killSent, when set, is called
	// once the group SIGKILL is sent.
	kill     <-chan struct{}
	killSent func()
	// failed is leaderExit's error. Under ECHILD another waiter reaped the
	// leader, so pgid may name a new group; any other failure leaves the
	// leader unreaped and pgid ours, with its exit unseen.
	failed     error
	pgid       int
	leaderGone bool
}

// endGroup starts the group's shutdown once, when the leader exits, ctx ends,
// kill closes or leaderExit fails: group SIGTERM, or under stopLeader with the
// leader running its SIGINT and group SIGTERM once it exits; then group SIGKILL
// at grace, or once kill closes, unless the group is seen gone, then
// outputDrain for the group to go. It returns whether the leader exited, so
// cmd.Wait will not block, and an error naming any process left (wrapping
// syscall.EPERM when it may not be signalled) or leaderExit's failure. After
// ECHILD nothing is signalled.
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
	if gone, err := g.waitGone(killAt, g.kill); gone || err != nil {
		return g.leaderGone, err
	}
	if err := g.killGroup(); err != nil {
		return g.leaderGone, err
	}
	if g.failed != nil {
		return false, fmt.Errorf("process group %d: watching the leader: %w", g.pgid, g.failed)
	}
	if gone, err := g.waitGone(time.Now().Add(outputDrain), nil); gone || err != nil {
		return g.leaderGone, err
	}
	return g.leaderGone, g.survivors()
}

// killGroup sends the group SIGKILL, then reports it sent (killSent).
func (g *ownedGroup) killGroup() error {
	err := g.signal(-g.pgid, syscall.SIGKILL)
	if g.killSent != nil {
		g.killSent()
	}
	return err
}

// signal sends sig to target, the group (-pgid) or its leader (pgid), after
// recording a report leaderExit queued, which a select won by a timer or ctx
// can leave; after ECHILD it sends nothing. The unreaped leader keeps both
// targets present, so ESRCH means the group is gone; EPERM means no target
// may be signalled, and survivors reports which.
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

// awaitStart waits until leaderExit reports, ctx ends or kill closes. A
// report queued when ctx or kill won still decides how the shutdown starts.
func (g *ownedGroup) awaitStart(ctx context.Context) error {
	select {
	case err := <-g.exited:
		return g.exit(err)
	case <-ctx.Done():
	case <-g.kill:
	}
	return g.observe()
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

// interruptLeader sends the leader SIGINT and waits until it exits, deadline
// or g.kill closes.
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
	case <-g.kill:
	}
	return nil
}

// exit records leaderExit's report, nil when the leader exited, and returns
// only an ECHILD failure: the shutdown goes on past any other.
func (g *ownedGroup) exit(err error) error {
	if err == nil {
		g.leaderGone = true
		return nil
	}
	g.failed = err
	if errors.Is(err, syscall.ECHILD) {
		return err
	}
	return nil
}

// waitGone polls until the leader has exited and a scan finds no live member
// (true), or deadline or kill closing (false); a closed kill wins over a scan,
// so the group is signalled while the unreaped leader still pins its number.
// A failed scan, or one that saw a process vanish, is no proof the group is
// gone.
func (g *ownedGroup) waitGone(deadline time.Time, kill <-chan struct{}) (bool, error) {
	tick := time.NewTicker(groupPoll)
	defer tick.Stop()
	timer := time.NewTimer(time.Until(deadline))
	defer timer.Stop()
	for {
		select {
		case <-kill:
			return false, nil
		default:
		}
		if g.leaderGone && groupGone(g.pgid) {
			return true, nil
		}
		select {
		case err := <-g.exited:
			if g.exit(err) != nil {
				return false, err
			}
		case <-tick.C:
		case <-timer.C:
			return false, nil
		case <-kill:
			return false, nil
		}
	}
}

// scanTries is how many scans in a row groupGone takes while each sees only
// another process vanish, which on a busy host is about every other scan.
const scanTries = 5

// groupGone reports whether a scan proves group pgid has no live member: one
// that fails, finds a member or sees a process vanish proves nothing, and
// only the last is taken again at once.
func groupGone(pgid int) bool {
	for range scanTries {
		members, vanished, err := groupMembers(pgid)
		if err != nil || len(members) > 0 {
			return false
		}
		if !vanished {
			return true
		}
	}
	return false
}

// survivors is the error naming the processes still in the group.
func (g *ownedGroup) survivors() error {
	left, _, err := groupMembers(g.pgid)
	if err != nil {
		return fmt.Errorf("process group %d: %w", g.pgid, err)
	}
	if !g.leaderGone {
		left = append([]int{g.pgid}, left...)
	}
	if len(left) == 0 { // every scan saw a process vanish (groupMembers)
		return fmt.Errorf("process group %d: no scan proved it gone, a process exiting during each: %w", g.pgid, errGroupOutlived)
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

// procRoot is where groupMembers reads processes; a test replaces it.
var procRoot = "/proc"

// groupMembers lists the live processes in group pgid other than its
// leader; a zombie whose threads have all exited is dead and not listed.
// Doubt fails the scan: a stat that cannot be read or parsed, or a zombie of
// the group whose threads cannot be counted. vanished reports a process that
// exited since the listing, which may have forked a member the listing
// missed, so the pass proves no group gone.
func groupMembers(pgid int) (out []int, vanished bool, err error) {
	ents, err := os.ReadDir(procRoot)
	if err != nil {
		return nil, false, err
	}
	for _, e := range ents {
		pid, err := strconv.Atoi(e.Name())
		if err != nil || pid == pgid {
			continue
		}
		live, gone, err := liveMember(procRoot+"/"+e.Name(), pgid)
		switch {
		case err != nil:
			return nil, false, err
		case gone:
			vanished = true
		case live:
			out = append(out, pid)
		}
	}
	return out, vanished, nil
}

// liveMember reports whether the process at dir, a /proc entry, is a live
// member of group pgid, or gone when it exited since the listing.
func liveMember(dir string, pgid int) (live, gone bool, err error) {
	b, err := os.ReadFile(dir + "/stat")
	if errors.Is(err, fs.ErrNotExist) || errors.Is(err, syscall.ESRCH) {
		return false, true, nil
	}
	if err != nil {
		return false, false, err
	}
	state, g, err := statGroup(b)
	if err != nil {
		return false, false, fmt.Errorf("%s/stat: %w", dir, err)
	}
	if g != pgid || state == "X" {
		return false, false, nil
	}
	if state != "Z" {
		return true, false, nil
	}
	// A dead thread-group leader stays a zombie while its other threads
	// run, each listed beside it under task/.
	tasks, err := os.ReadDir(dir + "/task")
	if err != nil {
		return false, false, err
	}
	return len(tasks) > 1, false, nil
}

// statGroup is the state and process group a /proc/<pid>/stat names.
func statGroup(stat []byte) (state string, pgrp int, err error) {
	// Fields after the parenthesised name: state, ppid, pgrp.
	i := bytes.LastIndexByte(stat, ')')
	f := strings.Fields(string(stat[i+1:]))
	if len(f) < 3 {
		return "", 0, errors.New("no process group field")
	}
	pgrp, err = strconv.Atoi(f[2])
	return f[0], pgrp, err
}

// runOwned runs cmd, built with ctx (exec.CommandContext), in its own session
// and process group with stdin on /dev/null. On every return, a panic
// included, the group is ended (ownedGroup.endGroup), the leader reaped once
// and the output pipes closed; ctx's killSwitch (withKill) cuts the grace
// short. A done ctx spawns nothing and returns ctx.Err(), a fired switch
// ErrShuttingDown; a ctx ending before runOwned returns makes the error wrap
// ctx.Err(). A process left in the group fails the run, and so does a leader
// whose exit is unseen, which a goroutine then reaps.
func runOwned(ctx context.Context, cmd *exec.Cmd, pio procIO) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	kill := killFrom(ctx)
	killSent, armed := kill.arm()
	if !armed {
		return ErrShuttingDown
	}
	defer killSent()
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
	g := &ownedGroup{
		pgid: cmd.Process.Pid, exited: leaderExit(cmd.Process.Pid),
		kill: kill.fired, killSent: killSent,
	}
	ended := false
	defer func() {
		pipes.closeAll()
		if !ended { // a panic: the leader is unreaped, so pgid is still ours
			_ = g.signal(-g.pgid, syscall.SIGKILL)
			go func() { _ = cmd.Wait() }()
		}
	}()
	pipes.copy()
	exited, gerr := g.endGroup(ctx, pio.grace, pio.stop)
	ended = true
	var werr error
	if exited {
		werr = cmd.Wait()
	} else {
		werr = ctx.Err() // gerr says why the leader's exit is unseen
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
			if _, werr = dst.Write(buf[:n]); werr != nil {
				werr = fmt.Errorf("writing command output: %w", werr)
			}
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
