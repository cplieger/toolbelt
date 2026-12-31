package toolbelt

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/cplieger/go/core/pathinside"
	"github.com/cplieger/go/core/textsafe"
	"github.com/cplieger/go/keyenc"
	"github.com/cplieger/toolbelt/v3/internal/oserr"
)

// probeTimeout bounds one probe execution: generous enough for a
// JVM-class tool's cold start on a loaded volume (the verdict is cached
// per binary, so an install pays for it and a read does not), short
// enough that a wedged tool cannot stall an inventory read.
// probeGrace is the probe's stop grace, runOwned's time from the group
// SIGTERM to its SIGKILL, kept short because a version probe writes nothing.
const (
	probeTimeout = 10 * time.Second
	probeGrace   = 2 * time.Second
)

// probeOutputCap bounds how much of a probe's output is buffered. Version
// banners are bytes; a tool that ignores its arguments and streams must
// not be able to grow the engine's heap.
const probeOutputCap = 64 << 10

// exitCouldNotExecute is an exit status that is NOT an answer: 127
// means the dynamic loader, shell, or shebang never ran `main` (missing
// shared library, unresolvable interpreter), so it carries no claim
// about the tool. exitCannotRun is a shell's for a file it may not run or
// that is for another processor. couldNotExecute adds the statuses of a
// program that died. Every other non-zero status is graded as an answer
// (a tool that rejects --version still proved it can execute).
// Measured cost of missing this distinction: a Node.js missing
// libatomic.so.1 probed clean and every npm tool behind it then failed
// naming the wrong tool.
const (
	exitCannotRun       = 126
	exitCouldNotExecute = 127
)

// errProbeTimeout marks a probe that did not answer in probeTimeout. The
// verdict is not cached: a loaded host can slow a healthy tool past it.
var errProbeTimeout = errors.New("probe did not answer")

// errCannotExecute marks a probe run that failed without an exit status of
// its own: the operating system refused to start it, a signal killed it, or
// the run's cleanup or output drain failed.
var errCannotExecute = errors.New("cannot execute")

// defaultVersionArgs is what the probe runs when a definition declares
// no version-reporting shape. It is deliberately NOT an empty argument
// list: language servers (gopls, tsserver, pyright-langserver) start a
// server and block forever when run bare, whereas --version makes
// essentially every CLI exit, and a tool that does not support the flag
// still exits — which is all the exec-only probe asserts.
var defaultVersionArgs = []string{"--version"}

// probeOp is the operation a probe's outputError names.
const probeOp = "probe"

// Probe modes: what a probe actually established about an install.
const (
	// probeModeVersion: the tool ran and reported the recorded version
	// (the definition declared its version-reporting shape).
	probeModeVersion = "exec+version"
	// probeModeExec: the tool ran and answered, but no version shape is
	// declared, so the installed version itself stays unproven.
	probeModeExec = "exec"
	// probeModePresence: the recorded bin cannot be executed at all (not
	// a regular executable file), so only presence was checked. Logged,
	// never presented as verified.
	probeModePresence = "presence"
	// probeModePackage: an npm package that ships no bin, checked
	// against the version in its installed package.json.
	probeModePackage = "package"
)

// probeVerdict is what one probe established.
type probeVerdict struct {
	// failure is set when Reason quotes a child's output: the failure as
	// the logger may see it, carried into the install check's error.
	failure *outputError
	// Mode is the strongest check that actually ran (probeMode*).
	Mode string
	// Reason explains a failure or a downgrade, for the stored status.
	Reason string
	// LogReason replaces Reason in the log line when Reason quotes the
	// probed binary's own output, which the process logger never receives.
	LogReason string
	// exit is the status the program answered with.
	exit int
	// refused is an answer that names the argument it was given, as a program
	// does that does not know it.
	refused bool
	// OK is the install-detection answer: true = installed, false =
	// reinstall.
	OK bool
	// unsure marks a failure that can be the machine's: no answer in time, no room
	// to start the program, or a kill from outside. It is not cached.
	unsure bool
}

// probeCache memoizes exec probes so Inventory, which a settings UI polls,
// does not spawn a subprocess per tool per call. Presence and a pip: venv's
// interpreter are re-checked on every probe, so a deleted file shows at once.
// The exec verdict is keyed by the probe target's fileIdentity, the recorded
// version, the declared version args and, for a pip: venv, its resolved
// interpreter's fileIdentity, so a reinstall, relink, version bump or
// interpreter change invalidates it without a TTL.
type probeCache struct {
	entries map[string]probeCacheEntry
	mu      sync.Mutex
}

type probeCacheEntry struct {
	fingerprint string
	verdict     probeVerdict
}

