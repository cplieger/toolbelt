package toolbelt

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"
	"unicode/utf8"

	"github.com/cplieger/go/httpclient/v2"
	"github.com/cplieger/toolbelt/v3/internal/retain"
	"github.com/cplieger/toolbelt/v3/internal/weburl"
)

// setgidParent returns a temp directory with S_ISGID set, having first
// PROVEN that the kernel really widens a fresh 0o755 mkdir inside it:
// Linux propagates S_ISGID to a new subdirectory, the same class of
// divergence as the ZFS nfs4acl case ensureManagedDir was written for,
// and the only one reproducible in a unit test. Skips (rather than
// passing vacuously) when the kernel honours the mode request, since
// then there is nothing for enforcement to correct.
func setgidParent(t *testing.T) string {
	t.Helper()
	parent := t.TempDir()
	if err := os.Chmod(parent, 0o755|os.ModeSetgid); err != nil {
		t.Fatal(err)
	}
	witness := filepath.Join(parent, "witness")
	if err := os.Mkdir(witness, managedDirMode); err != nil {
		t.Fatal(err)
	}
	fi, err := os.Lstat(witness)
	if err != nil {
		t.Fatal(err)
	}
	if fi.Mode()&os.ModeSetgid == 0 {
		t.Skipf("kernel did not widen a %v mkdir under a setgid parent (got %v); "+
			"this test cannot distinguish a verified create from an unverified one here",
			managedDirMode, fi.Mode())
	}
	if err := os.Remove(witness); err != nil {
		t.Fatal(err)
	}
	return parent
}

// managedDirStoredMode is the exact mode every directory the engine creates
// must be found carrying: a directory, 0o755, no inherited setgid, no group
// write. The comparisons against it below are written out at each site rather
// than performed inside a shared assertion helper, so a failure names the
// directory that broke and the sibling directories in the same test are still
// checked.
const managedDirStoredMode = os.ModeDir | managedDirMode

// storedDirMode returns dir's stored mode for comparison at the call
// site (Lstat, so a substituted symlink cannot answer for it). Reports
// a stat failure rather than aborting (C18), and its zero-value return
// on failure cannot equal managedDirStoredMode, so the caller's own
// comparison still ends red.
func storedDirMode(t *testing.T, dir string) os.FileMode {
	t.Helper()
	fi, err := os.Lstat(dir)
	if err != nil {
		t.Errorf("stat %s: %v", dir, err)
		return 0
	}
	return fi.Mode()
}

// TestEnsureManagedDir_verifiesTheModeItCreated pins the bug the replaced
// MkdirAll could not see: it asked for 0o755 and returned nil without
// reading back what the filesystem stored, so a widened directory raised
// no error. The widening here is real (see setgidParent), so the
// assertion can only hold if ensureManagedDir chmod'ed the handle and
// re-read it.
func TestEnsureManagedDir_verifiesTheModeItCreated(t *testing.T) {
	t.Parallel()
	dir := filepath.Join(setgidParent(t), "bin")
	if err := ensureManagedDir(filepath.Dir(dir), dir); err != nil {
		t.Fatalf("ensureManagedDir: %v", err)
	}
	if got := storedDirMode(t, dir); got != managedDirStoredMode {
		t.Errorf("mode of the dir ensureManagedDir created = %v, want %v", got, managedDirStoredMode)
	}
}

// TestNew_verifiesTheStoredModeOfTheBinDir pins the property at the call
// that actually creates bin/, the one PATH directory whose entries the
// probe executes: a mode wider than 0o755 lets any group member repoint
// an entry at an uninspected binary. New matters because it runs first —
// enforcing only in linkBin would leave the check permanently unreachable
// on a fresh volume.
func TestNew_verifiesTheStoredModeOfTheBinDir(t *testing.T) {
	t.Parallel()
	toolsDir := filepath.Join(setgidParent(t), "tools")
	e, err := New(&Config{ConfigDir: t.TempDir(), ToolsDir: toolsDir})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	defer shutdownForTest(t, e)
	binDir := filepath.Join(toolsDir, "bin")
	if got := storedDirMode(t, binDir); got != managedDirStoredMode {
		t.Errorf("mode of the PATH dir New created = %v, want %v", got, managedDirStoredMode)
	}
}

// TestNew_createsTheWholeManagedTree pins that New, not each app, creates
// every managed directory at the certified mode, so the root-integrity
// check judges all of them from the first start.
func TestNew_createsTheWholeManagedTree(t *testing.T) {
	t.Parallel()
	toolsDir := filepath.Join(setgidParent(t), "tools")
	e, err := New(&Config{ConfigDir: t.TempDir(), ToolsDir: toolsDir})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	defer shutdownForTest(t, e)
	for _, rel := range []string{"bin", "opt", "own", "npm", "npm/bin", "npm/lib", "npm/lib/node_modules", "python", "python/bin", "python/tools", "python/interpreters"} {
		if got := storedDirMode(t, filepath.Join(toolsDir, rel)); got != managedDirStoredMode {
			t.Errorf("mode of %s after New = %v, want %v", rel, got, managedDirStoredMode)
		}
	}
}

// A planted regular file at any managed path fails New, not the first
// install that needs the directory, with a refusal that names the path
// relative to ToolsDir rather than the server path.
func TestNew_refusesAPlantedFileInTheManagedTree(t *testing.T) {
	t.Parallel()
	for _, rel := range []string{"opt", "npm/lib", "python/interpreters"} {
		t.Run(strings.ReplaceAll(rel, "/", "-"), func(t *testing.T) {
			t.Parallel()
			toolsDir := t.TempDir()
			path := filepath.Join(toolsDir, rel)
			if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(path, nil, 0o600); err != nil {
				t.Fatal(err)
			}
			e, err := New(&Config{ConfigDir: t.TempDir(), ToolsDir: toolsDir})
			if err == nil {
				shutdownForTest(t, e)
				t.Fatalf("New over a regular file at %s = nil error, want a refusal", rel)
			}
			if !errors.Is(err, ErrRootIntegrity) || !strings.Contains(err.Error(), rel+" is not a directory") {
				t.Errorf("New over a regular file at %s = %v, want ErrRootIntegrity naming it as no directory", rel, err)
			}
		})
	}
}

