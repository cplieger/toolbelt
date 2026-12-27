package toolbelt

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/cplieger/go/textsafe"
	"github.com/cplieger/toolbelt/v3/internal/oserr"
)

// A language server can answer --version and still be unable to serve, as
// typescript-language-server is beside TypeScript 7. So each one an app names a
// command for is started once and asked to initialize, as an editor does first.

// lspAnswerWait is how long a server may take. Silence after it is no verdict:
// a busy host can be slow, and a false alarm sends a person after nothing.
// A package var so a test need not wait for it.
var lspAnswerWait = time.Minute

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

func (c *serverChecks) set(name string, v serverCheck) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.byName == nil {
		c.byName = map[string]serverCheck{}
	}
	c.byName[name] = v
}

// checkServers asks each installed language server whose own version, or that
// of a tool it needs, changed since it was last asked. It runs on the job
// worker, one server after the other, and changes no tool.
func (e *Engine) checkServers(ctx context.Context, output func(string)) {
	m, err := e.store.LoadManifest()
	if err != nil {
		return
	}
	st, err := e.store.State()
	if err != nil {
		return
	}
	c := e.cat()
	if ctx.Err() != nil {
		return
	}
	for _, name := range slices.Sorted(maps.Keys(m.Tools)) {
		t := m.Tools[name]
		entry, ok := c.Lookup(name)
		if !ok || t.Disabled || len(entry.LspCommand) == 0 || entry.Source != t.Source || st.Tools[name].InstalledVersion == "" {
			continue
		}
		of := []string{st.Tools[name].InstalledVersion}
		for _, dep := range depsOf(name, &t, c.Backends) {
			of = append(of, dep+"@"+st.Tools[dep].InstalledVersion)
		}
		v := serverCheck{of: strings.Join(append(of, entry.LspCommand...), "\x00")}
		if e.servers.get(name).of == v.of {
			continue
		}
		why, answered := e.askServer(ctx, entry.LspCommand)
		if ctx.Err() != nil {
			return
		}
		switch v.why = why; {
		case !answered:
			e.log.Warn("toolbelt: a language server did not answer in time, which says nothing about it", "tool", name, "waited", lspAnswerWait)
		case why != "":
			output(fmt.Sprintf("warning: %s is installed but cannot serve as a language server: %s", name, why))
			e.log.Warn("toolbelt: an installed language server cannot serve", "tool", name, "reason", why)
		}
		e.servers.set(name, v)
	}
}

// askServer starts command, a name in bin/ and its arguments, and reports why
// it cannot serve, "" when it can. answered is false when it said nothing
// within lspAnswerWait.
func (e *Engine) askServer(ctx context.Context, command []string) (why string, answered bool) {
	dir, err := os.MkdirTemp("", "toolbelt-lsp-*")
	if err != nil {
		return "", false
	}
	defer os.RemoveAll(dir)
	// The request is in the pipe before the start, and the write end stays open:
	// a server ends when its input does.
	in, ask, err := os.Pipe()
	if err != nil {
		return "", false
	}
	defer in.Close()
	defer ask.Close()
	if _, err = fmt.Fprintf(ask, "Content-Length: %d\r\n\r\n%s", len(lspInitialize), lspInitialize); err != nil {
		return "", false
	}

	wctx, done := context.WithTimeout(ctx, lspAnswerWait)
	defer done()
	// #nosec G204 -- a command of the app's own catalog files, by its name in bin/
	cmd := exec.CommandContext(wctx, filepath.Join(e.binDir(), command[0]), command[1:]...)
	cmd.Dir, cmd.Env, cmd.Stdin = dir, e.inst.pmEnv(), in
	reply := &lspReply{done: done}
	var said cappedBuffer
	err = runOwned(wctx, cmd, procIO{stdout: reply, stderr: &said, grace: probeGrace})
	switch {
	case reply.got:
		return e.serverWords(reply.err), true
	case wctx.Err() != nil:
		return "", false
	}
	return "it ended without an answer: " + cmp.Or(e.serverWords(firstLine(said.String())), oserr.Reduce(err).Error()), true
}

// serverWords is what a server said as one line without the tools folder's
// path.
func (e *Engine) serverWords(said string) string {
	line := textsafe.SanitizeSingleLine(strings.ReplaceAll(said, e.toolsDir, "ToolsDir"))
	if len(line) > lspWordsCap {
		line = strings.ToValidUTF8(line[:lspWordsCap], "") + "..."
	}
	return line
}

// lspReply reads a server's messages up to the answer to request 1 and calls
// done there. Each is a header with Content-Length, an empty line and the body
// (https://microsoft.github.io/language-server-protocol/specifications/lsp/3.17/specification/#baseProtocol).
type lspReply struct {
	done func()
	err  string // the answer's error message, "" for a result
	buf  bytes.Buffer
	got  bool
}

func (r *lspReply) Write(p []byte) (int, error) {
	if r.got || r.buf.Len() > lspOutputCap {
		return len(p), nil
	}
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
		r.read(rest[:n])
		r.buf.Next(len(head) + 4 + n)
	}
	return len(p), nil
}

// contentLength is the length a message's header names, 0 for none.
func contentLength(head []byte) int {
	for line := range bytes.Lines(head) {
		name, value, _ := bytes.Cut(line, []byte(":"))
		if strings.EqualFold(string(bytes.TrimSpace(name)), "Content-Length") {
			n, _ := strconv.Atoi(string(bytes.TrimSpace(value)))
			return max(n, 0)
		}
	}
	return 0
}

func (r *lspReply) read(body []byte) {
	var msg struct {
		Error *struct {
			Message string `json:"message"`
		} `json:"error"`
		Method string          `json:"method"`
		ID     json.RawMessage `json:"id"`
	}
	if json.Unmarshal(body, &msg) != nil || msg.Method != "" || string(msg.ID) != "1" {
		return
	}
	r.got = true
	if msg.Error != nil {
		r.err = cmp.Or(msg.Error.Message, "it answered with an error")
	}
	r.done()
}