// lookup returns the cached verdict for name when it was recorded
// against the same fingerprint.
func (c *probeCache) lookup(name, fingerprint string) (probeVerdict, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	e, ok := c.entries[name]
	if !ok || e.fingerprint != fingerprint {
		return probeVerdict{}, false
	}
	return e.verdict, true
}

// store records a fresh verdict.
func (c *probeCache) store(name, fingerprint string, v probeVerdict) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.entries == nil {
		c.entries = map[string]probeCacheEntry{}
	}
	c.entries[name] = probeCacheEntry{fingerprint: fingerprint, verdict: v}
}

// forget drops a tool's cached verdict (install, uninstall).
func (c *probeCache) forget(name string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	delete(c.entries, name)
}

// binDir is the single PATH dir the engine publishes into.
func (e *Engine) binDir() string { return binDir(e.toolsDir) }

// probeInstalled reports whether the tool is installed. The recorded bin
// must exist AND execute, and with declared version args the answer must
// contain the recorded version, so a truncated download, a wrong-arch
// binary, a dangling symlink, a dead venv interpreter, or the wrong version
// all read as NOT installed. A present non-executable file falls back to
// presence, at Warn; a file the OS refuses to start is not installed. An apt
// package, and an npm package that ships no bin, are proven by their
// package manager's record instead.
func (e *Engine) probeInstalled(ctx context.Context, name string, t *Tool, s *ToolStatus) bool {
	return e.probeTool(ctx, name, t, s).OK
}

func (e *Engine) probeTool(ctx context.Context, name string, t *Tool, s *ToolStatus) probeVerdict {
	kind, ref, _ := strings.Cut(t.Source, ":")
	if kind == SourceApt {
		return e.probeApt(ctx, ref, aptRequest(t), s)
	}
	var pkgReason string
	if kind == SourceNpm && len(s.Bins)+len(s.PMBins) == 0 {
		v, ok := e.probeNpmPackage(ref, s.InstalledVersion)
		if ok {
			return v
		}
		pkgReason = v.Reason
	}
	v := e.probeBins(ctx, name, t, s)
	if !v.OK && pkgReason != "" {
		v.Reason = pkgReason + "; " + v.Reason
	}
	return v
}

// probeBins executes the tool's probe bin, cached per tool and logged once
// per fingerprint change. A verdict reached after ctx ended or Shutdown began
// says nothing about the binary, so it is neither cached nor logged.
func (e *Engine) probeBins(ctx context.Context, name string, t *Tool, s *ToolStatus) probeVerdict {
	kind, ref, _ := strings.Cut(t.Source, ":")
	bins := recordedBins(name, t, s)
	for _, b := range bins {
		link := filepath.Join(e.binDir(), b)
		if _, err := os.Stat(link); err != nil {
			return probeVerdict{OK: false, Mode: probeModePresence, Reason: "bin " + b + " is missing"}
		}
		if linkInto(link, ownDir(e.toolsDir)) {
			return probeVerdict{OK: false, Mode: probeModePresence, Reason: "bin " + b + " is the app's own"}
		}
	}
	var interpreter string
	if kind == SourcePip {
		var failed probeVerdict
		var ok bool
		if interpreter, failed, ok = e.probePipInterpreter(ref); !ok {
			return failed
		}
	}
	return e.probeFile(ctx, name, filepath.Join(e.binDir(), probeBin(name, t, bins)), s.InstalledVersion, t.VersionArgs, interpreter)
}

// probeFile runs target, which must answer versionArgs with want where they are
// declared. The verdict is cached under key while target, and with it also, stays
// the same.
func (e *Engine) probeFile(ctx context.Context, key, target, want string, versionArgs []string, also string) probeVerdict {
	args := versionArgs
	if len(args) == 0 {
		args = defaultVersionArgs
	}
	fingerprint, err := probeFingerprint(target, want, versionArgs)
	if err != nil {
		return probeVerdict{OK: false, Mode: probeModePresence, Reason: oserr.Failure("probe target "+managedName(pathinside.Root(e.toolsDir), target)+" unusable", err).Error()}
	}
	if also != "" {
		fingerprint = keyenc.Join(fingerprint, also)
	}
	if v, ok := e.probes.lookup(key, fingerprint); ok {
		return v
	}
	v := e.runProbe(ctx, target, args, want, len(versionArgs) > 0)
	if ctx.Err() != nil || e.shuttingDown() {
		return v
	}
	if !v.unsure {
		e.probes.store(key, fingerprint, v)
	}
	e.logVerdict(key, v)
	return v
}

