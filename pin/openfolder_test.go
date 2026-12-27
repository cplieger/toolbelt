package pin

import (
	"errors"
	"io/fs"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

const writersWarning = "another account can write to this directory"

func countWarnings(logs *logRecorder, prefix string) int {
	n := 0
	for _, msg := range logs.messages(slog.LevelWarn) {
		if strings.HasPrefix(msg, prefix) {
			n++
		}
	}
	return n
}

// TestAFolderOthersCanWriteIsUsedWithOneWarning pins that who else can write to
// the installation root decides nothing: the pin installs, its link is
// published, and one line names the account, again only once the answer changed.
func TestAFolderOthersCanWriteIsUsedWithOneWarning(t *testing.T) {
	for name, open := range map[string]func(env *fakeEnv) string{
		"the root":               func(env *fakeEnv) string { return env.root },
		"the versions directory": func(env *fakeEnv) string { return env.versionsRoot() },
	} {
		t.Run(name, func(t *testing.T) {
			logs := captureLogs(t)
			env := newFakeEnv(t)
			if err := os.MkdirAll(env.versionsRoot(), 0o755); err != nil {
				t.Fatal(err)
			}
			dir := open(env)
			chmod := func(mode os.FileMode) {
				t.Helper()
				if err := os.Chmod(dir, mode); err != nil {
					t.Fatal(err)
				}
			}
			chmod(0o777)
			m := env.manager()
			if err := m.Ensure(t.Context()); err != nil || m.Version() != pinnedVersion {
				t.Fatalf("Ensure = %v, Version() = %q, want the pin installed", err, m.Version())
			}
			if got := readLink(t, filepath.Join(env.root, testLinkDir, toolName)); got != m.Path() {
				t.Errorf("the link -> %q, want %q", got, m.Path())
			}
			for i, step := range []struct {
				mode os.FileMode
				want int
			}{{0o777, 1}, {0o755, 1}, {0o777, 2}, {0o777, 2}} {
				chmod(step.mode)
				if ok, err := m.Rescan(t.Context()); !ok || err != nil {
					t.Fatalf("Rescan %d = %v, %v", i, ok, err)
				}
				if got := countWarnings(logs, writersWarning); got != step.want {
					t.Errorf("warnings after rescan %d on mode %o = %d, want %d", i, step.mode, got, step.want)
				}
			}
		})
	}
}

func TestAFolderOfThisAccountAloneIsNotWarnedOf(t *testing.T) {
	logs := captureLogs(t)
	m := newFakeEnv(t).manager()
	if err := m.Ensure(t.Context()); err != nil {
		t.Fatalf("Ensure: %v", err)
	}
	if got := logs.messages(slog.LevelWarn); len(got) != 0 {
		t.Errorf("warnings on a first start = %q, want none", got)
	}
}

// TestADirectoryWithOtherFilesIsKept pins what the sweep removes: what a
// cut-short removal of a version leaves, never a directory that holds anything
// an install does not put there.
func TestADirectoryWithOtherFilesIsKept(t *testing.T) {
	logs := captureLogs(t)
	env := newFakeEnv(t)
	backup := env.versionDir("backup")
	if err := os.MkdirAll(backup, 0o755); err != nil {
		t.Fatal(err)
	}
	copying := env.placePartial(prevVersion)
	for _, dir := range []string{backup, copying} {
		if err := os.WriteFile(filepath.Join(dir, "notes.txt"), []byte("a person's"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	leftover := env.placePartial("1.0.0")
	binary := env.versionDir("binary")
	if err := os.MkdirAll(binary, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := writeFakeBinary(filepath.Join(binary, toolName), "0.9.0"); err != nil {
		t.Fatal(err)
	}
	copied := env.placeVersion("0.9.0")
	if err := os.Rename(copied, copied+"-old"); err != nil {
		t.Fatal(err)
	}
	if err := env.manager().Ensure(t.Context()); err != nil {
		t.Fatalf("Ensure: %v", err)
	}
	for _, dir := range []string{backup, copying} {
		if !exists(filepath.Join(dir, "notes.txt")) {
			t.Errorf("the sweep removed %s, which holds a person's file", dir)
		}
		rel, _ := filepath.Rel(env.root, dir)
		if !slices.ContainsFunc(logs.at(slog.LevelWarn, "dir"), func(r logRecord) bool { return r.attrs["dir"] == rel }) {
			t.Errorf("warnings = %q, want one naming %s", logs.messages(slog.LevelWarn), rel)
		}
	}
	for _, dir := range []string{copied + "-old", binary} {
		if !exists(filepath.Join(dir, toolName)) {
			t.Errorf("the sweep removed %s, a person's copy of the binary", dir)
		}
	}
	if exists(leftover) {
		t.Errorf("the sweep kept %s, which holds only what an install puts there", leftover)
	}
}

// TestTheSweepReadsWhatAnEntryIs pins that a name alone removes nothing: a
// directory called like the binary, and a file called like a staging tree.
func TestTheSweepReadsWhatAnEntryIs(t *testing.T) {
	env := newFakeEnv(t)
	inBinary := filepath.Join(env.versionDir("backup"), toolName, "notes.txt")
	likeStage := env.versionDir(stagePrefix + "notes")
	if err := os.MkdirAll(filepath.Dir(inBinary), 0o755); err != nil {
		t.Fatal(err)
	}
	for _, path := range []string{inBinary, likeStage} {
		if err := os.WriteFile(path, []byte("a person's"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	if err := env.manager().Ensure(t.Context()); err != nil {
		t.Fatalf("Ensure: %v", err)
	}
	for _, path := range []string{inBinary, likeStage} {
		if !exists(path) {
			t.Errorf("%s was removed", path)
		}
	}
}

// TestWhatAPersonPutAtThePinsNameIsMovedAside pins that the pin still installs
// when its name holds a person's file, and that the file survives.
func TestWhatAPersonPutAtThePinsNameIsMovedAside(t *testing.T) {
	for name, place := range map[string]func(t *testing.T, env *fakeEnv) string{
		"an incomplete directory with another file": func(t *testing.T, env *fakeEnv) string {
			t.Helper()
			if err := os.WriteFile(filepath.Join(env.placePartial(pinnedVersion), "notes.txt"), nil, 0o600); err != nil {
				t.Fatal(err)
			}
			return "notes.txt"
		},
		"a file": func(t *testing.T, env *fakeEnv) string {
			t.Helper()
			if err := os.MkdirAll(env.versionsRoot(), 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(env.versionDir(pinnedVersion), nil, 0o600); err != nil {
				t.Fatal(err)
			}
			return ""
		},
	} {
		t.Run(name, func(t *testing.T) {
			logs := captureLogs(t)
			env := newFakeEnv(t)
			file := place(t, env)
			m := env.manager()
			for range 2 {
				if err := m.Ensure(t.Context()); err != nil || m.Version() != pinnedVersion {
					t.Fatalf("Ensure = %v, Version() = %q, want the pin", err, m.Version())
				}
			}
			kept, err := filepath.Glob(filepath.Join(env.versionDir(keptPrefix+"*"), pinnedVersion, file))
			if err != nil || len(kept) != 1 {
				t.Errorf("moved aside = %q (%v), want one with %q in it", kept, err, file)
			}
			if got := countWarnings(logs, "moved a directory away"); got != 1 {
				t.Errorf("warnings of the move = %d, want 1", got)
			}
		})
	}
}

// TestACompleteVersionReplacedAfterItsReadIsKept pins that a complete directory
// is a candidate only while its name still reaches what was read.
func TestACompleteVersionReplacedAfterItsReadIsKept(t *testing.T) {
	env := newFakeEnv(t)
	prev := env.placeVersion(prevVersion)
	m := env.manager()
	m.lstat = func(path string) (fs.FileInfo, error) {
		if path == prev {
			if err := errors.Join(os.RemoveAll(prev), os.Mkdir(prev, 0o755)); err != nil {
				t.Fatal(err)
			}
		}
		return os.Lstat(path)
	}
	inv, err := m.completeVersions()
	if err != nil {
		t.Fatal(err)
	}
	if !errors.Is(inv.unknown[prevVersion], errReplaced) || len(inv.complete) != 0 {
		t.Errorf("unknown = %v, complete = %v, want %s replaced and no candidate", inv.unknown, inv.complete, prevVersion)
	}
}

func TestAnotherAccountCanReadTheMarker(t *testing.T) {
	env := newFakeEnv(t)
	if err := env.manager().Ensure(t.Context()); err != nil {
		t.Fatalf("Ensure: %v", err)
	}
	fi, err := os.Stat(filepath.Join(env.versionDir(pinnedVersion), sentinelName))
	if err != nil {
		t.Fatal(err)
	}
	if fi.Mode().Perm()&0o044 != 0o044 {
		t.Errorf("mode of %s = %v, want it readable by all", sentinelName, fi.Mode())
	}
}
