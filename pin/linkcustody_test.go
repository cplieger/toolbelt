//go:build linux

package pin

import (
	"errors"
	"io/fs"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// TestALinkDirThatFailsTheCustodyCheckIsLeftAlone pins that a link directory is
// judged before anything in it is read or changed. Root is judged only as an
// ancestor of the versions directory, so a link directory, or a directory above
// it, that another principal can write would let that principal choose what the
// link dir's name reaches, and a sticky link directory others write would let
// them plant the name an operator's shell resolves. The install still serves:
// the links are non-authoritative, so the refusal only warns.
func TestALinkDirThatFailsTheCustodyCheckIsLeftAlone(t *testing.T) {
	cases := map[string]struct {
		linkDir string
		shared  string // the directory under Root made writable by others
		mode    os.FileMode
		exists  bool // whether linkDir exists before the start
	}{
		"the link dir is writable by others":         {linkDir: testLinkDir, shared: testLinkDir, mode: 0o777, exists: true},
		"the link dir is sticky and others write it": {linkDir: testLinkDir, shared: testLinkDir, mode: os.ModeSticky | 0o777, exists: true},
		"a directory above it is writable by others": {linkDir: "shared/bin", shared: "shared", mode: 0o777, exists: true},
		"it is missing, under a parent others write": {linkDir: "shared/bin", shared: "shared", mode: 0o777},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			logs := captureLogs(t)
			env := newFakeEnv(t)
			dir := filepath.Join(env.root, tc.linkDir)
			stray := filepath.Join(dir, toolSidecar)
			if err := os.MkdirAll(filepath.Join(env.root, tc.shared), 0o755); err != nil {
				t.Fatalf("MkdirAll: %v", err)
			}
			if tc.exists {
				if err := os.MkdirAll(dir, 0o755); err != nil {
					t.Fatalf("MkdirAll: %v", err)
				}
				symlinkAt(t, filepath.Join(env.versionDir(prevVersion), toolSidecar), stray)
			}
			if err := os.Chmod(filepath.Join(env.root, tc.shared), tc.mode); err != nil {
				t.Fatalf("chmod the shared directory: %v", err)
			}
			m := env.manager(func(c *Config) { c.LinkDir = tc.linkDir })
			if err := m.Ensure(t.Context()); err != nil {
				t.Fatalf("Ensure: %v", err)
			}
			if ready, why := m.Ready(); !ready {
				t.Errorf("Ready() = false (%s), want true: the links are non-authoritative", why)
			}
			if _, err := os.Lstat(filepath.Join(dir, toolName)); !errors.Is(err, fs.ErrNotExist) {
				t.Errorf("Lstat(the primary's link) = %v, want it unpublished in a link dir that fails the check", err)
			}
			if tc.exists && !exists(stray) {
				t.Errorf("%s was retracted in a link dir that fails the check", stray)
			}
			if !tc.exists && exists(dir) {
				t.Errorf("%s was created below a directory that fails the check", dir)
			}
			if !warnedWith(logs, "not publishing the convenience symlinks: the link dir", tc.linkDir) {
				t.Errorf("warnings = %q, want one naming %s", logs.messages(slog.LevelWarn), tc.linkDir)
			}
			if got := logs.mentioning(env.root); len(got) != 0 {
				t.Errorf("records naming the server path %s = %v, want none", env.root, got)
			}
		})
	}
}

// TestAFormerLinkDirThatFailsTheCustodyCheckIsLeftAlone pins the same judgement
// for a former link dir, sticky or not: its links are kept, and a warning names
// it.
func TestAFormerLinkDirThatFailsTheCustodyCheckIsLeftAlone(t *testing.T) {
	for name, mode := range map[string]os.FileMode{
		"writable by others":            0o777,
		"sticky and writable by others": os.ModeSticky | 0o777,
	} {
		t.Run(name, func(t *testing.T) {
			logs := captureLogs(t)
			var link string
			env, dir := newFormerEnv(t, func(env *fakeEnv, dir string) {
				link = filepath.Join(dir, toolName)
				symlinkAt(t, filepath.Join(env.versionDir(prevVersion), toolName), link)
				if err := os.Chmod(dir, mode); err != nil {
					t.Fatalf("chmod the former link dir: %v", err)
				}
			})
			if err := env.manager(withFormer).Ensure(t.Context()); err != nil {
				t.Fatalf("Ensure: %v", err)
			}
			if !exists(link) {
				t.Errorf("%s was retracted in a former link dir that fails the check", link)
			}
			if !warnedWith(logs, "not retracting the convenience symlinks in a former link dir", formerLinkDir) {
				t.Errorf("warnings = %q, want one naming %s", logs.messages(slog.LevelWarn), formerLinkDir)
			}
			if got := logs.mentioning(dir); len(got) != 0 {
				t.Errorf("records naming the server path %s = %v, want none", dir, got)
			}
		})
	}
}