// probePipInterpreter checks a pip: venv's interpreter before its launcher
// runs. ok is false with the failed verdict when the interpreter is missing
// or unmanaged; otherwise identity is pipInterpreter's.
func (e *Engine) probePipInterpreter(ref string) (identity string, failed probeVerdict, ok bool) {
	identity, reason := pipInterpreter(e.toolsDir, ref)
	if reason != "" {
		return "", probeVerdict{OK: false, Mode: probeModePresence, Reason: reason}, false
	}
	return identity, probeVerdict{}, true
}

// probeApt asks dpkg, because an apt package may ship no executable at
// all (libc6-dev) and its files sit in /usr, not the engine's bin dir.
// A non-empty want (aptRequest) must be the version dpkg reports, and
// so must a record a failed install left stale (aptRecordStale).
// The verdict is deliberately NOT cached: unlike the other sources, an
// apt package can be removed from under the process by anyone with a
// container shell, and dpkg-query is a cheap local read.
func (e *Engine) probeApt(ctx context.Context, pkg, want string, s *ToolStatus) probeVerdict {
	if r := AptUnavailableReason(); r != "" {
		return probeVerdict{OK: false, Mode: probeModePresence, Reason: r}
	}
	pctx, release := e.bound(ctx, probeTimeout)
	defer release()
	st, err := aptQuery(pctx, pkg)
	if err != nil && ctx.Err() == nil && pctx.Err() != nil && e.shuttingDown() {
		return probeVerdict{OK: false, Mode: probeModePresence, Reason: fmt.Errorf("probe stopped: %w", ErrShuttingDown).Error()}
	}
	if err != nil {
		failure, _ := errors.AsType[*outputError](err)
		return probeVerdict{OK: false, Mode: probeModePresence, Reason: err.Error(), failure: failure}
	}
	if !st.installed {
		return probeVerdict{OK: false, Mode: probeModePresence, Reason: "dpkg reports " + pkg + " is not installed"}
	}
	if want != "" && st.version != want {
		return probeVerdict{OK: false, Mode: probeModeVersion, Reason: "dpkg reports " + pkg + " " + st.version + ", the entry pins " + want}
	}
	if aptRecordStale(s, st) {
		return probeVerdict{OK: false, Mode: probeModeVersion, Reason: "dpkg reports " + pkg + " " + st.version + ", which the failed last install did not record"}
	}
	// The dpkg status IS the version, so this is the one source whose
	// probe verifies the answer without executing anything.
	return probeVerdict{OK: true, Mode: probeModeVersion, Reason: "dpkg reports " + pkg + " " + st.version}
}

// npmPackageCap bounds a package.json read; a real one is a few KiB.
const npmPackageCap = 1 << 20

// packageJSONFault says what is wrong with a package.json that did not decode
// into an object, without a byte of it.
func packageJSONFault(err error) string {
	if broken, ok := errors.AsType[*json.SyntaxError](err); ok {
		return "is malformed at byte " + strconv.FormatInt(broken.Offset, 10)
	}
	return "is no JSON object"
}

// probeNpmPackage checks an npm package that ships no bin against the
// version in its installed package.json. ok is false when the bin probe
// must decide instead: the package declares a bin, or its package.json is
// missing or unreadable, which the verdict's Reason then names. The read
// goes through os.Root, which keeps it inside node_modules whatever the ref.
// Like probeApt it is not cached: a file read notices a removal at once.
func (e *Engine) probeNpmPackage(ref, want string) (probeVerdict, bool) {
	unread := func(cause string) (probeVerdict, bool) {
		return probeVerdict{Reason: "the package.json of " + ref + " " + cause}, false
	}
	root, err := os.OpenRoot(npmModulesDir(e.toolsDir))
	if err != nil {
		return unread(oserr.Failure("cannot be read", err).Error())
	}
	defer func() { _ = root.Close() }()
	f, err := root.Open(filepath.Join(ref, "package.json"))
	if err != nil {
		return unread(oserr.Failure("cannot be read", err).Error())
	}
	defer func() { _ = f.Close() }()
	data, err := io.ReadAll(io.LimitReader(f, npmPackageCap+1))
	switch {
	case err != nil:
		return unread(oserr.Failure("cannot be read", err).Error())
	case len(data) > npmPackageCap:
		return unread("exceeds " + strconv.Itoa(npmPackageCap) + " bytes")
	}
	// npm reads package.json with JSON.parse: a property name matches
	// exactly, a repeated one keeps its last value, and a field of another
	// type is npm's to ignore, so only the document's syntax and its
	// top-level object can fail the decode.
	var pkg map[string]json.RawMessage
	if err := json.Unmarshal(stripBOM(data), &pkg); err != nil {
		return unread(packageJSONFault(err))
	}
	raw, present := pkg["version"]
	version, isString := jsonString(raw)
	switch {
	case !present || string(raw) == "null" || isString && version == "":
		return unread("carries no version")
	case !isString || !validVersion(SourceNpm+":", version):
		return unread("carries an invalid version")
	}
	if declaresBin(pkg) {
		return probeVerdict{}, false
	}
	if want != "" && strings.TrimPrefix(version, "v") != strings.TrimPrefix(want, "v") {
		return probeVerdict{
			OK: false, Mode: probeModePackage,
			Reason: "package.json reports " + version + ", recorded version is " + want,
		}, true
	}
	return probeVerdict{OK: true, Mode: probeModePackage}, true
}

