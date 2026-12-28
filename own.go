package toolbelt

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"math"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/cplieger/toolbelt/v3/internal/errtext"
	"github.com/cplieger/toolbelt/v3/internal/retain"
)

// OwnTool is a program an app cannot do without, at the version the app was
// built for (Config.Own).
type OwnTool struct {
	// Digests are the SHA-256 of the download, as "sha256:" and 64 hex digits,
	// for each processor it runs on, by its GOARCH. New refuses a tool that names
	// none for this machine.
	Digests map[string]string
	// Description is for Inventory's Own.
	Description string
	// Version is the version to run. Nothing but the app changes it.
	Version string
	// VersionArgs make the program print its version, which must be Version, and
	// end without an error. Empty means --version.
	VersionArgs []string
	// Package says where the download is and which files it holds, by the rules
	// of an entry in the catalog. The first file is the program that is checked
	// and that Installed names. Digests stand in for its checksum.
	Package AquaPackage
}

// Installed is an own tool that works (Engine.Installed).
type Installed struct {
	Version string
	// Path is the program's absolute path in the folder of its version. The
	// engine deletes no such folder until its next New, and replaces one only when
	// the program in it does not work any more.
	Path string
}

// ownTools are Config.Own and what this process learned about them. What is
// installed is read from the disk each time: no file records it, so none can be
// wrong about it or keep it from starting.
type ownTools struct {
	tools map[string]OwnTool
	// inst puts them below ownDir. A job works on a copy with its own output.
	inst installer
	mu   sync.Mutex
	// failed is why the last install of a tool failed, until one succeeds.
	failed map[string]string
}

// ownVersion is a version of an own tool that works.
type ownVersion struct {
	Installed
	tree  string
	files []declaredBin
}

// hold keeps a copy of own, whose tools passed their check, to be installed by
// inst below ownDir.
func (o *ownTools) hold(own map[string]OwnTool, inst installer) {
	o.tools, o.failed, o.inst = maps.Clone(own), map[string]string{}, inst
	o.inst.trees = ownDir(inst.toolsDir)
	for name, t := range o.tools {
		t.Digests, t.VersionArgs = maps.Clone(t.Digests), slices.Clone(t.VersionArgs)
		if len(t.VersionArgs) == 0 {
			t.VersionArgs = defaultVersionArgs
		}
		o.tools[name] = t
	}
}

// check reports what t, the tool called name, lacks to be installed here.
func (t *OwnTool) check(name string) error {
	switch {
	case !validToolName(name):
		return errors.New("a name must be " + toolNameRule)
	case t.Version == "":
		return errors.New("it needs a version")
	case !isHexDigest(t.digest(), 64):
		return fmt.Errorf("it needs the digest of its download for %s, as sha256: and 64 hex digits", runtime.GOARCH)
	}
	spec, err := t.Package.ResolveSpec(t.Version)
	if err == nil && len(spec.Files) == 0 {
		return errors.New("its Package names no file")
	}
	return err
}

// digest is the hex form of this machine's digest, "" without a usable one.
func (t *OwnTool) digest() string {
	digest, ok := strings.CutPrefix(t.Digests[runtime.GOARCH], algSHA256+":")
	if !ok {
		return ""
	}
	return strings.ToLower(digest)
}

// prune removes what cut-short installs left, and every version but the wanted
// one and the one used last besides it. While the wanted one is still to come, no
// version goes. It runs in New alone: no program has been started from any of
// these folders yet.
func (o *ownTools) prune() {
	for name, t := range o.tools {
		keep := 1
		if _, err := os.Stat(o.inst.versionDir(name, t.Version)); err != nil {
			keep = math.MaxInt
		}
		o.inst.pruneOldVersions(name, t.Version, keep)
	}
}

// markUsed makes tree the folder of its tool that was used last. A failure costs
// only which older version is kept.
func markUsed(tree string) {
	now := time.Now()
	_ = os.Chtimes(tree, now, now)
}

// note records err as why name's last install failed, nil for one that did not.
func (o *ownTools) note(name string, err error) {
	o.mu.Lock()
	defer o.mu.Unlock()
	if err == nil {
		delete(o.failed, name)
		return
	}
	o.failed[name] = errtext.Plain(err)
}

// kept are the versions of name on disk, the one used last first.
func (o *ownTools) kept(name string) []string {
	dirents, err := os.ReadDir(filepath.Join(o.inst.optDir(), name))
	if err != nil {
		return nil
	}
	var entries []retain.Entry
	for _, d := range dirents {
		if fi, err := d.Info(); err == nil && d.IsDir() && !strings.HasPrefix(d.Name(), ".") {
			entries = append(entries, retain.Entry{Name: d.Name(), Activated: fi.ModTime()})
		}
	}
	versions := make([]string, 0, len(entries))
	for _, entry := range retain.Order(entries) {
		if v, err := url.PathUnescape(entry.Name); err == nil && versionDirName(v) == entry.Name {
			versions = append(versions, v)
		}
	}
	return versions
}

