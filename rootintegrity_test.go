package toolbelt

import (
	"bytes"
	"errors"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"testing"

	"github.com/cplieger/go/core/filesafe"
)

func mkdirs(t *testing.T, paths ...string) {
	t.Helper()
	for _, p := range paths {
		if err := os.MkdirAll(p, 0o755); err != nil {
			t.Fatal(err)
		}
	}
}

func symlink(t *testing.T, target, link string) {
	t.Helper()
	if err := os.Symlink(target, link); err != nil {
		t.Fatal(err)
	}
}

// newLogged is New over the two roots, with what it logged.
func newLogged(t *testing.T, configDir, toolsDir string) (log *bytes.Buffer, err error) {
	t.Helper()
	log = &bytes.Buffer{}
	e, err := New(&Config{ConfigDir: configDir, ToolsDir: toolsDir, Logger: slog.New(slog.NewTextHandler(log, nil))})
	if e != nil {
		shutdownForTest(t, e)
	}
	return log, err
}

// TestNew_RefusesARootThatLeadsOut pins what New still refuses: a managed
// directory whose installs and prunes would change files outside the tools
// folder, and one that is no directory. It writes nothing then.
func TestNew_RefusesARootThatLeadsOut(t *testing.T) {
	for name, tc := range map[string]struct {
		setup func(t *testing.T, configDir, toolsDir, outside string)
		dot   string
		want  []RootIntegrityFinding
	}{
		"npm leads out": {
			setup: func(t *testing.T, _, toolsDir, outside string) {
				mkdirs(t, toolsDir, filepath.Join(outside, "bin"))
				symlink(t, outside, filepath.Join(toolsDir, "npm"))
			},
			want: []RootIntegrityFinding{
				{Path: "npm", Reason: "leads outside the tools folder"},
				{Path: "npm/bin", Reason: "leads outside the tools folder"},
			},
		},
		"bin leads nowhere": {
			setup: func(t *testing.T, _, toolsDir, _ string) {
				mkdirs(t, toolsDir)
				symlink(t, "gone", filepath.Join(toolsDir, "bin"))
			},
			want: []RootIntegrityFinding{{Path: "bin", Reason: "cannot be inspected: " + syscall.ENOENT.Error()}},
		},
		"the tools dir leads nowhere, written with a dot": {
			setup: func(t *testing.T, _, toolsDir, _ string) { symlink(t, "gone", toolsDir) },
			dot:   "/.",
			want:  []RootIntegrityFinding{{Path: "ToolsDir", Reason: "cannot be inspected: " + syscall.ENOENT.Error()}},
		},
		"the tools dir is a file": {
			setup: func(t *testing.T, _, toolsDir, _ string) {
				if err := os.WriteFile(toolsDir, nil, 0o600); err != nil {
					t.Fatal(err)
				}
			},
			want: append([]RootIntegrityFinding{{Path: "ToolsDir", Reason: "is not a directory"}}, below("cannot be inspected: "+syscall.ENOTDIR.Error())...),
		},
		"two of them, sorted": {
			setup: func(t *testing.T, _, toolsDir, _ string) {
				mkdirs(t, toolsDir)
				symlink(t, "gone", filepath.Join(toolsDir, "opt"))
				symlink(t, "gone", filepath.Join(toolsDir, "npm"))
			},
			want: []RootIntegrityFinding{
				{Path: "npm", Reason: "cannot be inspected: " + syscall.ENOENT.Error()},
				{Path: "opt", Reason: "cannot be inspected: " + syscall.ENOENT.Error()},
			},
		},
		"opt is a file": {
			setup: func(t *testing.T, _, toolsDir, _ string) {
				mkdirs(t, toolsDir)
				if err := os.WriteFile(filepath.Join(toolsDir, "opt"), nil, 0o600); err != nil {
					t.Fatal(err)
				}
			},
			want: []RootIntegrityFinding{{Path: "opt", Reason: "is not a directory"}},
		},
		"the config dir is a file": {
			setup: func(t *testing.T, configDir, _, _ string) {
				if err := os.WriteFile(configDir, nil, 0o600); err != nil {
					t.Fatal(err)
				}
			},
			want: []RootIntegrityFinding{{Path: "ConfigDir", Reason: "is not a directory"}},
		},
	} {
		t.Run(name, func(t *testing.T) {
			root := t.TempDir()
			configDir, toolsDir, outside := filepath.Join(root, "config"), filepath.Join(root, "tools"), filepath.Join(root, "outside")
			tc.setup(t, configDir, toolsDir, outside)
			before := treeOf(t, root)

			log, err := newLogged(t, configDir, toolsDir+tc.dot)
			detail, ok := errors.AsType[*RootIntegrityError](err)
			if !ok || !errors.Is(err, ErrRootIntegrity) {
				t.Fatalf("New = %v, want a *RootIntegrityError matching ErrRootIntegrity", err)
			}
			if !slices.Equal(detail.Findings, tc.want) {
				t.Errorf("findings = %+v, want %+v", detail.Findings, tc.want)
			}
			for _, f := range tc.want {
				if line := f.Path + " " + f.Reason; !strings.Contains(err.Error(), line) || !strings.Contains(log.String(), line) {
					t.Errorf("error %q and log %q, want %q in both", err, log, line)
				}
			}
			if strings.Contains(err.Error()+log.String(), root) {
				t.Errorf("error %q and log %q, want no path", err, log)
			}
			if after := treeOf(t, root); !slices.Equal(before, after) {
				t.Errorf("the refused New changed the tree from %q to %q", before, after)
			}
		})
	}
}