// pyvenvCap bounds a pyvenv.cfg read; uv writes a few lines.
const pyvenvCap = 64 << 10

// pipVenvSeparators are the runs PEP 503 folds to one "-"
// (https://packaging.python.org/en/latest/specifications/name-normalization/).
var pipVenvSeparators = regexp.MustCompile(`[-_.]+`)

// pipVenvName is the venv dir uv names after a pip: ref: the normalized
// package name, extras dropped.
func pipVenvName(ref string) string {
	name, _, _ := strings.Cut(ref, "[")
	return strings.ToLower(pipVenvSeparators.ReplaceAllString(name, "-"))
}

// pipInterpreter inspects the interpreter of the uv venv behind a pip: ref:
// the pyvenv.cfg home directory and the file bin/python resolves to. Both
// live outside the venv, so the launcher's fingerprint cannot see them
// change. reason names the first one gone, or a resolved interpreter outside
// pythonInterpreterDir, a tree the engine does not manage and so cannot keep
// alive; otherwise identity is the resolved interpreter's fileIdentity. Both
// are empty when there is no pyvenv.cfg or a venv path leaves the tool dir.
func pipInterpreter(toolsDir, ref string) (identity, reason string) {
	tools := pathinside.Root(toolsDir)
	toolDir := pythonToolDir(toolsDir)
	root, err := os.OpenRoot(toolDir)
	if err != nil {
		return "", ""
	}
	defer func() { _ = root.Close() }()
	venv := pipVenvName(ref)
	f, err := root.Open(filepath.Join(venv, "pyvenv.cfg"))
	if err != nil {
		return "", ""
	}
	defer func() { _ = f.Close() }()
	data, err := io.ReadAll(io.LimitReader(f, pyvenvCap))
	if err != nil {
		return "", ""
	}
	if home := pyvenvHome(string(data)); home != "" {
		if _, statErr := os.Stat(home); errors.Is(statErr, fs.ErrNotExist) {
			return "", "venv interpreter home named in " + managedName(tools, filepath.Join(toolDir, venv, "pyvenv.cfg")) + " is missing"
		}
	}
	python := filepath.Join(venv, "bin", "python")
	full := filepath.Join(toolDir, python)
	// The root confines every component but the last, which uv links to an
	// interpreter outside the tool dir.
	if _, err = root.Lstat(python); err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return "", "venv interpreter " + managedName(tools, full) + " is missing"
		}
		return "", ""
	}
	resolved, err := filepath.EvalSymlinks(full)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return "", "venv interpreter " + managedName(tools, full) + " is missing"
		}
		return "", ""
	}
	if !underDir(resolved, pythonInterpreterDir(toolsDir)) {
		return "", "venv interpreter is outside " + managedName(tools, pythonInterpreterDir(toolsDir))
	}
	parts, err := fileIdentity(resolved)
	if err != nil {
		return "", ""
	}
	return keyenc.Join(parts...), ""
}

// fileIdentity is the stat identity of the file at resolved, as key parts.
// Device, inode and ctime catch a replacement that keeps mode, size and
// mtime (a rename over it, or a rewrite with its mtime put back): setting an
// mtime stamps ctime with the current time (utimensat(2)).
func fileIdentity(resolved string) ([]string, error) {
	fi, err := os.Stat(resolved)
	if err != nil {
		return nil, err
	}
	st, ok := fi.Sys().(*syscall.Stat_t)
	if !ok {
		return nil, errors.New("the stat holds no device, inode or ctime")
	}
	return []string{
		resolved,
		fi.Mode().String(),
		strconv.FormatInt(fi.Size(), 10),
		strconv.FormatInt(fi.ModTime().UnixNano(), 10),
		strconv.FormatUint(st.Dev, 10),
		strconv.FormatUint(st.Ino, 10),
		strconv.FormatInt(st.Ctim.Nano(), 10),
	}, nil
}