// Installed is the version of an own tool (Config.Own) that works now, and false
// when none does. It is another than the wanted one while that one cannot be
// had. It changes nothing and answers while a job runs. A name Config.Own does
// not hold is ErrNotFound.
func (e *Engine) Installed(ctx context.Context, name string) (Installed, bool, error) {
	done, err := e.admit()
	if err != nil {
		return Installed{}, false, err
	}
	defer done()
	t, ok := e.own.tools[name]
	if !ok {
		return Installed{}, false, ErrNotFound
	}
	v, err := e.ownInUse(ctx, name, &t)
	if err != nil {
		return Installed{}, false, err
	}
	return v.Installed, v.Version != "", nil
}

// InstalledOwn is Engine.Installed for an app whose New refused cfg. A full disk
// or a folder that is no folder keeps the engine from starting, and not a program
// that is on disk. It changes nothing.
func InstalledOwn(ctx context.Context, cfg *Config, name string) (Installed, bool, error) {
	if err := cfg.validate(); err != nil {
		return Installed{}, false, err
	}
	e := &Engine{log: cfg.logger(), toolsDir: cfg.ToolsDir}
	e.inst = &installer{toolsDir: cfg.ToolsDir, output: func(string) {}, passEnv: cfg.InstallerEnv}
	e.initLife()
	defer e.endLife(context.Canceled)
	e.own.hold(cfg.Own, *e.inst)
	return e.Installed(ctx, name)
}

// ownInUse is the version of name that works, the wanted one before the one used
// last, and the zero value for none. A version that could not be checked comes
// with an error: the wanted one at once, since a busy machine is no reason to go
// back, and an older one when no other works.
func (e *Engine) ownInUse(ctx context.Context, name string, t *OwnTool) (ownVersion, error) {
	var doubt ownVersion
	var unsure error
	older := slices.DeleteFunc(e.own.kept(name), func(v string) bool { return v == t.Version })
	for _, version := range append([]string{t.Version}, older...) {
		v, verdict := e.checkOwn(ctx, name, t, version)
		switch {
		case ctx.Err() != nil:
			return ownVersion{}, ctx.Err()
		case verdict.OK:
			return v, nil
		case e.shuttingDown():
			return ownVersion{}, ErrShuttingDown
		case verdict.unsure && unsure == nil:
			doubt, unsure = v, fmt.Errorf("%s %s is on disk, but could not be checked: %s", name, version, verdict.Reason)
			if version == t.Version {
				return doubt, unsure
			}
		}
	}
	return doubt, unsure
}

// checkOwn runs version of name where it is on disk.
func (e *Engine) checkOwn(ctx context.Context, name string, t *OwnTool, version string) (ownVersion, probeVerdict) {
	absent := func(err error) (ownVersion, probeVerdict) {
		return ownVersion{}, probeVerdict{Mode: probeModePresence, Reason: err.Error()}
	}
	spec, err := t.Package.ResolveSpec(version)
	if err != nil {
		return absent(err)
	}
	// Package describes the wanted version. An older archive can have been laid
	// out in another way.
	spec.SearchFiles = version != t.Version
	tree := e.own.inst.versionDir(name, version)
	files, err := e.own.inst.declaredIn(tree, name, spec)
	if err != nil {
		return absent(err)
	}
	path := filepath.Join(tree, files[0].rel)
	verdict := e.probeFile(ctx, ownDirName+"/"+name+"/"+version, path, version, t.VersionArgs, "")
	return ownVersion{Version: version, Path: path, tree: tree, files: files}, strict(verdict)
}

// strict is v for an own tool. The app chose how to ask it, so nothing but its
// version and a good end is an answer.
func strict(v probeVerdict) probeVerdict {
	switch {
	case v.OK && v.Mode == probeModePresence:
		v.OK = false
	case v.OK && v.exit != 0:
		v.OK, v.Reason = false, fmt.Sprintf("it ended with exit status %d", v.exit)
	}
	return v
}

func (e *Engine) ensureOwn(ctx context.Context, name string, t *OwnTool) error {
	done, err := e.admit()
	if err != nil {
		return err
	}
	v, err := e.ownInUse(ctx, name, t)
	done()
	if err != nil && (v.Version == "" || v.Version == t.Version) {
		return err
	}
	if v.Version == t.Version && len(e.own.inst.unlinked(name, &v)) == 0 {
		markUsed(v.tree)
		e.own.note(name, nil)
		return nil
	}
	job, err := e.queue.Enqueue(JobKindOwn, []string{name})
	if err != nil {
		return err
	}
	return e.waitInstalled(ctx, name, job)
}

