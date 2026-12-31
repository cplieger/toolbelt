package toolbelt

import (
	"context"
	"errors"
	"io/fs"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/cplieger/go/core/filesafe"
)

func TestNew_RefusesAFolderThatARunningEngineUses(t *testing.T) {
	for name, tc := range map[string]struct{ config, tools, want string }{
		"both":                     {config: "config", tools: "config/tools", want: "ConfigDir"},
		"the same lists":           {config: "config", tools: "other", want: "ConfigDir"},
		"the same tools":           {config: "other", tools: "config/tools", want: "ToolsDir"},
		"its tools for the lists":  {config: "config/tools", tools: "other", want: "ConfigDir"},
		"the same through a link":  {config: "other", tools: "link", want: "ToolsDir"},
		"one folder for both, too": {config: "link", tools: "link", want: "ConfigDir"},
	} {
		t.Run(name, func(t *testing.T) {
			root := t.TempDir()
			first := &Config{ConfigDir: filepath.Join(root, "config"), ToolsDir: filepath.Join(root, "config/tools")}
			e, err := New(first)
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { shutdownForTest(t, e) })
			if err := os.Symlink(first.ToolsDir, filepath.Join(root, "link")); err != nil {
				t.Fatal(err)
			}
			// A download that runs: the start of another engine would delete it.
			running := filepath.Join(first.ToolsDir, downloadPrefix+"1")
			if err := os.Mkdir(running, 0o700); err != nil {
				t.Fatal(err)
			}
			second := &Config{ConfigDir: filepath.Join(root, tc.config), ToolsDir: filepath.Join(root, tc.tools)}
			another, err := New(second)
			if err == nil {
				shutdownForTest(t, another)
			}
			used, ok := errors.AsType[*InUseError](err)
			if !ok || !errors.Is(err, ErrInUse) || used.Folder != tc.want || strings.Contains(err.Error(), root) {
				t.Fatalf("second New = %v, want ErrInUse for %s that names no path", err, tc.want)
			}
			if _, err := os.Stat(running); err != nil {
				t.Errorf("the running engine's download: %v, want it untouched", err)
			}
			if _, err := os.Stat(filepath.Join(root, "other", manifestFile)); !errors.Is(err, fs.ErrNotExist) {
				t.Errorf("tools.json of the refused engine: %v, want none", err)
			}

			shutdownForTest(t, e)
			next, err := New(second)
			if err != nil {
				t.Fatalf("New after the first engine's Shutdown = %v, want it started", err)
			}
			shutdownForTest(t, next)
		})
	}
}

func TestNew_AFailedStartKeepsNoFolder(t *testing.T) {
	dir := t.TempDir()
	cfg := &Config{ConfigDir: dir, ToolsDir: filepath.Join(dir, "tools")}
	usual := probeWritable
	probeWritable = func(_ context.Context, _ string, _ ...filesafe.WriteOption) (filesafe.ProbeResult, error) {
		return filesafe.ProbeResult{}, errors.New("no room")
	}
	t.Cleanup(func() { probeWritable = usual })
	if _, err := New(cfg); err == nil || errors.Is(err, ErrInUse) {
		t.Fatalf("New over a folder it cannot write to = %v, want another error than ErrInUse", err)
	}
	probeWritable = usual
	e, err := New(cfg)
	if err != nil {
		t.Fatalf("New after a failed one = %v, want it started", err)
	}
	shutdownForTest(t, e)
}

func TestNew_StartsWhereAFolderCannotBeLocked(t *testing.T) {
	dir := t.TempDir()
	cfg := &Config{ConfigDir: dir, ToolsDir: filepath.Join(dir, "tools")}
	if err := os.MkdirAll(filepath.Join(cfg.ToolsDir, lockFile), 0o755); err != nil {
		t.Fatal(err)
	}
	var log lockedBuffer
	cfg.Logger = slog.New(slog.NewTextHandler(&log, nil))
	e, err := New(cfg)
	if err != nil {
		t.Fatalf("New = %v, want it started", err)
	}
	shutdownForTest(t, e)
	const want = "this folder cannot be locked"
	if got := log.String(); strings.Count(got, want) != 1 || !strings.Contains(got, "dir=ToolsDir") || strings.Contains(got, dir) {
		t.Errorf("log = %q, want one line with %q for ToolsDir and no path", got, want)
	}
}
