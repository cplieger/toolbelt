package systembin

import (
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

// stub stages an executable stand-in for an image-baked binary and points
// Dirs at it for the rest of the test. It reassigns a package var, so a test
// using it must not call t.Parallel.
func stub(t *testing.T, name, script string) string {
	t.Helper()
	dir := t.TempDir()
	path := filepath.Join(dir, name)
	if err := os.WriteFile(path, []byte(script), 0o755); err != nil {
		t.Fatalf("Setup: stage %s stub: %v", name, err)
	}
	prev := Dirs
	Dirs = []string{dir}
	t.Cleanup(func() { Dirs = prev })
	return path
}

// TestResolve_AnswersOnlyFromTheTrustedSet is the property the whole
// file exists for: the resolver must not be reachable through the environment,
// because the directory this library publishes into is on PATH ahead of the
// system ones and a principal with one shell command can write it.
func TestResolve_AnswersOnlyFromTheTrustedSet(t *testing.T) {
	planted := t.TempDir()
	if err := os.WriteFile(filepath.Join(planted, "tar"), []byte("#!/bin/sh\n"), 0o755); err != nil {
		t.Fatalf("Setup: %v", err)
	}
	// Everything an attacker could plausibly control, pointed at the plant.
	t.Setenv("PATH", planted)
	t.Setenv("TOOLBELT_SYSTEM_BIN_DIRS", planted)

	trusted := t.TempDir()
	if err := os.WriteFile(filepath.Join(trusted, "tar"), []byte("#!/bin/sh\n"), 0o755); err != nil {
		t.Fatalf("Setup: %v", err)
	}
	prev := Dirs
	Dirs = []string{trusted}
	t.Cleanup(func() { Dirs = prev })

	got, err := Resolve("tar")
	if err != nil {
		t.Fatalf("Resolve(tar) = %v, want the trusted copy", err)
	}
	if want := filepath.Join(trusted, "tar"); got != want {
		t.Errorf("Resolve(tar) = %q, want %q — the environment decided the answer", got, want)
	}
}

// TestResolve_RefusesRatherThanFallingBack pins the direction a miss
// takes. A fallback to a PATH lookup at any ONE site would void the pin
// everywhere, because an attacker picks the site.
func TestResolve_RefusesRatherThanFallingBack(t *testing.T) {
	planted := t.TempDir()
	if err := os.WriteFile(filepath.Join(planted, "tar"), []byte("#!/bin/sh\n"), 0o755); err != nil {
		t.Fatalf("Setup: %v", err)
	}
	t.Setenv("PATH", planted)

	prev := Dirs
	Dirs = []string{t.TempDir()} // empty: nothing to find
	t.Cleanup(func() { Dirs = prev })

	if got, err := Resolve("tar"); !errors.Is(err, errNotFound) {
		t.Errorf("Resolve over an empty trusted set = (%q, %v), want errNotFound", got, err)
	}
	if Has("tar") {
		t.Error("Has disagreed with Resolve, so a gate can vouch for a binary the spawn cannot find")
	}
}

// TestResolve_RefusesANameThatIsNotBare stops the set being escaped by
// the argument rather than by the environment: a name carrying a separator would
// otherwise address any file on the host through filepath.Join.
func TestResolve_RefusesANameThatIsNotBare(t *testing.T) {
	prev := Dirs
	Dirs = []string{"/usr/bin"}
	t.Cleanup(func() { Dirs = prev })

	for _, bad := range []string{"", "../../bin/sh", "/bin/sh", "sub/tar", "./tar"} {
		if got, err := Resolve(bad); !errors.Is(err, errNotFound) {
			t.Errorf("Resolve(%q) = (%q, %v), want a refusal", bad, got, err)
		}
	}
}

// TestResolve_RequiresAnExecutableRegularFile keeps the resolver from
// answering with something that cannot be spawned — a directory of that name, or
// a readable-but-not-executable file — where the caller would otherwise get an
// exec failure attributed to the tool rather than to the image.
func TestResolve_RequiresAnExecutableRegularFile(t *testing.T) {
	dir := t.TempDir()
	if err := os.Mkdir(filepath.Join(dir, "adir"), 0o755); err != nil {
		t.Fatalf("Setup: %v", err)
	}
	if err := os.WriteFile(filepath.Join(dir, "noexec"), []byte("x"), 0o644); err != nil {
		t.Fatalf("Setup: %v", err)
	}
	if err := os.WriteFile(filepath.Join(dir, "good"), []byte("#!/bin/sh\n"), 0o755); err != nil {
		t.Fatalf("Setup: %v", err)
	}
	prev := Dirs
	Dirs = []string{dir}
	t.Cleanup(func() { Dirs = prev })

	for _, bad := range []string{"adir", "noexec", "absent"} {
		if got, err := Resolve(bad); err == nil {
			t.Errorf("Resolve(%q) = %q, want a refusal", bad, got)
		}
	}
	if _, err := Resolve("good"); err != nil {
		t.Errorf("Resolve(good) = %v, want the file", err)
	}
}

// TestResolve_SearchesInOrder pins that the first trusted directory
// wins, which is what makes the set an ordered preference rather than a bag.
func TestResolve_SearchesInOrder(t *testing.T) {
	first, second := t.TempDir(), t.TempDir()
	for _, d := range []string{first, second} {
		if err := os.WriteFile(filepath.Join(d, "tar"), []byte("#!/bin/sh\n"), 0o755); err != nil {
			t.Fatalf("Setup: %v", err)
		}
	}
	prev := Dirs
	Dirs = []string{first, second}
	t.Cleanup(func() { Dirs = prev })

	got, err := Resolve("tar")
	if err != nil {
		t.Fatalf("Resolve(tar) = %v", err)
	}
	if want := filepath.Join(first, "tar"); got != want {
		t.Errorf("Resolve(tar) = %q, want %q", got, want)
	}
}

// TestCommand_PinsArgv0 is the producer's own contract: the command it
// hands back must name a file in the trusted set, never the bare name, or every
// site's pin is decorative.
func TestCommand_PinsArgv0(t *testing.T) {
	want := stub(t, "tar", "#!/bin/sh\n")

	cmd, err := Command(t.Context(), "tar", "-xf", "x.tar")
	if err != nil {
		t.Fatalf("Command(tar) = %v", err)
	}
	if cmd.Path != want {
		t.Errorf("cmd.Path = %q, want %q", cmd.Path, want)
	}
	if got := cmd.Args; !slices.Equal(got, []string{want, "-xf", "x.tar"}) {
		t.Errorf("cmd.Args = %q, want the resolved path then the arguments", got)
	}
	// The env is the CALLER's to state, because what a child resolves for
	// itself differs per site. A default here would silently pick one.
	if cmd.Env != nil {
		t.Errorf("cmd.Env holds %d entries, want nil so the caller states its own", len(cmd.Env))
	}
}

// TestFilter_PinsArgv0AndThePATH holds a decompressor to both legs: argv[0]
// from the trusted set and a child environment carrying that set alone.
func TestFilter_PinsArgv0AndThePATH(t *testing.T) {
	want := stub(t, "xz", "#!/bin/sh\n")
	t.Setenv("PATH", "/planted")

	cmd, err := Filter(t.Context(), "xz", "-dc")
	if err != nil {
		t.Fatalf("Filter(xz) = %v", err)
	}
	if cmd.Path != want {
		t.Errorf("cmd.Path = %q, want %q", cmd.Path, want)
	}
	if got, wantEnv := cmd.Env, EnvPATH(); !slices.Equal(got, wantEnv) {
		t.Errorf("cmd.Env = %q, want %q", got, wantEnv)
	}
	if _, err := Filter(t.Context(), "zstd", "-dc"); !errors.Is(err, errNotFound) {
		t.Errorf("Filter(zstd) with no zstd in Dirs = %v, want errNotFound", err)
	}
}

// TestEnvPATH_IsTheTrustedSetAlone covers the transitive leg: pinning
// argv[0] does not pin what the child resolves, and /usr/bin/gunzip is a
// #!/bin/sh script that calls gzip by bare name.
func TestEnvPATH_IsTheTrustedSetAlone(t *testing.T) {
	t.Setenv("PATH", "/planted")
	t.Setenv("HOME", "/root")

	prev := Dirs
	Dirs = []string{"/usr/bin", "/bin"}
	t.Cleanup(func() { Dirs = prev })

	got := EnvPATH()
	if want := []string{"PATH=/usr/bin:/bin"}; !slices.Equal(got, want) {
		t.Errorf("EnvPATH() = %q, want %q", got, want)
	}
}

// TestPATHFirst_PrependsWithoutDropping is the apt family's variant: a
// dpkg maintainer script may rely on /usr/sbin, so the inherited PATH is kept
// and only the ORDER changes — which is what stops the published bin dir
// preceding the system directories.
func TestPATHFirst_PrependsWithoutDropping(t *testing.T) {
	prev := Dirs
	Dirs = []string{"/usr/bin", "/bin"}
	t.Cleanup(func() { Dirs = prev })

	got := PATHFirst([]string{"DEBIAN_FRONTEND=noninteractive", "PATH=/tools/bin:/usr/sbin", "HOME=/root"})

	var gotPATH string
	for _, kv := range got {
		if rest, ok := strings.CutPrefix(kv, "PATH="); ok {
			if gotPATH != "" {
				t.Fatalf("env carries PATH twice (%q), so which one wins is the child's choice", got)
			}
			gotPATH = rest
		}
	}
	if want := "/usr/bin:/bin:/tools/bin:/usr/sbin"; gotPATH != want {
		t.Errorf("PATH = %q, want %q", gotPATH, want)
	}
	for _, keep := range []string{"DEBIAN_FRONTEND=noninteractive", "HOME=/root"} {
		if !slices.Contains(got, keep) {
			t.Errorf("PATHFirst dropped %q; it must only reorder PATH", keep)
		}
	}
}

// TestPATHFirst_SetsPATHWhenTheParentHadNone keeps an env with no PATH
// from yielding a trailing separator, which an empty PATH element reads as the
// current directory.
func TestPATHFirst_SetsPATHWhenTheParentHadNone(t *testing.T) {
	prev := Dirs
	Dirs = []string{"/usr/bin"}
	t.Cleanup(func() { Dirs = prev })

	got := PATHFirst([]string{"HOME=/root"})
	if want := []string{"HOME=/root", "PATH=/usr/bin"}; !slices.Equal(got, want) {
		t.Errorf("PATHFirst(no PATH) = %q, want %q", got, want)
	}
}

// TestDirs_ProductionSetIsTheImageContract guards the default against a
// widening nobody meant. The published bin dir must never be a member: it is on
// the volume and this library's own trust model treats it as writable by the
// principal the pin exists to separate from.
func TestDirs_ProductionSetIsTheImageContract(t *testing.T) {
	if want := []string{"/usr/bin", "/bin"}; !slices.Equal(Dirs, want) {
		t.Errorf("Dirs = %q, want %q", Dirs, want)
	}
	for _, dir := range Dirs {
		if !filepath.IsAbs(dir) {
			t.Errorf("Dirs entry %q is not absolute, so it resolves against the working directory", dir)
		}
		if strings.Contains(dir, "tools") || strings.Contains(dir, "local") {
			t.Errorf("Dirs entry %q looks like a managed or admin-writable directory", dir)
		}
	}
}

// TestDirs_ResolveTheRealImageBinaries is the one case that asserts
// against the HOST rather than a fixture, and it is what would catch the trusted
// set being wrong for a consumer image rather than merely self-consistent.
// Skipped where a binary is genuinely absent, so it never fails for the image's
// own reasons.
func TestDirs_ResolveTheRealImageBinaries(t *testing.T) {
	for _, name := range []string{"apt-get", "apt-cache", "apt-mark", "dpkg", "dpkg-query", "xz", "zstd", "bash"} {
		if _, err := os.Stat(filepath.Join("/usr/bin", name)); err != nil {
			t.Logf("%s is not baked into this host; skipping it", name)
			continue
		}
		if got, err := Resolve(name); err != nil {
			t.Errorf("Resolve(%q) = %v, but the binary is on this host", name, err)
		} else if !filepath.IsAbs(got) {
			t.Errorf("Resolve(%q) = %q, want an absolute path", name, got)
		}
	}
}