// runOwn is the job of an own tool: the wanted version onto disk, and bin/ onto
// the version that works.
func (e *Engine) runOwn(ctx context.Context, name string, output func(string)) error {
	t, ok := e.own.tools[name]
	if !ok {
		return ErrNotFound
	}
	in := e.own.inst
	in.output = output
	v, err := e.ownInUse(ctx, name, &t)
	if v.Version != t.Version && ctx.Err() == nil && !e.shuttingDown() {
		var before ownVersion
		if err == nil && v.Version != "" {
			before = v
			markUsed(v.tree)
		}
		if err = e.fetchOwn(ctx, &in, name, &t); err == nil {
			v, err = e.ownInUse(ctx, name, &t)
		}
		switch {
		case err != nil:
			v = before
		case v.Version != t.Version:
			err = fmt.Errorf("%s was installed, but does not work in its place", t.Version)
		}
	}
	if cerr := ctx.Err(); cerr != nil {
		return cerr
	}
	if v.Version != "" {
		markUsed(v.tree)
		in.linkOwn(name, &v)
		if err != nil {
			err = fmt.Errorf("%w; %s stays in use", err, v.Version)
		}
	}
	e.own.note(name, err)
	if err != nil {
		output(fmt.Sprintf("ERROR %s: %s", name, errtext.Plain(err)))
	}
	return err
}

// fetchOwn puts t's version in its place, once its download has the app's digest
// and the program answers.
func (e *Engine) fetchOwn(ctx context.Context, in *installer, name string, t *OwnTool) error {
	spec, err := t.Package.ResolveSpec(t.Version)
	if err != nil {
		return err
	}
	spec.digest = t.digest()
	in.check = func(ctx context.Context, dir string, bins []string) error {
		v := strict(e.runProbe(ctx, filepath.Join(dir, bins[0]), t.VersionArgs, t.Version, true))
		if ctx.Err() != nil || v.OK {
			return ctx.Err()
		}
		return installCheckError(fmt.Sprintf("%s failed its install check and was not installed: %s", t.Version, v.Reason), &v)
	}
	if _, _, _, err := in.fetch(ctx, name, t.Version, spec); err != nil {
		return err
	}
	in.logf("installed %s %s", name, t.Version)
	return nil
}

// unlinked are the files of v whose name in bin/ leads elsewhere and is the
// engine's to change: it is free, or a link into the tool's own folder or into
// the one the pin package kept its versions in.
func (in *installer) unlinked(name string, v *ownVersion) []declaredBin {
	var out []declaredBin
	for _, f := range v.files {
		link := filepath.Join(in.binDir(), f.name)
		if target, err := os.Readlink(link); err == nil && target == filepath.Join(v.tree, f.rel) {
			continue
		}
		if in.ownsLink(name, link) {
			out = append(out, f)
		}
	}
	return out
}

func (in *installer) ownsLink(name, link string) bool {
	_, err := os.Lstat(link)
	return errors.Is(err, os.ErrNotExist) || linkInto(link, filepath.Join(in.optDir(), name), filepath.Join(in.toolsDir, name+"-versions"))
}

// linkOwn points bin/ at v for the shells of a person. The app goes by
// Installed, so a name that another tool has stays as it is.
func (in *installer) linkOwn(name string, v *ownVersion) {
	for _, f := range v.files {
		if link := filepath.Join(in.binDir(), f.name); !in.ownsLink(name, link) {
			in.logf("bin/%s belongs to another tool and stays", f.name)
		}
	}
	for _, f := range in.unlinked(name, v) {
		if err := in.publishLink(f.name, filepath.Join(v.tree, f.rel)); err != nil {
			in.logger().Warn("toolbelt: a command of an own tool is not in bin/", "tool", name, "command", f.name, "error", err)
		}
	}
}

// ownInventory is Inventory's Own.
func (e *Engine) ownInventory(ctx context.Context) []OwnToolInfo {
	out := make([]OwnToolInfo, 0, len(e.own.tools))
	for _, name := range slices.Sorted(maps.Keys(e.own.tools)) {
		t := e.own.tools[name]
		info := OwnToolInfo{Name: name, Description: t.Description, Version: t.Version}
		v, err := e.ownInUse(ctx, name, &t)
		if err != nil {
			info.LastError = errtext.Plain(err)
		} else {
			info.InstalledVersion = v.Version
		}
		e.own.mu.Lock()
		if failed := e.own.failed[name]; failed != "" {
			info.LastError = failed
		}
		e.own.mu.Unlock()
		out = append(out, info)
	}
	return out
}