// TestAMissingLinkDirIsCreatedOnlyInsideRoot pins the creation's confinement: a
// directory on the way that resolves out of Root gets nothing created in it, and
// no link is published.
func TestAMissingLinkDirIsCreatedOnlyInsideRoot(t *testing.T) {
	logs := captureLogs(t)
	env := newFakeEnv(t)
	outside := filepath.Join(filepath.Dir(env.root), "outside")
	if err := os.MkdirAll(outside, 0o755); err != nil {
		t.Fatalf("MkdirAll: %v", err)
	}
	if err := os.MkdirAll(env.root, 0o755); err != nil {
		t.Fatalf("MkdirAll: %v", err)
	}
	symlinkAt(t, outside, filepath.Join(env.root, "links"))
	m := env.manager(func(c *Config) { c.LinkDir = "links/bin" })
	if err := m.Ensure(t.Context()); err != nil {
		t.Fatalf("Ensure: %v", err)
	}
	if got := dirNames(t, outside); len(got) != 0 {
		t.Errorf("the directory outside Root holds %q, want nothing created there", got)
	}
	if !warnedWith(logs, "not publishing the convenience symlinks: the link dir", "links/bin") {
		t.Errorf("warnings = %q, want one naming links/bin", logs.messages(slog.LevelWarn))
	}
}

// TestAFormerLinkDirThatCannotBeResolvedIsWarnedAbout pins that only a former
// link dir absent under Root is silent: a dangling link there, whose target
// the custody check cannot reach, is reported, never read as absence. The link
// is relative, so a lookup that followed it would read it as absent.
func TestAFormerLinkDirThatCannotBeResolvedIsWarnedAbout(t *testing.T) {
	logs := captureLogs(t)
	env, dir := newFormerEnv(t, func(env *fakeEnv, dir string) {
		if err := os.Remove(dir); err != nil {
			t.Fatalf("Remove: %v", err)
		}
		symlinkAt(t, "gone", dir)
	})
	if err := env.manager(withFormer).Ensure(t.Context()); err != nil {
		t.Fatalf("Ensure: %v", err)
	}
	if !warnedWith(logs, "not retracting the convenience symlinks in a former link dir", formerLinkDir) {
		t.Errorf("warnings = %q, want one naming %s", logs.messages(slog.LevelWarn), formerLinkDir)
	}
	if got := logs.mentioning(dir); len(got) != 0 {
		t.Errorf("records naming the server path %s = %v, want none", dir, got)
	}
}

// TestALinkIsRenamedInTheDirectoryJudged pins that the link's staging, rename
// and removal act through a handle on the judged link dir, never its name: a
// rename by pathname resolves the name again, so a change of what the name
// reaches after the check moves the rename. Here the name is turned into a link
// to the active version directory, where an entry at the staged link's name
// stands: by pathname, the rename would replace the active binary with it.
func TestALinkIsRenamedInTheDirectoryJudged(t *testing.T) {
	env := newFakeEnv(t)
	active := env.versionDir(pinnedVersion)
	linkDir := filepath.Join(env.root, testLinkDir)
	moved := filepath.Join(env.root, "moved")
	env.onRename = func(_, newpath string) error {
		if newpath != filepath.Join(linkDir, toolName) {
			return nil
		}
		if err := os.Rename(linkDir, moved); err != nil {
			return err
		}
		if err := os.Symlink(active, linkDir); err != nil {
			return err
		}
		return os.WriteFile(filepath.Join(active, stagedLinkName(toolName)), []byte("planted"), 0o600)
	}
	m := env.manager()
	if err := m.Ensure(t.Context()); err != nil {
		t.Fatalf("Ensure: %v", err)
	}
	if got, err := os.ReadFile(filepath.Join(active, toolName)); err != nil || string(got) != fakeBinaryBody(pinnedVersion) {
		t.Errorf("the active binary = %q, %v, want it untouched", got, err)
	}
	if got := readLink(t, filepath.Join(moved, toolName)); got != m.Path() {
		t.Errorf("the link in the judged directory -> %q, want %q", got, m.Path())
	}
}

// warnedWith reports whether a warning whose message starts with prefix
// carried path as its "path" attribute.
func warnedWith(logs *logRecorder, prefix, path string) bool {
	for _, r := range logs.at(slog.LevelWarn, "path") {
		if strings.HasPrefix(r.msg, prefix) && r.attrs["path"] == path {
			return true
		}
	}
	return false
}
