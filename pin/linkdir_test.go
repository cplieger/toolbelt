package pin

import (
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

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
// link dir absent under Root is silent: a dangling link there is reported,
// never read as absence. The link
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

// TestALinkIsRenamedInTheDirectoryOpened pins that the link's staging, rename
// and removal act through a handle on the link dir, never its name: a
// rename by pathname resolves the name again, so a change of what the name
// reaches moves the rename. Here the name is turned into a link
// to the active version directory, where an entry at the staged link's name
// stands: by pathname, the rename would replace the active binary with it.
func TestALinkIsRenamedInTheDirectoryOpened(t *testing.T) {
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
		t.Errorf("the link in the opened directory -> %q, want %q", got, m.Path())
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

// TestAMovedRootTakesItsLinkAlong pins that a manager whose Root was moved
// publishes over the link it made there before, and over no other.
func TestAMovedRootTakesItsLinkAlong(t *testing.T) {
	for name, tc := range map[string]struct {
		text func(env *fakeEnv, gone string) string
		ours bool
	}{
		"the link from before": {func(env *fakeEnv, gone string) string {
			return filepath.Join(gone, filepath.Base(env.versionsRoot()), pinnedVersion, toolName)
		}, true},
		"by Root's old name": {func(env *fakeEnv, gone string) string {
			old := filepath.Join(filepath.Dir(filepath.Dir(gone)), "old")
			symlinkAt(env.t, env.root, old)
			return filepath.Join(old, filepath.Base(env.versionsRoot()), pinnedVersion, toolName)
		}, true},
		"of a version not here": {func(env *fakeEnv, gone string) string {
			return filepath.Join(gone, filepath.Base(env.versionsRoot()), "0.0.1", toolName)
		}, false},
		"of another program's own": {func(_ *fakeEnv, gone string) string {
			return filepath.Join(gone, "other-versions", pinnedVersion, toolName)
		}, false},
	} {
		t.Run(name, func(t *testing.T) {
			env := newFakeEnv(t)
			if err := env.manager().Ensure(t.Context()); err != nil {
				t.Fatalf("Ensure: %v", err)
			}
			link := filepath.Join(env.root, "bin", toolName)
			want := readLink(t, link)
			text := tc.text(env, filepath.Join(t.TempDir(), "config", "tools"))
			if err := os.Remove(link); err != nil {
				t.Fatal(err)
			}
			symlinkAt(t, text, link)
			if err := env.manager().Ensure(t.Context()); err != nil {
				t.Fatalf("Ensure after the move: %v", err)
			}
			if !tc.ours {
				want = text
			}
			if got := readLink(t, link); got != want {
				t.Errorf("the link leads to %q, want %q", got, want)
			}
		})
	}
}
