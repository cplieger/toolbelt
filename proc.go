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
)

const (
	// stopGrace is how long a stopped child's process group gets between
	// SIGTERM and SIGKILL: long enough for a package manager to finish a write.
	stopGrace = 2 * time.Minute
	// readStopGrace is the grace of a query that changes no state, so a stop
	// never turns a short query budget into a stopGrace stall.
	readStopGrace = 2 * time.Second
	// outputDrain bounds the read of a child's output once its process group
	// is gone, so a descendant outside the group holding the pipe cannot hold
	// the run, and bounds the wait for a SIGKILLed group to go.
	outputDrain = 2 * time.Second
	// outputLineCap caps one output line; the rest of that line is dropped.
	outputLineCap = 4 << 10
	// captureCap caps a captured stdout; dpkg-query over every installed
	// package prints about 300 KiB.
	captureCap = 32 << 20
	// groupPoll is how often endGroup checks whether a signalled group is gone.
	groupPoll = 50 * time.Millisecond
)

// MarkerEnv is the environment variable every process the engine starts
// carries. Its value names the job (or the run, outside a job) and the
// engine, and a value inherited from the server's environment is replaced.
const MarkerEnv = "TOOLBELT_JOB"

// procIO is where a child's output goes and how long a stop waits.
type procIO struct {
	stdout io.Writer // nil discards
	// stderr nil discards; the same pointer as stdout shares stdout's pipe.
	stderr io.Writer
	grace  time.Duration
}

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

// signalGroup signals every process in group pgid; os.ErrProcessDone means
// the group is gone.
func signalGroup(pgid int, sig syscall.Signal) error {
	err := syscall.Kill(-pgid, sig)
	if errors.Is(err, syscall.ESRCH) {
		return os.ErrProcessDone
	}
	return err
}

// endGroup SIGTERMs group pgid, SIGKILLs what is left at deadline, and
// returns once the group is gone or outputDrain after the SIGKILL. A zombie
// counts as a member until its reaper collects it.
func endGroup(pgid int, deadline time.Time) {
	if errors.Is(signalGroup(pgid, syscall.SIGTERM), os.ErrProcessDone) {
		return
	}
	if waitGroupGone(pgid, deadline) {
		return
	}
	if errors.Is(signalGroup(pgid, syscall.SIGKILL), os.ErrProcessDone) {
		return
	}
	waitGroupGone(pgid, time.Now().Add(outputDrain))
}

// waitGroupGone polls group pgid until it is gone (true) or deadline (false).
func waitGroupGone(pgid int, deadline time.Time) bool {
	tick := time.NewTicker(groupPoll)
	defer tick.Stop()
	for time.Now().Before(deadline) {
		<-tick.C
		if errors.Is(signalGroup(pgid, 0), os.ErrProcessDone) {
			return true
		}
	}
	return false
}

// runOwned runs cmd, which must be built with ctx (exec.CommandContext), in
// its own session and process group with stdin on /dev/null and MarkerEnv
// set from ctx's procScope. On every return, normal exit included, the
// group gets SIGTERM, then SIGKILL once pio.grace has passed (counted from
// the cancel when ctx ended the run), and output is read until the group is
// gone and the pipes idle out (outputDrain). A ctx already done spawns
// nothing and returns ctx.Err(); a run ctx ended returns an error wrapping
// ctx.Err().
func runOwned(ctx context.Context, cmd *exec.Cmd, pio procIO) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	cmd.Env = withMarker(cmd.Env, procScopeFrom(ctx).marker())
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	pipes, err := attachOutput(cmd, pio)
	if err != nil {
		return err
	}
	var cancelledAt time.Time
	cmd.Cancel = func() error {
		cancelledAt = time.Now()
		return signalGroup(cmd.Process.Pid, syscall.SIGTERM)
	}
	cmd.WaitDelay = pio.grace
	err = cmd.Start()
	pipes.closeChildEnds()
	if err != nil {
		pipes.closeAll()
		return err
	}
	pipes.copy()
	werr := cmd.Wait() // cancelledAt is set before Wait returns
	deadline := time.Now().Add(pio.grace)
	if !cancelledAt.IsZero() {
		deadline = cancelledAt.Add(pio.grace)
	}
	endGroup(cmd.Process.Pid, deadline)
	copyErr := pipes.drain()
	if cerr := ctx.Err(); cerr != nil && werr != nil && !errors.Is(werr, cerr) {
		return fmt.Errorf("%w: %w", cerr, werr)
	}
	if werr != nil {
		return werr
	}
	return copyErr
}

