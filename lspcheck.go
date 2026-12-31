package toolbelt

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/cplieger/go/core/textsafe"
	"github.com/cplieger/toolbelt/v3/internal/oserr"
)

// A language server can answer --version and still be unable to serve, as
// typescript-language-server is beside TypeScript 7. So each one an app names a
// command for is started once and asked to initialize, as an editor does first.

// lspAnswerWait is how long the servers of one job may take together, since a
// person's install can wait behind it. Silence after it is no
// verdict: a busy host can be slow, and a false alarm sends a person after
// nothing. A package var so a test need not wait for it.
var lspAnswerWait = 30 * time.Second

// lspOutputCap bounds what one server may send before its answer.
const lspOutputCap = 8 << 20

// lspWordsCap bounds the server's own words in a verdict.
const lspWordsCap = 300

const lspInitialize = `{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"processId":null,"rootUri":null,"capabilities":{}}}`

// serverChecks keeps the last verdict on each language server in memory alone,
// so every start looks once more.
type serverChecks struct {
	byName map[string]serverCheck
	mu     sync.Mutex
}

// serverCheck is one verdict: what the server was built of when it was asked,
// and why it could not serve, "" when it could or did not say.
type serverCheck struct {
	of  string
	why string
}

func (c *serverChecks) get(name string) serverCheck {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.byName[name]
}

func (c *serverChecks) forget(name string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	delete(c.byName, name)
}

func (c *serverChecks) set(name string, v serverCheck) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.byName == nil {
		c.byName = map[string]serverCheck{}
	}
	c.byName[name] = v
}

// queueServerCheck queues a job of its own for checkServers, when there is a
// server to ask: what waits for an install does not wait for that.
func (e *Engine) queueServerCheck() {
	ask, err := e.anyServerToAsk()
	if ask {
		_, err = e.queue.Enqueue(JobKindCheckServers, nil)
	}
	if err != nil && !errors.Is(err, ErrShuttingDown) {
		e.log.Warn("tools.server_check.not_queued", "detail", "The check of the language servers could not start.", "reason", err)
	}
}

func (e *Engine) anyServerToAsk() (bool, error) {
	m, st, err := e.serverRows()
	if err != nil {
		return false, err
	}
	for name := range m.Tools {
		if command, _ := e.serverToAsk(name, m, &st); len(command) > 0 {
			return true, nil
		}
	}
	return false, nil
}

func (e *Engine) serverRows() (*Manifest, State, error) {
	m, err := e.store.LoadManifest()
	if err != nil {
		return nil, State{}, err
	}
	st, err := e.store.State()
	return m, st, err
}

// checkServers asks each installed language server that was itself installed, or
// has a tool it needs that was, since it was last asked. It runs on the job
// worker, one server after the other, and changes no tool.
func (e *Engine) checkServers(ctx context.Context, output func(string)) error {
	m, st, err := e.serverRows()
	if err != nil {
		return err
	}
	wait, cancel := context.WithTimeout(ctx, lspAnswerWait)
	defer cancel()
	first := true
	for _, name := range slices.Sorted(maps.Keys(m.Tools)) {
		command, v := e.serverToAsk(name, m, &st)
		if len(command) == 0 {
			continue
		}
		why, answered, err := e.askServer(wait, command)
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if err == nil && !answered && !first {
			// A server that had only what the ones before it left of the wait is
			// asked by a job after this one, which has their verdicts.
			e.queueServerCheck()
			return nil
		}
		if err != nil {
			e.log.Warn("tools.server_check.failed", "detail", "A language server could not be checked.", "tool", name, "reason", err)
			e.servers.forget(name)
			continue
		}
		// Only a verdict ends the first turn: a job that is queued for the rest then
		// finds fewer to ask, so the last one comes.
		first = false
		v.why = why
		e.servers.set(name, v)
		e.tellServer(name, why, answered, output)
	}
	return nil
}