// underDir reports whether the resolved path lies below dir, compared with
// dir's links resolved too.
func underDir(resolved, dir string) bool {
	if resolvedDir, err := filepath.EvalSymlinks(dir); err == nil {
		dir = resolvedDir
	}
	rel, err := filepath.Rel(dir, resolved)
	return err == nil && rel != "." && filepath.IsLocal(rel)
}

// pyvenvHome reads the home key, parsed as CPython's site module does
// (https://docs.python.org/3/library/site.html).
func pyvenvHome(cfg string) string {
	for line := range strings.Lines(cfg) {
		key, value, ok := strings.Cut(line, "=")
		if ok && strings.EqualFold(strings.TrimSpace(key), "home") {
			return strings.TrimSpace(value)
		}
	}
	return ""
}

// declaresBin reports whether package.json declares a bin entry by the rules
// of npm-normalize-package-bin 5.0.0
// (https://github.com/npm/npm-normalize-package-bin/blob/v5.0.0/lib/index.js),
// with "directories.bin" counted only under a falsy "bin", as
// @npmcli/package-json 7.0.5 expands it. It reads the declaration only.
func declaresBin(pkg map[string]json.RawMessage) bool {
	bin := pkg["bin"]
	if !jsTruthy(bin) {
		var dirs map[string]json.RawMessage
		_ = json.Unmarshal(pkg["directories"], &dirs)
		dir, _ := jsonString(dirs["bin"])
		return dir != ""
	}
	switch bin[0] {
	case '"':
		name, _ := jsonString(pkg["name"])
		target, _ := jsonString(bin)
		return npmKeeps(name, target)
	case '[':
		var list []json.RawMessage
		_ = json.Unmarshal(bin, &list)
		for _, raw := range list {
			if target, ok := jsonString(raw); ok && npmKeeps(path.Base(target), target) {
				return true
			}
		}
	case '{':
		var named map[string]json.RawMessage
		_ = json.Unmarshal(bin, &named)
		for name, raw := range named {
			if target, ok := jsonString(raw); ok && npmKeeps(name, target) {
				return true
			}
		}
	}
	return false
}

// jsTruthy reports whether JavaScript reads raw, a value encoding/json has
// already checked, as true, as npm's checks of a field do; an absent field
// is false. The first byte names the kind, and only "" is an empty string.
func jsTruthy(raw json.RawMessage) bool {
	if len(raw) == 0 {
		return false
	}
	switch raw[0] {
	case 'n', 'f':
		return false
	case '"':
		return len(raw) > 2
	case '-', '0', '1', '2', '3', '4', '5', '6', '7', '8', '9':
		f, _ := strconv.ParseFloat(string(raw), 64)
		return f != 0
	}
	return true
}

func jsonString(raw json.RawMessage) (string, bool) {
	var s *string
	if json.Unmarshal(raw, &s) != nil || s == nil {
		return "", false
	}
	return *s, true
}