// A caller that retries New after a failure must not accumulate job workers it can never shut down:
// synctest fails the test when a goroutine New started is still blocked once it returns.
func TestNew_leavesNoGoroutineWhenTheBinDirIsRefused(t *testing.T) {
	toolsDir := t.TempDir()
	if err := os.WriteFile(filepath.Join(toolsDir, "bin"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	configDir := t.TempDir()

	synctest.Test(t, func(t *testing.T) {
		e, err := New(&Config{ConfigDir: configDir, ToolsDir: toolsDir})
		if err == nil {
			shutdownForTest(t, e)
			t.Error("New over a tools dir whose bin is a regular file = nil error, want a refusal")
		}
	})
}

// TestLinkBin_verifiesTheStoredModeOfThePathDir covers the other creator:
// linkBin re-establishes bin/ on every publish, the path that runs when
// the directory was removed after New.
func TestLinkBin_verifiesTheStoredModeOfThePathDir(t *testing.T) {
	t.Parallel()
	toolsDir := filepath.Join(setgidParent(t), "tools")
	in := &installer{toolsDir: toolsDir, output: func(string) {}}
	target := filepath.Join(toolsDir, "opt", "rg", "1.0.0", "rg")
	if err := os.MkdirAll(filepath.Dir(target), managedDirMode); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(target, []byte("#!/bin/sh\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	if err := in.linkBin("rg", target); err != nil {
		t.Fatalf("linkBin: %v", err)
	}
	if got := storedDirMode(t, in.binDir()); got != managedDirStoredMode {
		t.Errorf("mode of the PATH dir linkBin created = %v, want %v", got, managedDirStoredMode)
	}
	if _, err := os.Lstat(filepath.Join(in.binDir(), "rg")); err != nil {
		t.Errorf("bin/rg was not published: %v", err)
	}
}

// TestExtractAndSwap_verifiesTheStoredModeOfThePublishedVersionTree pins
// why the staging directory is the right place to enforce: the publish
// is an os.Rename of that same inode, so its mode is the mode the
// published version tree ends up with — a group-writable version dir is
// the repoint attack one level below bin/. formatRaw keeps this a rename
// rather than a tar exec, whose own directory modes are a different
// concern.
func TestExtractAndSwap_verifiesTheStoredModeOfThePublishedVersionTree(t *testing.T) {
	t.Parallel()
	base := setgidParent(t)
	toolsDir := filepath.Join(base, "tools")
	in := &installer{toolsDir: toolsDir, output: func(string) {}}
	artifact := filepath.Join(base, "rg-download")
	if err := os.WriteFile(artifact, []byte("#!/bin/sh\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	spec := &InstallSpec{Format: formatRaw, Files: []AquaFile{{Name: "rg"}}}
	versDir, _, err := in.extractAndSwap(t.Context(), "rg", "1.0.0", spec, openArtifact(t, artifact))
	if err != nil {
		t.Fatalf("extractAndSwap: %v", err)
	}
	// Every level the publish created, each asserted at its own line so one
	// widened directory does not hide the other two.
	if got := storedDirMode(t, versDir); got != managedDirStoredMode {
		t.Errorf("mode of the published version tree = %v, want %v", got, managedDirStoredMode)
	}
	if got := storedDirMode(t, filepath.Join(in.optDir(), "rg")); got != managedDirStoredMode {
		t.Errorf("mode of the tool's opt dir = %v, want %v", got, managedDirStoredMode)
	}
	if got := storedDirMode(t, in.optDir()); got != managedDirStoredMode {
		t.Errorf("mode of opt = %v, want %v", got, managedDirStoredMode)
	}
}

// An artifact that is no archive is one file. aqua's definitions name it after
// the asset, as restic's does, or give it two names, as grok's does.
func TestExtractAndSwap_PublishesTheOneFileUnderEachName(t *testing.T) {
	const script = "#!/bin/sh\necho 1\n"
	var packed bytes.Buffer
	z := gzip.NewWriter(&packed)
	if _, err := z.Write([]byte(script)); err != nil {
		t.Fatal(err)
	}
	if err := z.Close(); err != nil {
		t.Fatal(err)
	}
	for name, tc := range map[string]struct {
		content string
		spec    InstallSpec
		want    []string
	}{
		"named after the asset": {content: packed.String(), spec: InstallSpec{Format: formatGz, Files: []AquaFile{{Name: "tool", Src: "tool_1.0.0_linux_amd64"}}}, want: []string{"tool"}},
		"with a folder":         {content: script, spec: InstallSpec{Format: formatRaw, Files: []AquaFile{{Name: "tool", Src: "bin/tool-linux"}}}, want: []string{"tool"}},
		"two names":             {content: script, spec: InstallSpec{Format: formatRaw, Files: []AquaFile{{Name: "tool"}, {Name: "agent"}}}, want: []string{"tool", "agent"}},
	} {
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			in := &installer{toolsDir: filepath.Join(dir, "tools"), output: func(string) {}}
			artifact := filepath.Join(dir, "download")
			if err := os.WriteFile(artifact, []byte(tc.content), 0o600); err != nil {
				t.Fatal(err)
			}
			versDir, bins, err := in.extractAndSwap(t.Context(), "tool", "1.0.0", &tc.spec, openArtifact(t, artifact))
			if err != nil {
				t.Fatal(err)
			}
			var got []string
			for _, b := range bins {
				got = append(got, b.name)
				if data, err := os.ReadFile(filepath.Join(versDir, b.rel)); err != nil || string(data) != script {
					t.Errorf("%s = %q, %v; want the file itself", b.name, data, err)
				}
			}
			if !slices.Equal(got, tc.want) {
				t.Errorf("published %q, want %q", got, tc.want)
			}
			if _, err := in.linkDeclaredBins(versDir, bins); err != nil {
				t.Fatal(err)
			}
			for _, name := range tc.want {
				if data, err := os.ReadFile(filepath.Join(in.binDir(), name)); err != nil || string(data) != script {
					t.Errorf("bin/%s = %q, %v; want the file", name, data, err)
				}
			}
		})
	}
}

// TestEnsureManagedDir_leavesAPreExistingDirectoryAlone pins the
// deliberate limit: a directory this call did not create is never
// chmod'ed, so an operator who tightened bin/ to 0o700 does not have it
// widened back on the next install. A pre-existing directory that is
// too OPEN is only warned of.
func TestEnsureManagedDir_leavesAPreExistingDirectoryAlone(t *testing.T) {
	t.Parallel()
	dir := filepath.Join(t.TempDir(), "bin")
	if err := os.Mkdir(dir, 0o700); err != nil {
		t.Fatal(err)
	}

	if err := ensureManagedDir(filepath.Dir(dir), dir); err != nil {
		t.Fatalf("ensureManagedDir on a pre-existing dir: %v", err)
	}
	fi, err := os.Lstat(dir)
	if err != nil {
		t.Fatal(err)
	}
	if got := fi.Mode().Perm(); got != 0o700 {
		t.Errorf("pre-existing dir mode = %v, want 0700 untouched: the enforcement "+
			"widened a directory the operator had tightened", got)
	}
}

// TestEnsureManagedDir_refusesAFileAtTheName keeps the error surface the
// replaced os.MkdirAll had: EEXIST at an occupied name must not read as
// "already established" and hand a regular file back as a usable
// directory.
func TestEnsureManagedDir_refusesAFileAtTheName(t *testing.T) {
	t.Parallel()
	dir := filepath.Join(t.TempDir(), "bin")
	if err := os.WriteFile(dir, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := ensureManagedDir(filepath.Dir(dir), dir); err == nil {
		t.Fatal("a regular file at the directory name was accepted")
	}
}

// collector accumulates an installer's output lines for assertions.
type collector struct {
	mu    sync.Mutex
	lines []string
}

func (c *collector) add(s string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.lines = append(c.lines, s)
}

func (c *collector) joined() string {
	c.mu.Lock()
	defer c.mu.Unlock()
	return strings.Join(c.lines, "\n")
}

// TestDownloadOnce_failsOnATruncatedBody pins the two places a short read can
// be lost. io.Copy reports it and so can Close, and a download that returns nil
// with a partial file on disk is the worst outcome available: extraction runs
// on it, the checksum is the only thing standing between a truncated artifact
// and a published version tree, and a definition that declares no checksum has
// nothing standing there at all.
func TestDownloadOnce_failsOnATruncatedBody(t *testing.T) {
	srv := httptest.NewTestServer(t, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		// Promise more than is written, then return: the connection closes
		// mid-body and the client's read fails.
		w.Header().Set("Content-Length", "4096")
		_, _ = w.Write([]byte("partial"))
	}))
	out := &collector{}
	in := &installer{toolsDir: t.TempDir(), client: srv.Client(), output: out.add}
	dest := filepath.Join(t.TempDir(), "artifact")

	if err := in.downloadOnce(t.Context(), weburl.New(srv.URL+"/tool.raw"), dest); err == nil {
		t.Fatal("downloadOnce on a truncated body = nil, want the read failure")
	}
	if strings.Contains(out.joined(), "downloaded") {
		t.Errorf("a failed download reported success: %q", out.joined())
	}
}

// TestDownloadOnce_refusesASuccessOtherThan200 pins that only a 200 carries the
// artifact. httpclient.CheckStatus is nil for every 2xx, so a 204 or a 206
// would otherwise read as a finished download with no file written, and it
// must not be retried, since the same answer comes back.
func TestDownloadOnce_refusesASuccessOtherThan200(t *testing.T) {
	for _, status := range []int{http.StatusNoContent, http.StatusPartialContent} {
		t.Run(http.StatusText(status), func(t *testing.T) {
			srv := httptest.NewTestServer(t, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.WriteHeader(status)
			}))
			out := &collector{}
			in := &installer{toolsDir: t.TempDir(), client: srv.Client(), output: out.add}
			dest := filepath.Join(t.TempDir(), "artifact")

			err := in.downloadOnce(t.Context(), weburl.New(srv.URL+"/tool.raw"), dest)
			if err == nil {
				t.Fatalf("downloadOnce on a %d = nil, want a refusal", status)
			}
			if !httpclient.IsPermanent(err) {
				t.Errorf("downloadOnce on a %d = %v, want a permanent error", status, err)
			}
		})
	}
}

// TestDownloadOnce_reportsTheSizeItWrote pins the operator-facing size line. It
// is the only report of how big an artifact was, and the figure is in megabytes.
func TestDownloadOnce_reportsTheSizeItWrote(t *testing.T) {
	srv := httptest.NewTestServer(t, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte("#!/bin/sh\necho tool\n"))
	}))
	out := &collector{}
	in := &installer{toolsDir: t.TempDir(), client: srv.Client(), output: out.add}
	dest := filepath.Join(t.TempDir(), "artifact")

	if err := in.downloadOnce(t.Context(), weburl.New(srv.URL+"/tool.raw"), dest); err != nil {
		t.Fatalf("downloadOnce: %v", err)
	}
	if got := out.joined(); got != "downloaded artifact (0.0 MB)" {
		t.Errorf("download report = %q, want %q", got, "downloaded artifact (0.0 MB)")
	}
	body, err := os.ReadFile(dest)
	if err != nil {
		t.Fatal(err)
	}
	if string(body) != "#!/bin/sh\necho tool\n" {
		t.Errorf("downloaded file = %q, want the served body", body)
	}
}

// TestBinDiff_reportsOnlyWhatTheCallbackAdded pins the ownership boundary the
// package-manager installs rest on. The diff is what decides which bin entries
// the engine records as ITS OWN, and uninstall deletes exactly those: counting a
// pre-existing entry as added makes the engine claim — and later remove — a
// binary another tool put there.
func TestBinDiff_reportsOnlyWhatTheCallbackAdded(t *testing.T) {
	t.Run("a_pre_existing_entry_is_not_reported", func(t *testing.T) {
		dir := t.TempDir()
		if err := os.WriteFile(filepath.Join(dir, "old"), []byte("x"), 0o600); err != nil {
			t.Fatal(err)
		}
		added, err := binDiff(dir, func() error {
			return os.WriteFile(filepath.Join(dir, "new"), []byte("x"), 0o600)
		})
		if err != nil {
			t.Fatalf("binDiff: %v", err)
		}
		if !slices.Equal(added, []string{"new"}) {
			t.Errorf("binDiff added = %v, want [new]: only the entry the callback created", added)
		}
	})
	t.Run("a_callback_failure_is_propagated", func(t *testing.T) {
		dir := t.TempDir()
		want := errors.New("install refused")

		added, err := binDiff(dir, func() error { return want })
		if !errors.Is(err, want) {
			t.Errorf("binDiff err = %v, want the callback's own error", err)
		}
		if added != nil {
			t.Errorf("binDiff added = %v, want nil for a failed callback", added)
		}
	})
}

