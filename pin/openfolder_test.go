package pin

import (
	"io"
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
	if exists(leftover) {
		t.Errorf("the sweep kept %s, which holds only what an install puts there", leftover)
	}
}

// TestAnIncompletePinWithOtherFilesIsReplaced pins the pin's own name under that
// rule: the sweep keeps the directory, and the install replaces it.
func TestAnIncompletePinWithOtherFilesIsReplaced(t *testing.T) {
	env := newFakeEnv(t)
	dir := env.placePartial(pinnedVersion)
	marker := filepath.Join(dir, "marker")
	if err := os.WriteFile(marker, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	keptToTheFetch := false
	env.onFetch = func(dst io.Writer) error {
		keptToTheFetch = exists(marker)
		_, err := dst.Write(env.archive)
		return err
	}
	m := env.manager()
	if err := m.Ensure(t.Context()); err != nil {
		t.Fatalf("Ensure: %v", err)
	}
	if !keptToTheFetch || exists(marker) || m.Version() != pinnedVersion {
		t.Errorf("marker at the fetch = %v, after it = %v, Version() = %q; want it kept, then replaced by the pin", keptToTheFetch, exists(marker), m.Version())
	}
}