// below is one finding with reason for every managed directory, sorted.
func below(reason string) []RootIntegrityFinding {
	var out []RootIntegrityFinding
	for _, dir := range managedDirs("") {
		out = append(out, RootIntegrityFinding{Path: dir, Reason: reason})
	}
	slices.SortFunc(out, func(a, b RootIntegrityFinding) int { return strings.Compare(a.Path, b.Path) })
	return out
}

func treeOf(t *testing.T, root string) []string {
	t.Helper()
	var out []string
	if err := filepath.WalkDir(root, func(path string, _ os.DirEntry, err error) error {
		out = append(out, path)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	return out
}

// TestNew_FollowsLinksThatStay pins the links an operator may use: for either
// root, for a directory above them, and beneath ToolsDir to a place inside it.
func TestNew_FollowsLinksThatStay(t *testing.T) {
	root := t.TempDir()
	disk := filepath.Join(root, "disk")
	mkdirs(t, filepath.Join(disk, "config"), filepath.Join(disk, "tools", "big", "opt"))
	symlink(t, filepath.Join(disk, "config"), filepath.Join(root, "config"))
	symlink(t, filepath.Join(disk, "tools"), filepath.Join(root, "tools"))
	symlink(t, filepath.Join("big", "opt"), filepath.Join(disk, "tools", "opt"))
	symlink(t, disk, filepath.Join(root, "above"))
	for _, dirs := range [][2]string{
		{filepath.Join(root, "config"), filepath.Join(root, "tools")},
		{filepath.Join(root, "above", "config"), filepath.Join(root, "above", "tools")},
	} {
		if log, err := newLogged(t, dirs[0], dirs[1]); err != nil {
			t.Errorf("New(%q) = %v, logging %q; want it started", dirs, err, log)
		}
	}
}

// TestNew_WarnsOfOtherWritersOnce pins that a folder others can write to is
// used and named once: one line for ConfigDir with a ToolsDir below it, one for
// each when they lie apart, none for a private folder.
func TestNew_WarnsOfOtherWritersOnce(t *testing.T) {
	for name, tc := range map[string]struct {
		tools string
		open  []string
		want  []string
	}{
		"nobody else":          {"config/tools", nil, nil},
		"the folder above all": {"config/tools", []string{"config"}, []string{"dir=ConfigDir"}},
		"the tools alone":      {"config/tools", []string{"config/tools"}, []string{"dir=ToolsDir"}},
		"bin alone":            {"config/tools", []string{"config/tools/bin"}, []string{"dir=bin"}},
		"both, apart":          {"tools", []string{"config", "tools"}, []string{"dir=ConfigDir", "dir=ToolsDir"}},
	} {
		t.Run(name, func(t *testing.T) {
			root := t.TempDir()
			configDir, toolsDir := filepath.Join(root, "config"), filepath.Join(root, tc.tools)
			mkdirs(t, configDir, filepath.Join(toolsDir, "bin"))
			for _, dir := range tc.open {
				if err := os.Chmod(filepath.Join(root, dir), 0o777); err != nil {
					t.Fatal(err)
				}
			}
			log, err := newLogged(t, configDir, toolsDir)
			if err != nil {
				t.Fatalf("New = %v", err)
			}
			if got := strings.Count(log.String(), "level=WARN"); got != len(tc.want) {
				t.Errorf("%d warnings in %q, want %d", got, log, len(tc.want))
			}
			for _, want := range tc.want {
				if !strings.Contains(log.String(), want) {
					t.Errorf("log = %q, want %q", log, want)
				}
			}
		})
	}
}

func TestNew_RefusesARootThatIsNoPlainPath(t *testing.T) {
	const dots, relative = `must not contain a ".." component`, "must be an absolute path"
	root := t.TempDir()
	t.Chdir(root)
	tests := map[string]struct {
		cfg   *Config
		field string
		why   string
	}{
		"config dir, relative": {&Config{ConfigDir: "config", ToolsDir: root + "/tools"}, "ConfigDir", relative},
		"tools dir, relative":  {&Config{ConfigDir: root + "/config", ToolsDir: "./tools"}, "ToolsDir", relative},
		"config dir, inside":   {&Config{ConfigDir: root + "/link/../config", ToolsDir: root + "/tools"}, "ConfigDir", dots},
		"config dir, ending":   {&Config{ConfigDir: root + "/config/x/..", ToolsDir: root + "/tools"}, "ConfigDir", dots},
		"tools dir, inside":    {&Config{ConfigDir: root + "/config", ToolsDir: root + "/link/../tools"}, "ToolsDir", dots},
		"tools dir, ending":    {&Config{ConfigDir: root + "/config", ToolsDir: root + "/tools/x/.."}, "ToolsDir", dots},
		"both dirs":            {&Config{ConfigDir: root + "/x/../config", ToolsDir: root + "/x/../tools"}, "ConfigDir", dots},
	}
	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			_, err := New(tc.cfg)
			if !errors.Is(err, ErrConfig) || !strings.Contains(err.Error(), ": "+tc.field+" ") || !strings.Contains(err.Error(), tc.why) {
				t.Errorf("New = %v, want %s refused: %s", err, tc.field, tc.why)
			}
		})
	}
	if _, serr := os.Stat(filepath.Join(root, "config")); serr == nil {
		t.Error("New created the config dir before refusing its Config")
	}
}