// npmKeeps reports whether npm keeps the bin entry name -> target. npm
// stores each kept entry on a plain object, where a "__proto__" key sets
// the prototype, which a string cannot be, so that entry is lost.
func npmKeeps(name, target string) bool {
	base := path.Clean("/" + path.Base(strings.NewReplacer(`\`, "/", ":", "/").Replace(name)))
	return base != "/" && base != "/__proto__" && path.Clean("/"+strings.ReplaceAll(target, `\`, "/")) != "/"
}

// logVerdict reports a FRESH verdict (cache hits stay quiet, so a stable
// volume logs once per binary change, not once per inventory read).
func (e *Engine) logVerdict(name string, v probeVerdict) {
	switch {
	case !v.OK:
		e.log.Warn("tools.check.failed", "detail", "An installed tool failed its check, so it counts as not installed and is to be installed again.",
			"tool", name, "reason", cmp.Or(v.LogReason, v.Reason))
	case v.Mode == probeModePresence:
		e.log.Warn("tools.check.presence_only", "detail", "A tool is there, but whether it works could not be tried.",
			"tool", name, "reason", cmp.Or(v.LogReason, v.Reason))
	default:
		e.log.Debug("tools.check.passed", "detail", "A tool passed its check.", "tool", name, "mode", v.Mode)
	}
}

// runProbe executes the probe target under a hard timeout and grades the
// answer. Exit status is not part of the grade except for couldNotExecute's
// statuses, and for a staged version (checkStaged). When the version shape is declared, the output
// must carry the recorded version.
func (e *Engine) runProbe(ctx context.Context, target string, args []string, want string, declared bool) probeVerdict {
	bin := probeName(target)
	resolved, err := filepath.EvalSymlinks(target)
	if err != nil {
		return probeVerdict{OK: false, Mode: probeModePresence, Reason: oserr.Failure("cannot resolve "+bin, err).Error()}
	}
	fi, err := os.Stat(resolved)
	if err != nil {
		return probeVerdict{OK: false, Mode: probeModePresence, Reason: oserr.Failure("cannot stat the file "+bin+" resolves to", err).Error()}
	}
	if !fi.Mode().IsRegular() || fi.Mode().Perm()&0o111 == 0 {
		// Genuinely unprobeable: nothing to execute. Presence stands in,
		// and the caller logs that the install is unverified.
		return probeVerdict{OK: true, Mode: probeModePresence, Reason: bin + " does not resolve to an executable file"}
	}
	out, exit, runErr := e.execProbe(ctx, target, args)
	if runErr != nil {
		v := probeVerdict{OK: false, Mode: probeModeExec, Reason: runErr.Error(), unsure: errors.Is(runErr, errProbeTimeout) || !saysSomething(runErr)}
		if failure, ok := errors.AsType[*outputError](runErr); ok {
			v.failure, v.LogReason = failure, "the probe did not run"
		}
		return v
	}
	if !declared || want == "" {
		return probeVerdict{OK: true, Mode: probeModeExec, exit: exit, refused: exit < exitCannotRun && namesArgument(out, args)}
	}
	if !versionAnswered(e.withoutTreePaths(out), want) {
		reason := fmt.Sprintf("reported %q, recorded version is %q", firstLine(out), want)
		return probeVerdict{
			OK: false, Mode: probeModeVersion, Reason: reason,
			LogReason: "the probe did not report the recorded version " + strconv.Quote(want),
			failure:   &outputError{op: probeOp, text: reason, class: "reported another version"},
		}
	}
	return probeVerdict{OK: true, Mode: probeModeVersion, exit: exit, refused: exit < exitCannotRun && namesArgument(out, args)}
}

// execProbe runs the probe command through runOwned with the engine's PATH
// (so a launcher's `#!/usr/bin/env node` shebang resolves against the
// engine's own bin dir), bounded output and a bounded lifetime. A
// non-zero exit is an answer, not an error; a failure to execute, a signal
// death, a failure to finish in time (errProbeTimeout), to finish before
// Shutdown (ErrShuttingDown) or to close its output (errOutputCut) is, and so
// is ctx ending, reported as ctx's error.
func (e *Engine) execProbe(ctx context.Context, target string, args []string) (answer string, status int, err error) {
	pctx, release := e.bound(ctx, probeTimeout)
	defer release()
	cmd := exec.CommandContext(pctx, target, args...)
	cmd.Env = e.inst.pmEnv()
	if dir := filepath.Dir(target); dir != e.binDir() {
		// A staged command calls the other commands of its own version.
		cmd.Env = e.inst.pmEnv(dir)
	}
	var out cappedBuffer
	err = runOwned(pctx, cmd, procIO{stdout: &out, stderr: &out, grace: probeGrace})
	// A program can print the path it was started by. A staged one's is
	// transient, and a long one hides the rest of the line that is reported.
	answer = strings.ReplaceAll(out.String(), target, probeName(target))
	if dir := filepath.Dir(target); dir != e.binDir() {
		// It can also name another command of its version.
		answer = strings.ReplaceAll(answer, dir+"/", "bin/")
	}
	if cerr := ctx.Err(); cerr != nil {
		return answer, 0, cerr
	}
	if pctx.Err() != nil && e.shuttingDown() {
		return answer, 0, fmt.Errorf("probe stopped: %w", ErrShuttingDown)
	}
	if pctx.Err() != nil {
		return answer, 0, fmt.Errorf("%w within %s", errProbeTimeout, probeTimeout)
	}
	if errors.Is(err, errOutputCut) {
		return answer, 0, errOutputCut
	}
	exit, isExit := errors.AsType[*exec.ExitError](err)
	// A signal death (ExitCode -1) is no answer: main may never have run.
	if err != nil && (!isExit || exit.ExitCode() < 0) {
		return answer, 0, fmt.Errorf("%w %s: %w", errCannotExecute, probeName(target), err)
	}
	// The loader's own diagnostic (stderr) is the only description of
	// why the binary would not run.
	if !isExit {
		return answer, 0, nil
	}
	if couldNotExecute(exit.ExitCode()) && !refusedOption(exit.ExitCode(), answer, args) {
		return answer, 0, &outputError{op: probeOp, text: "cannot execute: " + probeFailureDetail(answer), cause: exit}
	}
	return answer, exit.ExitCode(), nil
}

// probeName names a probed command by its bin/ entry, the one a staged command
// is about to take.
func probeName(target string) string {
	return filepath.Join("bin", filepath.Base(target))
}

// probeFailureDetail is the reportable head of a failed probe's output,
// falling back to the exit status when the tool said nothing at all.
func probeFailureDetail(out string) string {
	if line := firstLine(out); line != "" {
		return line
	}
	return "exit status " + strconv.Itoa(exitCouldNotExecute) + ", no output"
}

// checkStaged is the install check of a downloaded version that is not
// published yet, so one that cannot run never replaces one that does. A probe
// name the version does not declare is another tool's command, which says
// nothing about a staged version, so verifyInstalled alone judges that row.
func (e *Engine) checkStaged(ctx context.Context, name string, t *Tool, dir string, bins []string) error {
	bin := probeBin(name, t, bins)
	if !slices.Contains(bins, bin) {
		return nil
	}
	args := t.VersionArgs
	if len(args) == 0 {
		args = defaultVersionArgs
	}
	v := e.runProbe(ctx, filepath.Join(dir, bin), args, t.Version, len(t.VersionArgs) > 0)
	if v.OK && v.exit != 0 && !v.refused {
		v = e.againstInstalled(ctx, name, bin, args, &v)
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if v.OK {
		return nil
	}
	e.log.Warn("tools.version.refused", "detail", "A version failed its check and is not installed.",
		"tool", name, "version", t.Version, "reason", cmp.Or(v.LogReason, v.Reason))
	return installCheckError(fmt.Sprintf("%s failed its install check and was not installed: %s", t.Version, v.Reason), &v)
}

// couldNotExecute reads a status a shell or launcher gives for a program it
// could not run (126, 127) or that died of a fault of its own (128 plus the
// signal), so the answer is the launcher's and not the program's.
func couldNotExecute(status int) bool {
	return status == exitCannotRun || status == exitCouldNotExecute || slices.Contains(faultSignals, syscall.Signal(status-128))
}

// refusedOption reports a program that ran and refused an option of args with a
// status a shell gives for one it could not run, as skaffold does: it repeats the
// option as it was given, as a word of its own. In tool-v1.2.3, the name of a
// missing file, -v is none. A launcher that prints what it starts can do that
// too, so the answer is no more than any other error status (runProbe).
func refusedOption(status int, out string, args []string) bool {
	return (status == exitCannotRun || status == exitCouldNotExecute) && slices.ContainsFunc(args, func(arg string) bool {
		return strings.HasPrefix(arg, "-") && regexp.MustCompile(`(^|[^\w-])`+regexp.QuoteMeta(arg)+`($|[^\w-])`).MatchString(out)
	})
}

// namesArgument reports whether out repeats an option of args, whatever its
// dashes: "flag provided but not defined: -version" for --version.
func namesArgument(out string, args []string) bool {
	return slices.ContainsFunc(args, func(arg string) bool {
		name := strings.TrimLeft(arg, "-")
		return name != "" && name != arg && strings.Contains(out, "-"+name)
	})
}

// againstInstalled grades a staged version that ended its check with an error
// status and did not name an argument it does not know. A tool can do that by
// habit, and one that crashes on its start does it too: the installed version
// tells them apart, so where that one answers without an error the staged one
// is refused.
func (e *Engine) againstInstalled(ctx context.Context, name, bin string, args []string, staged *probeVerdict) probeVerdict {
	st, err := e.store.State()
	if err != nil || !slices.Contains(st.Tools[name].Bins, bin) {
		return *staged
	}
	installed := e.runProbe(ctx, filepath.Join(e.binDir(), bin), args, "", false)
	if !installed.OK || installed.Mode != probeModeExec || installed.exit != 0 {
		return *staged
	}
	return crashVerdict(probeName(bin), args, staged.exit)
}

// crashVerdict refuses a version that ended bin with an error status where the
// one before it did not.
func crashVerdict(bin string, args []string, status int) probeVerdict {
	if len(args) == 0 {
		args = defaultVersionArgs
	}
	return probeVerdict{
		Mode:   probeModeExec,
		Reason: fmt.Sprintf("%s %s ended with exit status %d, and the installed version ends it without an error. If the new one works and answers another command with its version, set version_args on the tool", bin, strings.Join(args, " "), status),
	}
}

// installCheckError is a failed install check's error, classed by its probe.
func installCheckError(text string, v *probeVerdict) error {
	if v.failure == nil {
		return checkError{errors.New(text)}
	}
	return checkError{&outputError{op: "install check", text: text, cause: v.failure, class: v.failure.class}}
}

// recordedBins is the presence set: the tool's recorded bins, or the
// derived probe name before the first status write (so a pre-seeded
// volume still reads as installed when the binary is there and runs).
func recordedBins(name string, t *Tool, s *ToolStatus) []string {
	bins := append(append([]string{}, s.Bins...), s.PMBins...)
	if len(bins) > 0 {
		return bins
	}
	return []string{derivedProbeName(name, t)}
}

// probeBin picks the ONE bin to execute. Executing every recorded bin
// would spawn a subprocess per name for multi-bin packages (typescript:
// tsc + tsserver) on every probe, for no extra signal: the probe name is
// what the tool is identified by.
func probeBin(name string, t *Tool, bins []string) string {
	derived := derivedProbeName(name, t)
	if t.Probe != "" || len(bins) == 0 || slices.Contains(bins, derived) {
		return derived
	}
	return bins[0]
}

// derivedProbeName is the declared probe name, else the tool name.
func derivedProbeName(name string, t *Tool) string {
	if t.Probe != "" {
		return t.Probe
	}
	return name
}

// probeFingerprint identifies what is about to be probed, so a cached
// verdict is only reused for the exact same binary, recorded version and
// probe shape. declaredArgs is the definition's list before defaulting:
// declaring the default ["--version"] runs the same argv but grades the
// version, so it must not reuse an undeclared verdict. Assembled with
// keyenc because the path, version and args can each hold a separator
// (["--version"] vs ["--","version"] must not share a joined form).
func probeFingerprint(target, want string, declaredArgs []string) (string, error) {
	resolved, err := filepath.EvalSymlinks(target)
	if err != nil {
		return "", err
	}
	parts, err := fileIdentity(resolved)
	if err != nil {
		return "", err
	}
	return keyenc.Join(append(parts, want, keyenc.Join(declaredArgs...))...), nil
}

// versionAnswered reports whether a probe's output claims the recorded
// version. Upstream banners are inconsistent about the v prefix and case
// ("jq-1.8.1", "go version go1.26.5", "v24.18.0"), so the version, any
// leading v trimmed, is found case-insensitively as a whole number: one
// inside a longer number (11.2.3 or 1.2.30 for 1.2.3) does not count, and
// text after it (a label, commit hash or platform) is not read, because
// the check catches a different binary and no suffix grammar is total.
func versionAnswered(out, want string) bool {
	needle := strings.ToLower(strings.TrimPrefix(want, "v"))
	if needle == "" {
		return true
	}
	hay := strings.ToLower(out)
	for from := 0; ; {
		i := strings.Index(hay[from:], needle)
		if i < 0 {
			return false
		}
		start := from + i
		end := start + len(needle)
		if !versionContinues(hay[:start], true) && !versionContinues(hay[end:], false) {
			return true
		}
		from = start + 1
	}
}

func versionContinues(side string, before bool) bool {
	digitAt := func(i int) bool { return i >= 0 && i < len(side) && side[i] >= '0' && side[i] <= '9' }
	if before {
		n := len(side)
		return digitAt(n-1) || n >= 2 && side[n-1] == '.' && digitAt(n-2)
	}
	return digitAt(0) || len(side) >= 2 && side[0] == '.' && digitAt(1)
}

// withoutTreePaths drops from a probe's output every path into the versioned
// install trees, whose folders are named after the version: a crash report that
// names the file it happened in is no answer to the version check.
func (e *Engine) withoutTreePaths(out string) string {
	var roots []string
	for _, tree := range []string{e.inst.optDir(), ownDir(e.toolsDir)} {
		roots = append(roots, tree)
		if resolved, err := filepath.EvalSymlinks(tree); err == nil && resolved != tree {
			roots = append(roots, resolved)
		}
	}
	for _, root := range roots {
		out = regexp.MustCompile(regexp.QuoteMeta(root)+`/[^\s"'()<>:,;]*`).ReplaceAllString(out, "")
	}
	return out
}

// firstLine is the reportable head of a probe answer: sanitized, since it
// reaches the stored error, and capped rune-safe at 120 bytes, so a chatty
// tool cannot flood a log line.
func firstLine(out string) string {
	line, _, _ := strings.Cut(strings.TrimSpace(out), "\n")
	return textsafe.CapBytes(textsafe.SanitizeSingleLine(line), 120)
}

// cappedBuffer collects at most probeOutputCap bytes and discards the
// rest, so an unbounded talker cannot grow the heap.
type cappedBuffer struct{ buf bytes.Buffer }

func (c *cappedBuffer) Write(p []byte) (int, error) {
	if room := probeOutputCap - c.buf.Len(); room > 0 {
		c.buf.Write(p[:min(room, len(p))])
	}
	return len(p), nil
}

func (c *cappedBuffer) String() string { return c.buf.String() }