// tellServer reports a server that cannot serve or did not say. The log gets
// none of its words, which can hold whatever the server was given.
func (e *Engine) tellServer(name, why string, answered bool, output func(string)) {
	switch {
	case !answered:
		e.log.Warn("tools.server_check.timed_out", "detail", "A language server did not answer in time, which does not mean that it is broken.", "tool", name, "waited", lspAnswerWait)
	case why != "":
		output(fmt.Sprintf("warning: %s is installed but cannot serve as a language server: %s", name, why))
		e.log.Warn("tools.server.unusable", "detail", "An installed language server does not work, and its row among the installed tools and the output of the job say why.", "tool", name)
	}
}

// serverToAsk is the command that starts name as a language server, and the
// verdict to fill in, or no command when there is nothing to ask.
func (e *Engine) serverToAsk(name string, m *Manifest, st *State) ([]string, serverCheck) {
	c, t := e.cat(), m.Tools[name]
	command := c.lspCommand(name, &t)
	if len(command) == 0 || st.Tools[name].InstalledVersion == "" {
		return nil, serverCheck{}
	}
	v := serverCheck{of: builtOf(append([]string{name}, depsOf(name, &t, c.Backends)...), st, command)}
	if e.servers.get(name).of == v.of {
		return nil, serverCheck{}
	}
	return command, v
}

// lspCommand is what starts name's row t as a language server, nil for none.
// An apt: tool has no command in bin/.
func (c *Catalog) lspCommand(name string, t *Tool) []string {
	entry, ok := c.Lookup(name)
	if !ok || t.Disabled || entry.Source != t.Source || sourceKind(t.Source) == SourceApt {
		return nil
	}
	return entry.LspCommand
}

// builtOf tells one install of a server from another: which tools it stands on,
// when each was installed, and how it is started.
func builtOf(tools []string, st *State, command []string) string {
	var of []string
	for _, n := range tools {
		s := st.Tools[n]
		of = append(of, n, s.InstalledVersion, s.InstalledAt.String())
	}
	return strings.Join(append(of, command...), "\x00")
}

// askServer starts command, a name in bin/ and its arguments, and reports why
// it cannot serve, "" when it can. answered is false when it said nothing
// before ctx's deadline. err is a failure to ask, which says nothing about it.
func (e *Engine) askServer(ctx context.Context, command []string) (why string, answered bool, err error) {
	dir, err := os.MkdirTemp("", "toolbelt-lsp-*")
	if err != nil {
		return "", false, oserr.Failure("create an empty folder", err)
	}
	defer func() {
		if rerr := os.RemoveAll(dir); rerr != nil {
			e.log.Warn("tools.server_check.folder_not_removed", "detail", "The temporary folder of a check could not be deleted.", "reason", oserr.Reduce(rerr))
		}
	}()
	// The request is in the pipe before the start, and the write end stays open:
	// a server ends when its input does.
	in, ask, err := os.Pipe()
	if err != nil {
		return "", false, oserr.Failure("open a pipe", err)
	}
	defer in.Close()
	defer ask.Close()
	if _, err = fmt.Fprintf(ask, "Content-Length: %d\r\n\r\n%s", len(lspInitialize), lspInitialize); err != nil {
		return "", false, oserr.Failure("write the request", err)
	}

	wctx, done := context.WithCancel(ctx)
	defer done()
	// #nosec G204 -- a command of the app's own catalog files, by its name in bin/
	cmd := exec.CommandContext(wctx, filepath.Join(e.binDir(), command[0]), command[1:]...)
	cmd.Dir, cmd.Stdin = dir, in
	// A server that is stopped leaves its own temporary files behind.
	cmd.Env = append(e.inst.pmEnv(), "TMPDIR="+dir)
	reply := &lspReply{done: done}
	var said bothEnds
	err = runOwned(wctx, cmd, procIO{stdout: reply, stderr: &said, grace: probeGrace})
	switch {
	// First, since a server can still answer while it is being stopped.
	case errors.Is(wctx.Err(), context.DeadlineExceeded):
		return "", false, nil
	case reply.got:
		if why = e.serverWords(reply.err); why == "" && reply.failed {
			why = "it answered with an error"
		}
		return why, true, nil
	case wctx.Err() != nil:
		return "", false, wctx.Err()
	case !saysSomething(err):
		return "", false, oserr.Failure("start "+command[0], err)
	}
	why = "it ended without an answer"
	if words := e.serverWords(said.String()); words != "" {
		why += ": " + words
	} else if err != nil {
		why += ": " + oserr.Reduce(err).Error()
	}
	return why, true, nil
}