// outPipe copies one pipe's read end into w.
type outPipe struct {
	r, w *os.File
	dst  io.Writer
	done chan error
}

type outPipes []*outPipe

// attachOutput gives cmd one pipe per distinct non-nil writer of pio. The
// child gets *os.File write ends, so exec starts no copy goroutine of its own
// and WaitDelay never cuts output.
func attachOutput(cmd *exec.Cmd, pio procIO) (outPipes, error) {
	var pipes outPipes
	open := func(dst io.Writer) (*os.File, error) {
		if dst == nil {
			return nil, nil
		}
		r, w, err := os.Pipe()
		if err != nil {
			pipes.closeAll()
			return nil, err
		}
		pipes = append(pipes, &outPipe{r: r, w: w, dst: dst, done: make(chan error, 1)})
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
		go func() { p.done <- copyOut(p.dst, p.r) }()
	}
}

// drain lets each copy read for outputDrain more, joins it, and returns the
// first write error.
func (ps outPipes) drain() error {
	var first error
	for _, p := range ps {
		_ = p.r.SetReadDeadline(time.Now().Add(outputDrain))
		if err := <-p.done; err != nil && first == nil {
			first = err
		}
		_ = p.r.Close()
	}
	return first
}

// copyOut copies r into dst until EOF or the read deadline. After a write
// error it keeps reading into nothing, so a child is never blocked on a full
// pipe, and returns that error.
func copyOut(dst io.Writer, r *os.File) error {
	buf := make([]byte, 32<<10)
	var werr error
	for {
		n, err := r.Read(buf)
		if n > 0 && werr == nil {
			if _, werr = dst.Write(buf[:n]); werr != nil {
				werr = fmt.Errorf("writing command output: %w", werr)
			}
		}
		if err != nil {
			return werr
		}
	}
}

// lineSink is an io.Writer that splits a child's output into lines: emit
// gets each line trimmed of surrounding space, blank ones dropped, match (optional)
// sees the same lines, and tail keeps the end of the raw output. A line over
// outputLineCap is emitted cut, with a note, and the rest of it is dropped,
// so output with no newline stays bounded. Write never fails, so copyOut
// never stops reading the child's pipe. Call Flush once the run has returned.
type lineSink struct {
	emit    func(string)
	match   func(string)
	partial []byte
	raw     []byte
	cutting bool // dropping the rest of a line already emitted cut
}

var _ io.Writer = (*lineSink)(nil)

var lineCutNote = fmt.Sprintf(" [line cut at %d bytes]", outputLineCap)

func (s *lineSink) Write(p []byte) (int, error) {
	n := len(p)
	// Twice the cap: headroom for the blank lines trimming drops and the rune-safe cut.
	const keep = 2 * maxCommandOutput
	s.raw = keepTail(append(s.raw, p[max(0, len(p)-keep-utf8.UTFMax):]...), keep)
	for len(p) > 0 {
		chunk, rest, ended := bytes.Cut(p, []byte{'\n'})
		p = rest
		switch {
		case s.cutting:
		case len(s.partial)+len(chunk) > outputLineCap:
			s.partial = append(s.partial, chunk[:outputLineCap-len(s.partial)]...)
			s.line(string(runeSafeHead(s.partial)) + lineCutNote)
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

// Flush emits a final line that has no newline.
func (s *lineSink) Flush() {
	if !s.cutting {
		s.line(strings.TrimSpace(string(s.partial)))
	}
	s.partial, s.cutting = s.partial[:0], false
}

func (s *lineSink) line(l string) {
	if l == "" {
		return
	}
	if s.emit != nil {
		s.emit(l)
	}
	if s.match != nil {
		s.match(l)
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