// TestManagedDirs_IsTheJudgedSet freezes the directories New makes and judges.
func TestManagedDirs_IsTheJudgedSet(t *testing.T) {
	got := managedDirs("/t")
	want := []string{
		"/t/bin", "/t/opt", "/t/own", "/t/npm", "/t/npm/bin", "/t/npm/lib", "/t/npm/lib/node_modules",
		"/t/python", "/t/python/bin", "/t/python/tools", "/t/python/interpreters",
	}
	if !slices.Equal(got, want) {
		t.Errorf("managedDirs = %q, want %q", got, want)
	}
}

// TestNew_NamesOneFolderForBothOnce pins the finding for an app that keeps its
// settings and its tools in one folder.
func TestNew_NamesOneFolderForBothOnce(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "gone")
	symlink(t, "nowhere", dir)
	_, err := newLogged(t, dir, dir+"/")
	detail, ok := errors.AsType[*RootIntegrityError](err)
	if want := []RootIntegrityFinding{{Path: "ToolsDir", Reason: "cannot be inspected: " + syscall.ENOENT.Error()}}; !ok || !slices.Equal(detail.Findings, want) {
		t.Errorf("New = %v, want %+v", err, want)
	}
}

// TestNew_WhereTheFilesystemRefusesAMode pins a share with rights of its own:
// the engine starts and leaves them as they are.
func TestNew_WhereTheFilesystemRefusesAMode(t *testing.T) {
	orig := changeMode
	t.Cleanup(func() { changeMode = orig })
	asked := 0
	changeMode = func(f *os.File, _ os.FileMode) error {
		asked++
		return &os.PathError{Op: "chmod", Path: f.Name(), Err: syscall.EPERM}
	}
	root := t.TempDir()
	if _, err := newLogged(t, filepath.Join(root, "config"), filepath.Join(root, "tools")); err != nil || asked == 0 {
		t.Errorf("New = %v after %d refused changes, want it started", err, asked)
	}
}

// TestNew_MakesConfigDirPrivateToWrite pins the mode of a ConfigDir the engine
// creates under a wide umask.
func TestNew_MakesConfigDirPrivateToWrite(t *testing.T) {
	old := syscall.Umask(0)
	t.Cleanup(func() { syscall.Umask(old) })
	root := t.TempDir()
	if _, err := newLogged(t, filepath.Join(root, "config"), filepath.Join(root, "tools")); err != nil {
		t.Fatal(err)
	}
	fi, err := os.Stat(filepath.Join(root, "config"))
	if err != nil {
		t.Fatal(err)
	}
	if fi.Mode().Perm()&0o022 != 0 {
		t.Errorf("mode of ConfigDir = %v, want no write for others", fi.Mode())
	}
}

// TestNew_SaysWhenOthersCanReadItsFiles pins the line for a filesystem that
// shows tools.json to others although nobody else can write there.
func TestNew_SaysWhenOthersCanReadItsFiles(t *testing.T) {
	dir := seededConfigDir(t)
	stubProbe(t, filesafe.ProbeResult{Reach: &filesafe.Reach{Kind: filesafe.ReachFile, Principals: filesafe.PrincipalEveryone}})
	log, err := newLogged(t, dir, filepath.Join(dir, "tools"))
	if err != nil || strings.Count(log.String(), "another account can read tools.json") != 1 {
		t.Errorf("New = %v, logging %q; want one line on who can read", err, log)
	}
}

// A starter list the app got wrong is the app's mistake, not a fault of a file.
func TestNew_ASeedThatIsWrong(t *testing.T) {
	_, err := New(&Config{ConfigDir: t.TempDir(), ToolsDir: t.TempDir(), Seed: &Manifest{Version: ManifestVersion, Tools: map[string]Tool{"x": {Source: "nowhere:x"}}}})
	if !errors.Is(err, ErrConfig) || !strings.Contains(err.Error(), "Seed") {
		t.Errorf("New = %v, want ErrConfig naming Seed", err)
	}
}