// faultSignals end a program for a fault of its own; any other signal was sent
// to it.
var faultSignals = []syscall.Signal{syscall.SIGABRT, syscall.SIGBUS, syscall.SIGFPE, syscall.SIGILL, syscall.SIGSEGV, syscall.SIGSYS, syscall.SIGTRAP}

// saysSomething reports whether err, how a program's run ended, is about the
// program: its own end, or a file that is missing or no program. A host out of
// memory or file handles is not.
func saysSomething(err error) bool {
	if exit, ok := errors.AsType[*exec.ExitError](err); ok {
		status, ok := exit.Sys().(syscall.WaitStatus)
		return !ok || !status.Signaled() || slices.Contains(faultSignals, status.Signal())
	}
	return err == nil || errors.Is(err, fs.ErrNotExist) || errors.Is(err, fs.ErrPermission) || errors.Is(err, syscall.ENOEXEC)
}

// serverWords is what a server said, on one line and without the tools folder's
// path. A long text keeps its start and its end: Node names the cause first,
// Python last.
func (e *Engine) serverWords(said string) string {
	words := textsafe.SanitizeSingleLine(strings.TrimSpace(strings.ReplaceAll(said, e.toolsDir, "ToolsDir")))
	if len(words) <= lspWordsCap {
		return words
	}
	return textsafe.CapBytes(words, lspWordsCap/2) + " ... " + textsafe.CapBytesTail(words, lspWordsCap/2)
}

// bothEnds keeps the first and the last lspWordsCap bytes written to it, which
// is all that serverWords shows.
type bothEnds struct{ head, tail []byte }

func (b *bothEnds) Write(p []byte) (int, error) {
	n := len(p)
	if room := lspWordsCap - len(b.head); room > 0 {
		b.head = append(b.head, p[:min(room, len(p))]...)
		p = p[min(room, len(p)):]
	}
	b.tail = keepTail(append(b.tail, p...), lspWordsCap)
	return n, nil
}

func (b *bothEnds) String() string { return string(b.head) + string(b.tail) }

// lspReply reads a server's messages up to the answer to request 1 and calls
// done there. Each is a header with Content-Length, an empty line and the body
// (https://microsoft.github.io/language-server-protocol/specifications/lsp/3.17/specification/#baseProtocol).
type lspReply struct {
	done func()
	err  string // the answer's error message
	buf  bytes.Buffer
	read int
	got  bool
	// failed is an answer with an error, its message empty or not.
	failed bool
}

func (r *lspReply) Write(p []byte) (int, error) {
	if r.got || r.read+len(p) > lspOutputCap {
		return len(p), nil
	}
	r.read += len(p)
	r.buf.Write(p)
	for !r.got {
		head, rest, ok := bytes.Cut(r.buf.Bytes(), []byte("\r\n\r\n"))
		if !ok {
			break
		}
		n := contentLength(head)
		if len(rest) < n {
			break
		}
		r.take(rest[:n])
		r.buf.Next(len(head) + 4 + n)
	}
	return len(p), nil
}

// contentLength is the length a message's header names, 0 for none. It is
// looked for anywhere, since a server can print a banner before its first
// message and end it without a line break.
func contentLength(head []byte) int {
	_, after, _ := bytes.CutLast(bytes.ToLower(head), []byte("content-length:"))
	value, _, _ := bytes.Cut(after, []byte("\n"))
	n, _ := strconv.Atoi(string(bytes.TrimSpace(value)))
	return max(n, 0)
}

// take reads one message. Only a response to request 1 with a result, null
// included, or an error is the answer.
func (r *lspReply) take(body []byte) {
	var msg struct {
		Error *struct {
			Message string `json:"message"`
		} `json:"error"`
		Method string          `json:"method"`
		ID     json.RawMessage `json:"id"`
		Result json.RawMessage `json:"result"`
	}
	if json.Unmarshal(body, &msg) != nil || msg.Method != "" || string(msg.ID) != "1" || (msg.Result == nil && msg.Error == nil) {
		return
	}
	r.got = true
	if msg.Error != nil {
		r.err, r.failed = msg.Error.Message, true
	}
	r.done()
}