// TestLinkPMBins_OwnershipFallback pins the conventional-bin-name fallback and
// its limit. A first install whose diff saw nothing new would otherwise own no
// bins at all and read as uninstalled forever; but the fallback is a LAST
// resort, so a package whose ownership is already known must not silently
// acquire a same-named binary it never created — uninstall would delete it.
func TestLinkPMBins_OwnershipFallback(t *testing.T) {
	t.Run("a_first_install_that_created_nothing_new_owns_the_conventional_name", func(t *testing.T) {
		dir := t.TempDir()
		in := &installer{toolsDir: dir, output: func(string) {}}
		pmBin := pmBinWith(t, in, "tsc")

		owned, err := in.linkPMBins(pmBin, nil, nil, "tsc", noUndo)
		if err != nil {
			t.Fatalf("linkPMBins: %v", err)
		}
		if !slices.Equal(owned, []string{"tsc"}) {
			t.Errorf("owned = %v, want [tsc] from the conventional bin name", owned)
		}
	})
	t.Run("known_ownership_does_not_absorb_the_conventional_name", func(t *testing.T) {
		dir := t.TempDir()
		in := &installer{toolsDir: dir, output: func(string) {}}
		pmBin := pmBinWith(t, in, "tsc", "typescript")

		owned, err := in.linkPMBins(pmBin, nil, []string{"tsc"}, "typescript", noUndo)
		if err != nil {
			t.Fatalf("linkPMBins: %v", err)
		}
		if !slices.Equal(owned, []string{"tsc"}) {
			t.Errorf("owned = %v, want [tsc] only: the package's ownership was already known", owned)
		}
	})
}

// TestOwnedBins_SurvivesAReinstall pins the union that keeps ownership across
// an update. A reinstall over an existing binary creates no new entry, so the
// diff alone reports nothing; since uninstall acts only on the recorded
// footprint, letting the diff erase the record orphans the binary forever.
func TestOwnedBins_SurvivesAReinstall(t *testing.T) {
	t.Run("a_reinstall_that_added_nothing_keeps_the_recorded_bins", func(t *testing.T) {
		dir := binDirWith(t, "tsc", "tsserver")

		owned := ownedBins(dir, nil, []string{"tsc", "tsserver"}, "tsc")
		if !slices.Equal(owned, []string{"tsc", "tsserver"}) {
			t.Errorf("ownedBins = %v, want [tsc tsserver]: an empty diff must not erase ownership", owned)
		}
	})
	t.Run("a_recorded_bin_the_new_version_dropped_is_released", func(t *testing.T) {
		dir := binDirWith(t, "tsc")

		owned := ownedBins(dir, nil, []string{"tsc", "tsserver"}, "tsc")
		if !slices.Equal(owned, []string{"tsc"}) {
			t.Errorf("ownedBins = %v, want [tsc]: tsserver is gone from the dir, so it is not owned", owned)
		}
	})
	t.Run("the_diff_and_the_record_union", func(t *testing.T) {
		dir := binDirWith(t, "tsc", "tsgo")

		owned := ownedBins(dir, []string{"tsgo"}, []string{"tsc"}, "tsc")
		if !slices.Equal(owned, []string{"tsc", "tsgo"}) {
			t.Errorf("ownedBins = %v, want [tsc tsgo]", owned)
		}
	})
	t.Run("an_erased_record_repairs_itself_from_the_conventional_name", func(t *testing.T) {
		dir := binDirWith(t, "jq")

		owned := ownedBins(dir, nil, nil, "jq")
		if !slices.Equal(owned, []string{"jq"}) {
			t.Errorf("ownedBins = %v, want [jq]: nothing recorded and nothing added, so the fallback applies", owned)
		}
	})
	t.Run("the_fallback_is_a_last_resort", func(t *testing.T) {
		dir := binDirWith(t, "tsc", "typescript")

		owned := ownedBins(dir, nil, []string{"tsc"}, "typescript")
		if !slices.Equal(owned, []string{"tsc"}) {
			t.Errorf("owned = %v, want [tsc] only: ownership was known, so a same-named binary is not absorbed", owned)
		}
	})
}

// TestInstallManual_ReinstallKeepsTheRecordedBins drives the whole manual
// source through a script that installs two bins, then re-runs it with the
// files already there. The second pass is the one an update takes: its diff is
// empty, and before the union it recorded the probe name alone — silently
// orphaning every other bin the entry owned.
func TestInstallManual_ReinstallKeepsTheRecordedBins(t *testing.T) {
	dir := t.TempDir()
	in := &installer{toolsDir: dir, output: func(string) {}}
	if err := ensureManagedDirs(in.toolsDir, in.binDir()); err != nil {
		t.Fatal(err)
	}
	tool := &Tool{
		Source:  SourceManual,
		Version: "1.0.0",
		Install: `printf '#!/bin/sh\n' > "$BIN/tsgo" && printf '#!/bin/sh\n' > "$BIN/tsgo-lsp" && chmod 0755 "$BIN/tsgo" "$BIN/tsgo-lsp"`,
		Probe:   "tsgo",
	}

	first, err := in.installManual(t.Context(), "tsgo", tool, nil)
	if err != nil {
		t.Fatalf("installManual (first): %v", err)
	}
	if !slices.Equal(first, []string{"tsgo", "tsgo-lsp"}) {
		t.Fatalf("installManual (first) = %v, want [tsgo tsgo-lsp]", first)
	}

	second, err := in.installManual(t.Context(), "tsgo", tool, first)
	if err != nil {
		t.Fatalf("installManual (second): %v", err)
	}
	if !slices.Equal(second, []string{"tsgo", "tsgo-lsp"}) {
		t.Errorf("installManual (reinstall) = %v, want [tsgo tsgo-lsp]: an update must not drop a recorded bin", second)
	}
}

// binDirWith creates the engine bin dir holding the named entries and returns
// its path.
func binDirWith(t *testing.T, names ...string) string {
	t.Helper()
	in := &installer{toolsDir: t.TempDir()}
	if err := os.MkdirAll(in.binDir(), managedDirMode); err != nil {
		t.Fatal(err)
	}
	for _, n := range names {
		if err := os.WriteFile(filepath.Join(in.binDir(), n), []byte("x"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	return in.binDir()
}

// pmBinWith creates the package manager's bin dir holding the named entries,
// plus the engine bin dir the links land in, and returns the pm bin path.
func pmBinWith(t *testing.T, in *installer, names ...string) string {
	t.Helper()
	pmBin := filepath.Join(in.toolsDir, "npm", "bin")
	if err := os.MkdirAll(pmBin, managedDirMode); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(in.binDir(), managedDirMode); err != nil {
		t.Fatal(err)
	}
	for _, n := range names {
		if err := os.WriteFile(filepath.Join(pmBin, n), []byte("x"), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	return pmBin
}

// TestPruneOldVersions_RetainsTheNewestOnDiskNotTheHighestName pins which
// superseded version the retention keeps. It is the tree a bad update falls
// back to, and the one that earned that role is the one most recently
// installed — which is not the highest version string: a deliberate downgrade
// installs an older number last, and keeping the higher name instead would
// discard the version the operator just chose.
func TestPruneOldVersions_RetainsTheNewestOnDiskNotTheHighestName(t *testing.T) {
	dir := t.TempDir()
	out := &collector{}
	in := &installer{toolsDir: dir, output: out.add}
	root := filepath.Join(in.optDir(), "tool")
	// v1.0.0 was installed most recently despite the lower version string.
	ages := map[string]time.Duration{
		"v3.0.0": 0, "v1.0.0": time.Hour, "v2.0.0": 48 * time.Hour,
	}
	for name, age := range ages {
		p := filepath.Join(root, name)
		if err := os.MkdirAll(p, managedDirMode); err != nil {
			t.Fatal(err)
		}
		when := time.Now().Add(-age)
		if err := os.Chtimes(p, when, when); err != nil {
			t.Fatal(err)
		}
	}

	in.pruneOldVersions("tool", "v3.0.0", 1)

	if _, err := os.Stat(filepath.Join(root, "v1.0.0")); err != nil {
		t.Errorf("the most recently installed previous version was pruned: %v", err)
	}
	if _, err := os.Stat(filepath.Join(root, "v2.0.0")); !os.IsNotExist(err) {
		t.Errorf("stat of the older previous version = %v, want it pruned", err)
	}
	if got := out.joined(); got != "pruned old version tool/v2.0.0" {
		t.Errorf("prune report = %q, want %q", got, "pruned old version tool/v2.0.0")
	}
}

// TestRunShell_streamsEveryLineOfCommandOutput pins the install log. The
// command's own output is the only diagnosis an operator gets for a manual
// install, and the last line of a failing script is routinely the one without a
// trailing newline — a shell's `printf` of an error, or output cut off when the
// process died.
func TestRunShell_streamsEveryLineOfCommandOutput(t *testing.T) {
	out := &collector{}
	in := &installer{toolsDir: t.TempDir(), output: out.add}

	err := in.runShell(t.Context(), `printf 'first line\nlast line without a newline'`,
		"1.0.0", filepath.Join(in.optDir(), "tool"))
	if err != nil {
		t.Fatalf("runShell: %v", err)
	}
	if got := out.joined(); got != "first line\nlast line without a newline" {
		t.Errorf("streamed output = %q, want both lines", got)
	}
}

// TestRunShell_namesTheRunningArchitecture pins the ARCH_* variables an install
// command interpolates into a download URL. Getting the architecture backwards
// downloads a working binary for the wrong machine, which installs cleanly and
// fails at exec.
func TestRunShell_namesTheRunningArchitecture(t *testing.T) {
	if runtime.GOARCH != "amd64" && runtime.GOARCH != "arm64" {
		t.Skipf("the ARCH_* variables spell only amd64 and arm64; GOARCH here is %s", runtime.GOARCH)
	}
	out := &collector{}
	in := &installer{toolsDir: t.TempDir(), output: out.add}

	err := in.runShell(t.Context(), `printf '%s\n' "$ARCH_AMD64_OR_ARM64"`,
		"1.0.0", filepath.Join(in.optDir(), "tool"))
	if err != nil {
		t.Fatalf("runShell: %v", err)
	}
	if got := out.joined(); got != runtime.GOARCH {
		t.Errorf("ARCH_AMD64_OR_ARM64 = %q, want %q", got, runtime.GOARCH)
	}
}

// TestUninstall_ReportsWhatItRemoved pins the uninstall's account of itself.
// Every line here names something that is now gone, and the closing line is
// what says the removal completed rather than stopped halfway.
func TestUninstall_ReportsWhatItRemoved(t *testing.T) {
	out := &collector{}
	in := &installer{toolsDir: t.TempDir(), output: out.add}
	if err := os.MkdirAll(in.binDir(), managedDirMode); err != nil {
		t.Fatal(err)
	}
	target := filepath.Join(in.optDir(), "tool", "1.0.0", "tool")
	if err := os.MkdirAll(filepath.Dir(target), managedDirMode); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(target, []byte("#!/bin/sh\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := in.linkBin("tool", target); err != nil {
		t.Fatal(err)
	}

	st := &ToolStatus{Bins: []string{"tool"}}
	if err := in.uninstall(t.Context(), "tool", &Tool{Source: SourceManual}, st); err != nil {
		t.Fatalf("uninstall: %v", err)
	}
	if got := out.joined(); got != "removed tool\nuninstalled tool" {
		t.Errorf("uninstall report = %q, want the removed bin and the completion line", got)
	}
	if _, err := os.Lstat(filepath.Join(in.binDir(), "tool")); !os.IsNotExist(err) {
		t.Errorf("lstat of the PATH entry = %v, want it removed", err)
	}
	if _, err := os.Stat(filepath.Join(in.optDir(), "tool")); !os.IsNotExist(err) {
		t.Errorf("stat of the opt tree = %v, want it removed", err)
	}
}

// TestUninstall_AFailedUninstallCommandStillRemovesTheFootprint: the
// script's failure is the returned error, and the recorded bin link and opt
// tree still go, since nothing retries the removal.
func TestUninstall_AFailedUninstallCommandStillRemovesTheFootprint(t *testing.T) {
	in, target := ownershipInstaller(t)
	if err := in.linkBin("tool", target); err != nil {
		t.Fatal(err)
	}
	tool := &Tool{Source: SourceManual, Version: "1", Uninstall: "exit 1"}
	err := in.uninstall(t.Context(), "tool", tool, &ToolStatus{Bins: []string{"tool"}})
	if !errors.Is(err, errBackendUninstall) || !strings.Contains(err.Error(), "uninstall command of tool") {
		t.Errorf("uninstall = %v, want the failed command as the error", err)
	}
	if _, err := os.Lstat(filepath.Join(in.binDir(), "tool")); !os.IsNotExist(err) {
		t.Errorf("bin link after the removal: %v, want it removed", err)
	}
	if _, err := os.Lstat(filepath.Join(in.optDir(), "tool")); !os.IsNotExist(err) {
		t.Errorf("opt tree after the removal: %v, want it removed", err)
	}
}

// tarGz builds a gzipped tarball whose members are the given paths, each an
// executable holding its content.
func tarGz(t *testing.T, members map[string]string) []byte {
	t.Helper()
	var buf bytes.Buffer
	gz := gzip.NewWriter(&buf)
	tw := tar.NewWriter(gz)
	for _, name := range slices.Sorted(maps.Keys(members)) {
		content := members[name]
		hdr := &tar.Header{Name: name, Mode: 0o755, Size: int64(len(content))}
		if err := tw.WriteHeader(hdr); err != nil {
			t.Fatalf("Setup: %v", err)
		}
		if _, err := tw.Write([]byte(content)); err != nil {
			t.Fatalf("Setup: %v", err)
		}
	}
	if err := tw.Close(); err != nil {
		t.Fatalf("Setup: %v", err)
	}
	if err := gz.Close(); err != nil {
		t.Fatalf("Setup: %v", err)
	}
	return buf.Bytes()
}

// TestInstallFromSpec_InfersTheFormatFromTheAssetName drives the real
// download, extract and link path on the shape that failed on a live volume:
// an aqua definition with no format field, a tar.gz asset, and declared files
// nested under the archive's top directory. While an absent format meant raw,
// the tarball was written out verbatim under the first declared name and the
// declared-file check failed on the nested path.
func TestInstallFromSpec_InfersTheFormatFromTheAssetName(t *testing.T) {
	top := "prometheus-3.14.0.linux-" + runtime.GOARCH
	tarball := tarGz(t, map[string]string{
		top + "/prometheus": "#!/bin/sh\necho prometheus\n",
		top + "/promtool":   "#!/bin/sh\necho promtool\n",
	})
	srv := httptest.NewTestServer(t, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write(tarball)
	}))
	// Client() is what starts the server and fills in srv.URL.
	in := &installer{toolsDir: t.TempDir(), client: srv.Client(), output: func(string) {}}
	aq := &AquaPackage{
		Type: aquaTypeHTTP, RepoOwner: "prometheus", RepoName: "prometheus",
		URL: srv.URL + "/prometheus-{{trimV .Version}}.{{.OS}}-{{.Arch}}.tar.gz",
		Files: []AquaFile{
			{Name: "prometheus", Src: "prometheus-{{trimV .Version}}.{{.OS}}-{{.Arch}}/prometheus"},
			{Name: "promtool", Src: "prometheus-{{trimV .Version}}.{{.OS}}-{{.Arch}}/promtool"},
		},
	}
	spec, err := aq.ResolveSpec("v3.14.0")
	if err != nil {
		t.Fatalf("ResolveSpec: %v", err)
	}
	if spec.Format != "tar.gz" {
		t.Errorf("ResolveSpec Format = %q, want tar.gz inferred from the asset name", spec.Format)
	}

	bins, _, err := in.installFromSpec(t.Context(), "promtool", "v3.14.0", spec)
	if err != nil {
		t.Fatalf("installFromSpec: %v", err)
	}
	if want := []string{"prometheus", "promtool"}; !slices.Equal(bins, want) {
		t.Errorf("installFromSpec bins = %v, want %v", bins, want)
	}
	versDir := filepath.Join(in.optDir(), "promtool", "v3.14.0")
	for _, f := range []string{"prometheus", "promtool"} {
		if _, err := os.Stat(filepath.Join(versDir, top, f)); err != nil {
			t.Errorf("declared file %s/%s missing after extract: %v", top, f, err)
		}
	}
	body, err := os.ReadFile(filepath.Join(in.binDir(), "promtool"))
	if err != nil {
		t.Fatalf("bin/promtool does not resolve: %v", err)
	}
	if string(body) != "#!/bin/sh\necho promtool\n" {
		t.Errorf("bin/promtool resolves to %q, want the extracted promtool", body)
	}
}

// shortFormatPackage is an http definition declaring format and serving
// body as its one asset, for the tests that drive a declared short spelling
// through the whole install path.
func shortFormatPackage(t *testing.T, format string, body []byte) (*installer, *AquaPackage) {
	t.Helper()
	srv := httptest.NewTestServer(t, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write(body)
	}))
	in := &installer{toolsDir: t.TempDir(), client: srv.Client(), output: func(string) {}}
	return in, &AquaPackage{
		Type: aquaTypeHTTP, RepoOwner: "vendor", RepoName: "tool",
		URL:    srv.URL + "/tool-{{trimV .Version}}.{{.Format}}",
		Format: format,
		Files:  []AquaFile{{Name: "tool", Src: "tool-{{trimV .Version}}/tool"}},
	}
}

// TestInstallFromSpec_ExtractsADeclaredShortFormat pins that a definition
// declaring tgz still installs now that the extractor knows the long names
// only: the canonical name is decided once, where the spec is built.
func TestInstallFromSpec_ExtractsADeclaredShortFormat(t *testing.T) {
	tarball := tarGz(t, map[string]string{"tool-1.0.0/tool": "#!/bin/sh\necho tool\n"})
	in, aq := shortFormatPackage(t, "tgz", tarball)
	spec, err := aq.ResolveSpec("v1.0.0")
	if err != nil {
		t.Fatalf("ResolveSpec: %v", err)
	}
	if !strings.HasSuffix(spec.URL, "/tool-1.0.0.tgz") {
		t.Errorf("URL = %q, want the declared tgz spelling in the asset name", spec.URL)
	}

	bins, _, err := in.installFromSpec(t.Context(), "tool", "v1.0.0", spec)
	if err != nil {
		t.Fatalf("installFromSpec with a declared tgz: %v", err)
	}
	if want := []string{"tool"}; !slices.Equal(bins, want) {
		t.Errorf("installFromSpec bins = %v, want %v", bins, want)
	}
	body, err := os.ReadFile(filepath.Join(in.binDir(), "tool"))
	if err != nil {
		t.Fatalf("bin/tool does not resolve: %v", err)
	}
	if string(body) != "#!/bin/sh\necho tool\n" {
		t.Errorf("bin/tool resolves to %q, want the extracted tool", body)
	}
}

// TestResolveSpec_RefusesAnUnextractableFormat pins that a definition
// declaring tlz4, which the extractor has no lz4 for, is refused when the
// spec is built, naming the field and not the definition's value.
func TestResolveSpec_RefusesAnUnextractableFormat(t *testing.T) {
	_, aq := shortFormatPackage(t, "tlz4", nil)
	_, err := aq.ResolveSpec("v1.0.0")
	if err == nil || err.Error() != "aqua: format is not supported" {
		t.Fatalf("ResolveSpec with a declared tlz4 = %v, want the format refused", err)
	}
}

// TestExtractAndSwap_RefusesAnArtifactMissingADeclaredFileBeforePublishing
// pins where the declared-file check runs: on the staging tree, before the
// swap. An artifact lacking a declared file therefore never displaces the
// live version and leaves nothing on disk — measured on a 107 MB tarball
// that a post-publish check had left under the version directory.
func TestExtractAndSwap_RefusesAnArtifactMissingADeclaredFileBeforePublishing(t *testing.T) {
	// The declared path names a top directory the archive does not have.
	defective := tarGz(t, map[string]string{"elsewhere/tool": "#!/bin/sh\necho defective\n"})
	spec := &InstallSpec{Format: "tar.gz", Files: []AquaFile{{Name: "tool", Src: "tool-1.0.0/tool"}}}

	t.Run("a same-version reinstall keeps the live tree", func(t *testing.T) {
		base := t.TempDir()
		in := &installer{toolsDir: filepath.Join(base, "tools"), output: func(string) {}}
		live := filepath.Join(base, "live-download")
		if err := os.WriteFile(live, []byte("#!/bin/sh\necho live\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		liveSpec := &InstallSpec{Format: formatRaw, Files: []AquaFile{{Name: "tool"}}}
		versDir, declared, err := in.extractAndSwap(t.Context(), "tool", "1.0.0", liveSpec, openArtifact(t, live))
		if err != nil {
			t.Fatalf("baseline publish: %v", err)
		}
		if _, err := in.linkDeclaredBins(versDir, declared); err != nil {
			t.Fatalf("baseline link: %v", err)
		}
		artifact := filepath.Join(base, "tool.tar.gz")
		if err := os.WriteFile(artifact, defective, 0o600); err != nil {
			t.Fatal(err)
		}

		_, _, err = in.extractAndSwap(t.Context(), "tool", "1.0.0", spec, openArtifact(t, artifact))
		if err == nil || !strings.Contains(err.Error(), "missing after extract") {
			t.Fatalf("reinstall from a defective artifact = %v, want the missing declared file refused", err)
		}
		body, rerr := os.ReadFile(filepath.Join(versDir, "tool"))
		if rerr != nil {
			t.Fatalf("the live version tree was displaced: %v", rerr)
		}
		if string(body) != "#!/bin/sh\necho live\n" {
			t.Errorf("version tree holds %q, want the version that was live", body)
		}
		if got := dirNames(t, filepath.Join(in.optDir(), "tool")); !slices.Equal(got, []string{"1.0.0"}) {
			t.Errorf("opt/tool holds %v, want only the live 1.0.0: the refused artifact left residue", got)
		}
		onPath, perr := os.ReadFile(filepath.Join(in.binDir(), "tool"))
		if perr != nil {
			t.Fatalf("bin/tool no longer resolves: %v", perr)
		}
		if string(onPath) != "#!/bin/sh\necho live\n" {
			t.Errorf("bin/tool resolves to %q, want the live version", onPath)
		}
	})

	t.Run("a first install leaves nothing on disk", func(t *testing.T) {
		base := t.TempDir()
		in := &installer{toolsDir: filepath.Join(base, "tools"), output: func(string) {}}
		artifact := filepath.Join(base, "tool.tar.gz")
		if err := os.WriteFile(artifact, defective, 0o600); err != nil {
			t.Fatal(err)
		}

		_, _, err := in.extractAndSwap(t.Context(), "tool", "1.0.0", spec, openArtifact(t, artifact))
		if err == nil || !strings.Contains(err.Error(), "missing after extract") {
			t.Fatalf("install from a defective artifact = %v, want the missing declared file refused", err)
		}
		if got := dirNames(t, filepath.Join(in.optDir(), "tool")); len(got) != 0 {
			t.Errorf("opt/tool holds %v after a refused first install, want nothing", got)
		}
	})
}

// dirNames returns dir's entry names, sorted; a missing dir reads as empty.
func dirNames(t *testing.T, dir string) []string {
	t.Helper()
	entries, err := os.ReadDir(dir)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		t.Fatal(err)
	}
	names := make([]string, 0, len(entries))
	for _, e := range entries {
		names = append(names, e.Name())
	}
	return names
}

// TestExtractAndSwap_RefusesADeclaredNameThatIsNotAPathComponent pins the
// grammar of files[].name, which the registry supplies and which becomes
// bin/<name>: the publish removes whatever sits at that path before linking,
// and the single-file formats write the artifact to staging/<name>, so a name
// carrying a separator reaches outside both. Refused before anything is
// extracted, so not even the tool's opt dir exists afterwards.
func TestExtractAndSwap_RefusesADeclaredNameThatIsNotAPathComponent(t *testing.T) {
	names := map[string]string{
		"empty": "", "dot": ".", "dotdot": "..",
		"traversal": "../escape", "nested": "bin/tool", "absolute": "/tool",
		"backslash": `bin\tool`,
	}
	for desc, name := range names {
		t.Run(desc, func(t *testing.T) {
			base := t.TempDir()
			in := &installer{toolsDir: filepath.Join(base, "tools"), output: func(string) {}}
			artifact := filepath.Join(base, "download")
			if err := os.WriteFile(artifact, []byte("#!/bin/sh\n"), 0o600); err != nil {
				t.Fatal(err)
			}
			spec := &InstallSpec{Format: formatRaw, Files: []AquaFile{{Name: name}}}

			_, _, err := in.extractAndSwap(t.Context(), "tool", "1.0.0", spec, openArtifact(t, artifact))
			if err == nil || err.Error() != "declared file files[0] is not named by one path component" {
				t.Fatalf("extractAndSwap(name %q) = %v, want the name refused", name, err)
			}
			if _, serr := os.Stat(in.optDir()); !errors.Is(serr, os.ErrNotExist) {
				t.Errorf("stat opt after refusing name %q = %v, want it never created", name, serr)
			}
		})
	}
}

// TestExtractAndSwap_restoresThePreviousTreeWhenTheCommitBarrierFails pins the
// same-version reinstall window. The publish renames the live tree aside before
// moving the new one in, so between those two renames the tool exists only under
// the backup name: a commit barrier that fails there and does NOT put it back
// leaves the version the state file still names missing from disk entirely, and
// the fallback the retention policy kept is not the version that was running.
func TestExtractAndSwap_restoresThePreviousTreeWhenTheCommitBarrierFails(t *testing.T) {
	base := t.TempDir()
	in := &installer{toolsDir: filepath.Join(base, "tools"), output: func(string) {}}
	spec := &InstallSpec{Format: formatRaw, Files: []AquaFile{{Name: "tool"}}}
	first := filepath.Join(base, "first-download")
	if err := os.WriteFile(first, []byte("#!/bin/sh\necho live\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	versDir, _, err := in.extractAndSwap(t.Context(), "tool", "1.0.0", spec, openArtifact(t, first))
	if err != nil {
		t.Fatalf("baseline publish: %v", err)
	}

	// Fail only the barrier that commits the publishing rename, so the
	// staging flush before it still succeeds.
	swapBarriers(t, nil, func(p string) error {
		if filepath.Base(p) == "tool" && filepath.Base(filepath.Dir(p)) == "opt" {
			return enospc(p)
		}
		return syncDir(p)
	}, nil)
	second := filepath.Join(base, "second-download")
	if err := os.WriteFile(second, []byte("#!/bin/sh\necho replacement\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	_, _, err = in.extractAndSwap(t.Context(), "tool", "1.0.0", spec, openArtifact(t, second))
	if err == nil || !strings.Contains(err.Error(), "commit install") {
		t.Fatalf("reinstall = %v, want the commit barrier failure", err)
	}
	body, rerr := os.ReadFile(filepath.Join(versDir, "tool"))
	if rerr != nil {
		t.Fatalf("the live version tree was not restored: %v", rerr)
	}
	if string(body) != "#!/bin/sh\necho live\n" {
		t.Errorf("restored tree holds %q, want the version that was live", body)
	}
}

func TestRunStreamed_FailureCarriesOutputTail(t *testing.T) {
	const cgoErr = "gcc_libinit.c:7:10: fatal error: pthread.h: No such file or directory"
	cases := map[string]struct {
		script       string
		wantNil      bool
		wantExact    string
		wantContains []string
		wantAbsent   []string
		wantLine     string
		maxLen       int
	}{
		"a compiler error reaches the error": {
			script:       "echo '# runtime/cgo'; echo '" + cgoErr + "' >&2; exit 1",
			wantContains: []string{cgoErr},
			wantLine:     cgoErr,
		},
		"a long output keeps its end": {
			script:       `i=0; while [ $i -lt 400 ]; do echo "noise line $i"; i=$((i+1)); done; echo 'LAST: the real cause'; exit 2`,
			wantContains: []string{"LAST: the real cause", "(..."},
			wantAbsent:   []string{"noise line 0 "},
			maxLen:       len("sh failed: exit status 2 (...)") + maxCommandOutput,
		},
		"a cut lands on a rune boundary": {
			script:       `i=0; while [ $i -lt 600 ]; do printf '€'; i=$((i+1)); done; exit 1`,
			wantContains: []string{"€"},
		},
		"a silent failure names only its exit": {
			script:    "exit 3",
			wantExact: "sh failed: exit status 3",
		},
		"a window cut mid-rune drops the partial rune": {
			script: `printf '€€'; i=0; while [ $i -lt 998 ]; do echo; i=$((i+1)); done; exit 1`,
		},
		"a success returns nil": {
			script:  "echo ok",
			wantNil: true,
		},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			var lines []string
			in := &installer{output: func(l string) { lines = append(lines, l) }}
			cmd := exec.CommandContext(t.Context(), "/bin/sh", "-c", tc.script)

			err := in.runStreamed(t.Context(), cmd, "sh")

			if tc.wantNil {
				if err != nil {
					t.Errorf("runStreamed(%q) error = %q, want nil", tc.script, err)
				}
				return
			}
			if err == nil {
				t.Fatalf("runStreamed(%q) error = nil, want a failure", tc.script)
			}
			msg := err.Error()
			if !errors.As(err, new(*exec.ExitError)) {
				t.Errorf("runStreamed(%q) error = %q, want it to wrap *exec.ExitError", tc.script, msg)
			}
			if tc.wantExact != "" && msg != tc.wantExact {
				t.Errorf("runStreamed(%q) error = %q, want %q", tc.script, msg, tc.wantExact)
			}
			for _, s := range tc.wantContains {
				if !strings.Contains(msg, s) {
					t.Errorf("runStreamed(%q) error = %q, want it to contain %q", tc.script, msg, s)
				}
			}
			for _, s := range tc.wantAbsent {
				if strings.Contains(msg, s) {
					t.Errorf("runStreamed(%q) error = %q, want it without %q", tc.script, msg, s)
				}
			}
			if strings.Contains(msg, "\n") {
				t.Errorf("runStreamed(%q) error = %q, want a single line", tc.script, msg)
			}
			if !utf8.ValidString(msg) || strings.ContainsRune(msg, utf8.RuneError) {
				t.Errorf("runStreamed(%q) error = %q, want valid UTF-8 with no replacement rune", tc.script, msg)
			}
			if tc.maxLen > 0 && len(msg) > tc.maxLen {
				t.Errorf("runStreamed(%q) error is %d bytes, want at most %d", tc.script, len(msg), tc.maxLen)
			}
			if tc.wantLine != "" && !slices.Contains(lines, tc.wantLine) {
				t.Errorf("runStreamed(%q) streamed %q, want the line %q", tc.script, lines, tc.wantLine)
			}
		})
	}
}

func TestRunStreamed_CancelEndsTheRunAndNamesTheCancel(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	var lines []string
	in := &installer{output: func(l string) {
		lines = append(lines, l)
		cancel()
	}}
	cmd := exec.CommandContext(ctx, "/bin/sh", "-c", "echo started; sleep 600 & sleep 600")
	start := time.Now()

	err := in.runStreamed(ctx, cmd, "sh")

	if !errors.Is(err, context.Canceled) {
		t.Errorf("runStreamed(cancelled) error = %v, want it to wrap context.Canceled", err)
	}
	if err != nil && !strings.HasPrefix(err.Error(), "sh failed: ") {
		t.Errorf("runStreamed(cancelled) error = %q, want the %q label", err, "sh")
	}
	if took := time.Since(start); took > 30*time.Second {
		t.Errorf("runStreamed(cancelled) took %s, want it to end on SIGTERM well inside the grace", took)
	}
	if !slices.Contains(lines, "started") {
		t.Errorf("runStreamed(cancelled) streamed %q, want the line %q", lines, "started")
	}
}

// TestRunCaptured: stdout comes back whole and apart from stderr, whose end a
// failure keeps; a stdout past captureCap fails the run.
func TestRunCaptured(t *testing.T) {
	t.Run("separate streams", func(t *testing.T) {
		cmd := exec.CommandContext(t.Context(), "/bin/sh", "-c", "echo out; echo 'E: boom' >&2; exit 1")
		out, stderr, err := runCaptured(t.Context(), cmd, nil)
		if ee, ok := errors.AsType[*exec.ExitError](err); !ok || ee.ExitCode() != 1 {
			t.Errorf("runCaptured error = %v, want exit status 1", err)
		}
		if out != "out\n" {
			t.Errorf("runCaptured stdout = %q, want %q", out, "out\n")
		}
		if stderr != "E: boom\n" {
			t.Errorf("runCaptured stderr = %q, want %q", stderr, "E: boom\n")
		}
	})
	t.Run("stdout past the cap", func(t *testing.T) {
		script := fmt.Sprintf("head -c %d /dev/zero", captureCap+1)
		cmd := exec.CommandContext(t.Context(), "/bin/sh", "-c", script)
		out, _, err := runCaptured(t.Context(), cmd, nil)
		if !errors.Is(err, errCaptureOverflow) {
			t.Errorf("runCaptured error = %v, want errCaptureOverflow", err)
		}
		if out != "" {
			t.Errorf("runCaptured stdout = %d bytes, want none past the cap", len(out))
		}
	})
	t.Run("stdout at the cap", func(t *testing.T) {
		script := fmt.Sprintf("head -c %d /dev/zero", captureCap)
		cmd := exec.CommandContext(t.Context(), "/bin/sh", "-c", script)
		out, _, err := runCaptured(t.Context(), cmd, nil)
		if err != nil || len(out) != captureCap {
			t.Errorf("runCaptured = %d bytes, %v; want %d bytes and no error", len(out), err, captureCap)
		}
	})
}

// TestPMEnv_PinsUvToTheEngineManagedInterpreters pins which interpreter a
// pip: venv is built on: uv's discovery takes a PATH python3 or an ambient
// UV_PYTHON over a download (https://docs.astral.sh/uv/concepts/python-versions/),
// so an inherited value would decide the interpreter every venv links to.
func TestPMEnv_PinsUvToTheEngineManagedInterpreters(t *testing.T) {
	t.Setenv("PATH", "/synthetic/bin")
	t.Setenv("UV_PYTHON", "/usr/bin/python3")
	t.Setenv("UV_NO_MANAGED_PYTHON", "1")
	t.Setenv("UV_PYTHON_PREFERENCE", "system")
	t.Setenv("UV_MANAGED_PYTHON", "0")
	t.Setenv("UV_PYTHON_INSTALL_DIR", "/elsewhere")
	tools := t.TempDir()
	in := &installer{toolsDir: tools}

	got := map[string][]string{}
	for _, kv := range in.pmEnv() {
		k, v, _ := strings.Cut(kv, "=")
		got[k] = append(got[k], v)
	}

	if v := got["UV_MANAGED_PYTHON"]; !slices.Equal(v, []string{"1"}) {
		t.Errorf("UV_MANAGED_PYTHON = %q, want exactly [\"1\"]", v)
	}
	wantDir := filepath.Join(tools, "python", "interpreters")
	if v := got["UV_PYTHON_INSTALL_DIR"]; !slices.Equal(v, []string{wantDir}) {
		t.Errorf("UV_PYTHON_INSTALL_DIR = %q, want exactly [%q]", v, wantDir)
	}
	for _, k := range []string{"UV_PYTHON", "UV_NO_MANAGED_PYTHON", "UV_PYTHON_PREFERENCE"} {
		if v, ok := got[k]; ok {
			t.Errorf("%s = %q, want the ambient value dropped", k, v)
		}
	}
	if v := got["PATH"]; len(v) != 1 {
		t.Errorf("PATH set %d times, want exactly once", len(v))
	}
}

// TestPMEnv_KeepsTheAmbientCacheSettings pins that a build uses the cache
// locations the server's environment chooses: of the variables that place a
// package manager's cache, pmEnv sets only GOPATH, under ToolsDir.
func TestPMEnv_KeepsTheAmbientCacheSettings(t *testing.T) {
	ambient := map[string]string{
		"GOMODCACHE":       "/srv/cache/go-mod",
		"GOCACHE":          "/srv/cache/go-build",
		"NPM_CONFIG_CACHE": "/srv/cache/npm",
		"UV_CACHE_DIR":     "/srv/cache/uv",
		"CARGO_HOME":       "/srv/cargo",
	}
	for k, v := range ambient {
		t.Setenv(k, v)
	}
	t.Setenv("GOPATH", "/srv/gopath")
	tools := t.TempDir()
	in := &installer{toolsDir: tools}

	got := map[string][]string{}
	for _, kv := range in.pmEnv() {
		k, v, _ := strings.Cut(kv, "=")
		got[k] = append(got[k], v)
	}

	for k, v := range ambient {
		if !slices.Equal(got[k], []string{v}) {
			t.Errorf("%s = %q, want the ambient [%q]", k, got[k], v)
		}
	}
	if want := filepath.Join(tools, "go"); !slices.Equal(got["GOPATH"], []string{want}) {
		t.Errorf("GOPATH = %q, want exactly [%q]", got["GOPATH"], want)
	}
}

// TestRunPM_PrefersTheManagedBackendOverTheServerPATH pins which npm, uv,
// cargo or go a backend install runs: the one the engine installed in bin/,
// and a same-name executable on the server's PATH only when bin/ has none.
func TestRunPM_PrefersTheManagedBackendOverTheServerPATH(t *testing.T) {
	ambient := t.TempDir()
	log := filepath.Join(t.TempDir(), "ran")
	stub := func(dir, who string) {
		script := "#!/bin/sh\necho " + who + " >> " + log + "\n"
		if err := os.WriteFile(filepath.Join(dir, "uv"), []byte(script), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	stub(ambient, "ambient")
	t.Setenv("PATH", ambient+string(os.PathListSeparator)+os.Getenv("PATH"))
	in := &installer{toolsDir: t.TempDir(), output: func(string) {}}

	if err := in.runPM(t.Context(), "uv", "--version"); err != nil {
		t.Fatalf("runPM with no managed uv: %v", err)
	}
	if err := os.MkdirAll(in.binDir(), managedDirMode); err != nil {
		t.Fatal(err)
	}
	stub(in.binDir(), "managed")
	if err := in.runPM(t.Context(), "uv", "--version"); err != nil {
		t.Fatalf("runPM with a managed uv: %v", err)
	}

	if got := readArgv(t, log); !slices.Equal(got, []string{"ambient", "managed"}) {
		t.Errorf("runPM ran %q, want [ambient managed]: the PATH uv only while bin/ has none", got)
	}
}

// fakeUV puts a uv on PATH that appends its argv to the returned file and
// publishes a runnable launcher x into UV_TOOL_BIN_DIR, as `uv tool install`
// does for a package whose entry point is x.
func fakeUV(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	argv := filepath.Join(dir, "argv")
	script := "#!/bin/sh\n" +
		"echo \"$*\" >> " + argv + "\n" +
		"printf '#!/bin/sh\\necho x 1.0.0\\n' > \"$UV_TOOL_BIN_DIR/x\"\n" +
		"chmod +x \"$UV_TOOL_BIN_DIR/x\"\n"
	if err := os.WriteFile(filepath.Join(dir, "uv"), []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	return argv
}

func readArgv(t *testing.T, path string) []string {
	t.Helper()
	data, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		t.Fatal(err)
	}
	return strings.Split(strings.TrimSuffix(string(data), "\n"), "\n")
}

// TestInstallPip_PassesThePythonRequest pins the uv argv: a Python request
// becomes `--python <req>` (https://docs.astral.sh/uv/reference/cli/#uv-tool-install),
// no request becomes `--python 3`, and the interpreter and venv dirs uv
// writes into exist with the managed mode before uv runs.
func TestInstallPip_PassesThePythonRequest(t *testing.T) {
	cases := []struct {
		name, python, want string
	}{
		{name: "with a request", python: "3.14", want: "tool install --reinstall --python 3.14 x==1.0.0"},
		{name: "without a request", python: "", want: "tool install --reinstall --python 3 x==1.0.0"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			argv := fakeUV(t)
			in := &installer{toolsDir: t.TempDir(), output: func(string) {}}
			if err := os.MkdirAll(in.binDir(), managedDirMode); err != nil {
				t.Fatal(err)
			}

			_, err := in.installPip(t.Context(), "x", &Tool{Source: "pip:x", Version: "1.0.0", Python: tc.python}, nil)
			if err != nil {
				t.Fatalf("installPip: %v", err)
			}
			if got := readArgv(t, argv); !slices.Equal(got, []string{tc.want}) {
				t.Errorf("uv argv = %q, want [%q]", got, tc.want)
			}
			for _, sub := range []string{"interpreters", "tools"} {
				dir := filepath.Join(in.toolsDir, "python", sub)
				if got := storedDirMode(t, dir); got != managedDirStoredMode {
					t.Errorf("mode of %s = %v, want %v", dir, got, managedDirStoredMode)
				}
			}
		})
	}
}

// TestInstallNpm_CreatesTheModuleTreeFirst pins that npm/lib/node_modules
// exists with the managed mode before npm runs: npm would otherwise create it
// under the caller's umask.
func TestInstallNpm_CreatesTheModuleTreeFirst(t *testing.T) {
	dir := t.TempDir()
	seen := filepath.Join(dir, "seen")
	script := "#!/bin/sh\n" +
		"if [ -d \"$NPM_CONFIG_PREFIX/lib/node_modules\" ]; then echo present > " + seen + "; else echo absent > " + seen + "; fi\n"
	if err := os.WriteFile(filepath.Join(dir, "npm"), []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	in := &installer{toolsDir: t.TempDir(), output: func(string) {}}

	if _, _, err := in.installNpm(t.Context(), "x", &Tool{Version: "1.0.0"}, nil); err != nil {
		t.Fatalf("installNpm: %v", err)
	}
	if got := readArgv(t, seen); !slices.Equal(got, []string{"present"}) {
		t.Errorf("node_modules when npm ran = %q, want [present]", got)
	}
	for _, d := range []string{npmLibDir(in.toolsDir), npmModulesDir(in.toolsDir)} {
		if got := storedDirMode(t, d); got != managedDirStoredMode {
			t.Errorf("mode of %s = %v, want %v", d, got, managedDirStoredMode)
		}
	}
}

// TestPruneSuperseded_prunesReleaseTrees pins that a release: source's
// versioned trees are retained like aqua's: release installs publish
// opt/<name>/<version> too, so without a prune each update leaks a tree.
func TestPruneSuperseded_prunesReleaseTrees(t *testing.T) {
	e := newTestEngine(t, nil)
	root := filepath.Join(e.inst.optDir(), "r")
	for name, age := range map[string]time.Duration{"v3.0.0": 0, "v2.0.0": time.Hour, "v1.0.0": 2 * time.Hour} {
		p := filepath.Join(root, name)
		if err := os.MkdirAll(p, managedDirMode); err != nil {
			t.Fatal(err)
		}
		when := time.Now().Add(-age)
		if err := os.Chtimes(p, when, when); err != nil {
			t.Fatal(err)
		}
	}

	e.pruneSuperseded("r", &Tool{Source: "release:github/o/r", Version: "v3.0.0"}, e.keepVersions)

	if _, err := os.Stat(filepath.Join(root, "v2.0.0")); err != nil {
		t.Errorf("the retained predecessor was pruned: %v", err)
	}
	if _, err := os.Stat(filepath.Join(root, "v1.0.0")); !os.IsNotExist(err) {
		t.Errorf("stat of the oldest release tree = %v, want it pruned", err)
	}
}

// tarGzWithRoot is tarGz with a "./" directory member dated mtime first, the
// shape a release built with `tar -C dir .` carries.
func tarGzWithRoot(t *testing.T, mtime time.Time, members map[string]string) []byte {
	t.Helper()
	var buf bytes.Buffer
	gz := gzip.NewWriter(&buf)
	tw := tar.NewWriter(gz)
	if err := tw.WriteHeader(&tar.Header{Name: "./", Typeflag: tar.TypeDir, Mode: 0o755, ModTime: mtime}); err != nil {
		t.Fatalf("Setup: %v", err)
	}
	for _, name := range slices.Sorted(maps.Keys(members)) {
		content := members[name]
		if err := tw.WriteHeader(&tar.Header{Name: "./" + name, Mode: 0o755, Size: int64(len(content)), ModTime: mtime}); err != nil {
			t.Fatalf("Setup: %v", err)
		}
		if _, err := tw.Write([]byte(content)); err != nil {
			t.Fatalf("Setup: %v", err)
		}
	}
	if err := tw.Close(); err != nil {
		t.Fatalf("Setup: %v", err)
	}
	if err := gz.Close(); err != nil {
		t.Fatalf("Setup: %v", err)
	}
	return buf.Bytes()
}

// TestInstallFromSpec_recordsTheActivationTime pins that a published version
// directory carries its install time: retention ranks predecessors by it, and an
// archive whose "./" member is dated 2019 would otherwise rank the newer
// predecessor oldest and prune it.
func TestInstallFromSpec_recordsTheActivationTime(t *testing.T) {
	old := time.Date(2019, 1, 1, 0, 0, 0, 0, time.UTC)
	assets := map[string][]byte{
		"/v1.0.0.tar.gz": tarGz(t, map[string]string{"tool": "#!/bin/sh\necho 1\n"}),
		"/v2.0.0.tar.gz": tarGzWithRoot(t, old, map[string]string{"tool": "#!/bin/sh\necho 2\n"}),
		"/v3.0.0.tar.gz": tarGz(t, map[string]string{"tool": "#!/bin/sh\necho 3\n"}),
	}
	srv := httptest.NewTestServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write(assets[r.URL.Path])
	}))
	in := &installer{toolsDir: t.TempDir(), client: srv.Client(), output: func(string) {}}
	root := filepath.Join(in.optDir(), "tool")
	for _, v := range []string{"v1.0.0", "v2.0.0", "v3.0.0"} {
		spec := &InstallSpec{URL: srv.URL + "/" + v + ".tar.gz", Format: "tar.gz", Files: []AquaFile{{Name: "tool", Src: "tool"}}}
		if _, _, err := in.installFromSpec(t.Context(), "tool", v, spec); err != nil {
			t.Fatalf("installFromSpec(%s): %v", v, err)
		}
		if v == "v2.0.0" {
			fi, err := os.Stat(filepath.Join(root, v))
			if err != nil {
				t.Fatal(err)
			}
			if d := time.Since(fi.ModTime()); d < 0 || d > time.Minute {
				t.Errorf("%s's directory mtime is %v, want its install time", v, fi.ModTime())
			}
		}
	}

	in.pruneOldVersions("tool", "v3.0.0", 1)

	if _, err := os.Stat(filepath.Join(root, "v2.0.0")); err != nil {
		t.Errorf("the most recently installed predecessor was pruned: %v", err)
	}
	if _, err := os.Stat(filepath.Join(root, "v1.0.0")); !os.IsNotExist(err) {
		t.Errorf("stat of the oldest install = %v, want it pruned", err)
	}
}

// DefaultKeepVersions is the count retain.Keep gives an unset KeepVersions.
func TestDefaultKeepVersions_isRetainsDefault(t *testing.T) {
	if got := retain.Keep(0); got != DefaultKeepVersions {
		t.Errorf("retain.Keep(0) = %d, want DefaultKeepVersions (%d)", got, DefaultKeepVersions)
	}
}

// A version may end in .old or .staging: residue names start with a dot,
// which no version can, so such an active tree is never swept.
func TestPruneOldVersions_keepsAnActiveVersionNamedLikeResidue(t *testing.T) {
	for _, current := range []string{"v1.0.old", "nightly.staging"} {
		in := &installer{toolsDir: t.TempDir(), output: func(string) {}}
		root := filepath.Join(in.optDir(), "tool")
		for _, n := range []string{current, "." + current + stagingSuffix, "." + current + backupSuffix} {
			if err := os.MkdirAll(filepath.Join(root, n), managedDirMode); err != nil {
				t.Fatal(err)
			}
		}

		in.pruneOldVersions("tool", current, 1)

		entries, err := os.ReadDir(root)
		if err != nil {
			t.Fatal(err)
		}
		if len(entries) != 1 || entries[0].Name() != current {
			t.Errorf("after pruning, opt/tool holds %v, want only the active %s", entries, current)
		}
	}
}

// A <version>.staging or <version>.old beside its own version's tree is a
// crashed install's residue, not a predecessor: its mtime is the crash's.
func TestPruneOldVersions_removesOldStyleResidue(t *testing.T) {
	in := &installer{toolsDir: t.TempDir(), output: func(string) {}}
	root := filepath.Join(in.optDir(), "tool")
	for name, age := range map[string]time.Duration{
		"v3.0.0": 0, "v2.0.0": 48 * time.Hour, "v3.0.0" + stagingSuffix: 47 * time.Hour, "v2.0.0" + backupSuffix: time.Hour,
	} {
		p := filepath.Join(root, name)
		if err := os.MkdirAll(p, managedDirMode); err != nil {
			t.Fatal(err)
		}
		when := time.Now().Add(-age)
		if err := os.Chtimes(p, when, when); err != nil {
			t.Fatal(err)
		}
	}

	in.pruneOldVersions("tool", "v3.0.0", 1)

	entries, err := os.ReadDir(root)
	if err != nil {
		t.Fatal(err)
	}
	var left []string
	for _, e := range entries {
		left = append(left, e.Name())
	}
	if !slices.Equal(left, []string{"v2.0.0", "v3.0.0"}) {
		t.Errorf("after pruning, opt/tool holds %v, want [v2.0.0 v3.0.0]", left)
	}
}

// Residue never shares a name with a version: publishing v1.0 twice, the second
// time over a backup, leaves a retained v1.0.old version alone.
func TestPublishStaged_leavesAVersionNamedLikeItsBackup(t *testing.T) {
	in := &installer{toolsDir: t.TempDir(), output: func(string) {}}
	root := filepath.Join(in.optDir(), "tool")
	versDir := filepath.Join(root, "v1.0")
	kept := filepath.Join(root, "v1.0.old", "tool")
	if err := os.MkdirAll(filepath.Dir(kept), managedDirMode); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(kept, []byte("v1.0.old"), 0o755); err != nil {
		t.Fatal(err)
	}
	for range 2 {
		staging := residue(versDir, stagingSuffix)
		if err := os.MkdirAll(staging, managedDirMode); err != nil {
			t.Fatal(err)
		}
		if err := in.publishStaged("tool", "v1.0", staging, versDir); err != nil {
			t.Fatalf("publishStaged: %v", err)
		}
	}
	if body, err := os.ReadFile(kept); err != nil || string(body) != "v1.0.old" {
		t.Errorf("the retained v1.0.old version = %q, %v; want it untouched", body, err)
	}
}

// noUndo is a linkPMBins undo for a link that succeeds.
func noUndo() error { return nil }

// A download that a killed process left goes at the next start, and nothing else
// in the folder does.
func TestNew_SweepsDownloadsThatWereCutShort(t *testing.T) {
	toolsDir := t.TempDir()
	for dir, file := range map[string]string{".dl-kiro-123": "artifact", ".dl-notes": "mine.txt", "mine": "artifact"} {
		if err := os.MkdirAll(filepath.Join(toolsDir, dir), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(toolsDir, dir, file), []byte("x"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	e, err := New(&Config{ConfigDir: t.TempDir(), ToolsDir: toolsDir})
	if err != nil {
		t.Fatal(err)
	}
	defer shutdownForTest(t, e)
	for file, want := range map[string]bool{".dl-kiro-123": false, ".dl-notes/mine.txt": true, "mine/artifact": true} {
		if _, err := os.Stat(filepath.Join(toolsDir, file)); (err == nil) != want {
			t.Errorf("%s: %v after New, want it kept: %v", file, err, want)
		}
	}
}

// A full disk that such a download filled is what keeps the next start from
// writing, so the sweep comes before the first write.
func TestNew_SweepsBeforeItWrites(t *testing.T) {
	configDir, toolsDir := t.TempDir(), t.TempDir()
	left := filepath.Join(toolsDir, ".dl-kiro-123")
	if err := os.Mkdir(left, 0o755); err != nil {
		t.Fatal(err)
	}
	// No file can take the place of a folder, so the first write fails.
	if err := os.Mkdir(filepath.Join(configDir, "tools.json"), 0o755); err != nil {
		t.Fatal(err)
	}
	if e, err := New(&Config{ConfigDir: configDir, ToolsDir: toolsDir}); err == nil {
		shutdownForTest(t, e)
		t.Fatal("New with a folder for tools.json = nil")
	}
	if _, err := os.Stat(left); !os.IsNotExist(err) {
		t.Errorf("the download that was cut short: %v, want it gone", err)
	}
}

// TestDownloadOnce_TheSpeedOfTheLineIsNoLimit pins that a slow download ends well
// however long it takes, and that one to which nothing comes is ended and tried
// again.
func TestDownloadOnce_TheSpeedOfTheLineIsNoLimit(t *testing.T) {
	prev := downloadStall
	t.Cleanup(func() { downloadStall = prev })
	downloadStall = 2 * time.Second
	var asked atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		asked.Add(1)
		for range 8 {
			fmt.Fprint(w, "x")
			_ = http.NewResponseController(w).Flush()
			select {
			case <-time.After(500 * time.Millisecond):
			case <-r.Context().Done():
				return
			}
		}
		if r.URL.Path == "/stops" {
			<-r.Context().Done()
		}
	}))
	t.Cleanup(srv.Close)
	client := srv.Client()
	client.Timeout = 3 * time.Second
	in := &installer{client: client, output: func(string) {}}
	dest := filepath.Join(t.TempDir(), "artifact")
	if err := in.download(t.Context(), weburl.New(srv.URL+"/slow"), dest); err != nil {
		t.Errorf("a download of four seconds = %v, want it whole", err)
	}
	if data, err := os.ReadFile(dest); err != nil || len(data) != 8 {
		t.Errorf("the file has %d bytes, %v; want 8", len(data), err)
	}
	asked.Store(0)
	if err := in.download(t.Context(), weburl.New(srv.URL+"/stops"), dest); err == nil || !strings.Contains(err.Error(), "the download stalled: nothing came for 2s") {
		t.Errorf("a download that stops = %v, want it named", err)
	}
	if got := asked.Load(); got != 2 {
		t.Errorf("asked %d times, want a second try", got)
	}
}
