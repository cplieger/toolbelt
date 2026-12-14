package toolbelt

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/cplieger/go/systembin"
)

// stubSystemBin stages an executable stand-in for an image-baked binary and
// makes its directory the only one systemCommand and hasSystemBin search for
// the rest of the test. A PATH fake would be silently ineffective, since a
// pinned spawn never reads PATH.
func stubSystemBin(t *testing.T, name, script string) string {
	t.Helper()
	dir := t.TempDir()
	path := filepath.Join(dir, name)
	if err := os.WriteFile(path, []byte(script), 0o755); err != nil {
		t.Fatalf("Setup: stage %s stub: %v", name, err)
	}
	useSystemBins(t, dir, nil)
	return path
}

// useSystemBins resolves system binaries from dir, then through next when it
// is non-nil, for the rest of the test. It reassigns package vars, so a test
// using it must not call t.Parallel.
func useSystemBins(t *testing.T, dir string, next func(string) (string, error)) {
	t.Helper()
	resolve := func(name string) (string, error) {
		path := filepath.Join(dir, name)
		if info, err := os.Stat(path); err == nil && info.Mode().IsRegular() {
			return path, nil
		}
		if next != nil {
			return next(name)
		}
		return "", fmt.Errorf("%w: %q", systembin.ErrNotFound, name)
	}
	prevCommand, prevHas := systemCommand, hasSystemBin
	systemCommand = func(ctx context.Context, name string, args ...string) (*exec.Cmd, error) {
		path, err := resolve(name)
		if err != nil {
			return nil, err
		}
		return exec.CommandContext(ctx, path, args...), nil
	}
	hasSystemBin = func(name string) bool {
		_, err := resolve(name)
		return err == nil
	}
	t.Cleanup(func() { systemCommand, hasSystemBin = prevCommand, prevHas })
}

// TestAptValidName covers the grammar gate. Every rejected case below is
// a real apt behaviour rather than a hypothetical: apt-get reads each of
// them as something other than "install this package", so a token that
// slips through here reaches apt with a meaning nobody intended.
func TestAptValidName(t *testing.T) {
	cases := []struct {
		name string
		ok   bool
		why  string
	}{
		{name: "gcc", ok: true},
		{name: "libc6-dev", ok: true},
		{name: "g++", ok: true, why: "a trailing + is part of a real package name"},
		{name: "python3.13", ok: true, why: "a dot is part of real package names"},
		{name: "docker.io", ok: true},
		{name: "libjq+1", ok: true, why: "legal name; the index oracle is what catches its expansion risk"},

		{name: "", ok: false},
		{name: "gcc-", ok: false, why: "apt-get reads a trailing - as REMOVE"},
		{name: "gcc=1.2", ok: false, why: "a version pin is not a name"},
		{name: "gcc:amd64", ok: false, why: "an architecture qualifier is not a name"},
		{name: "--reinstall", ok: false, why: "an option must never look like a name"},
		{name: "-y", ok: false},
		{name: "GCC", ok: false, why: "Debian names are lowercase"},
		{name: "../etc/passwd", ok: false},
		{name: "gcc libc6", ok: false, why: "one name per entry; a space would smuggle a second"},
		{name: "gcc/stable", ok: false, why: "a release qualifier is not a name"},
		{name: ".foo", ok: false, why: "must start alphanumeric"},
		{name: "gcc;rm -rf /", ok: false},
		{name: "gcc$(id)", ok: false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := aptValidName(tc.name); got != tc.ok {
				t.Errorf("aptValidName(%q) = %v, want %v (%s)", tc.name, got, tc.ok, tc.why)
			}
		})
	}
}

// TestAptStatusFrom is the dpkg state table; the removed-config-files row is
// the defect aptStatusFrom exists to catch (see its doc comment), and the
// want word is apt-mark's hold whatever the status (dpkg-query(1)).
func TestAptStatusFrom(t *testing.T) {
	cases := []struct {
		state   string
		out     string
		want    aptStatus
		wantErr bool
	}{
		{state: "installed", out: "amd64\tinstall\tinstalled\t5.2.37-2+b9\n", want: aptStatus{version: "5.2.37-2+b9", installed: true}},
		{state: "held", out: "amd64\thold\tinstalled\t1.7.1-6\n", want: aptStatus{version: "1.7.1-6", installed: true, held: true}},
		{state: "removed-config-files", out: "amd64\tdeinstall\tconfig-files\t8.4-1+deb13u1\n"},
		{state: "held but removed", out: "amd64\thold\tconfig-files\t8.4-1+deb13u1\n", want: aptStatus{held: true}},
		{state: "held, never installed", out: "\thold\tnot-installed\t\n", want: aptStatus{held: true}},
		{state: "purged", out: "\tunknown\tnot-installed\t\n"},
		{state: "half-configured", out: "amd64\tinstall\thalf-configured\t1.0\n"},
		{state: "library-no-binary", out: "amd64\tinstall\tinstalled\t2.41-12+deb13u3\n", want: aptStatus{version: "2.41-12+deb13u3", installed: true}},
		{state: "architecture-independent", out: "all\tinstall\tinstalled\t2026f-0+deb13u1\n", want: aptStatus{version: "2026f-0+deb13u1", installed: true}},
		{state: "only the native architecture", out: "amd64\thold\tinstalled\t1.0\n", want: aptStatus{version: "1.0", installed: true, held: true}},
		{state: "only a foreign architecture", out: "i386\tinstall\tinstalled\t1.0\n"},
		{state: "only an unrecorded architecture", out: "\tinstall\tinstalled\t1.0\n", want: aptStatus{version: "1.0", installed: true}},
		{state: "native among several", out: "i386\thold\tinstalled\t1.0\namd64\tinstall\tinstalled\t1.0\n", want: aptStatus{version: "1.0", installed: true, foreignHeld: []string{"i386"}}},
		{state: "no native among several", out: "i386\tinstall\tinstalled\t1.0\narmhf\tinstall\tinstalled\t1.0\n"},
		{state: "only a held foreign architecture", out: "i386\thold\tinstalled\t1.0\n", want: aptStatus{foreignHeld: []string{"i386"}}},
		{state: "several held foreign architectures", out: "i386\thold\tinstalled\t1.0\narmhf\thold\tinstalled\t1.0\n", want: aptStatus{foreignHeld: []string{"i386", "armhf"}}},
		{state: "a held foreign architecture that is not installed", out: "i386\thold\tconfig-files\t1.0\n"},
		{state: "held for the native and a foreign architecture", out: "amd64\thold\tinstalled\t1.0\ni386\thold\tinstalled\t1.0\n", want: aptStatus{version: "1.0", installed: true, held: true, foreignHeld: []string{"i386"}}},
		{state: "empty-output", out: "", wantErr: true},
		{state: "one field", out: "installed\n", wantErr: true},
		{state: "space-separated", out: "install installed 1.0\n", wantErr: true},
	}
	for _, tc := range cases {
		t.Run(tc.state, func(t *testing.T) {
			got, err := aptStatusFrom(tc.out, func() (string, error) { return "amd64", nil })
			if (err != nil) != tc.wantErr {
				t.Fatalf("aptStatusFrom(%q) error = %v, want error %v", tc.out, err, tc.wantErr)
			}
			if !sameAptStatus(got, tc.want) {
				t.Errorf("aptStatusFrom(%q) = %+v, want %+v", tc.out, got, tc.want)
			}
		})
	}

	t.Run("an architecture-independent record does not ask for the native architecture", func(t *testing.T) {
		for _, out := range []string{"all\tinstall\tinstalled\t1.0\n", "\tinstall\tinstalled\t1.0\n"} {
			st, err := aptStatusFrom(out, func() (string, error) { return "", errors.New("asked") })
			if err != nil || !st.installed {
				t.Errorf("aptStatusFrom(%q) = %+v, %v; want it read without the native architecture", out, st, err)
			}
		}
	})
	for _, tc := range []struct{ name, out string }{
		{name: "a sole native record", out: "amd64\tinstall\tinstalled\t1.0\n"},
		{name: "several records", out: "i386\tinstall\tinstalled\t1.0\namd64\tinstall\tinstalled\t1.0\n"},
	} {
		t.Run("an unreadable native architecture fails "+tc.name, func(t *testing.T) {
			_, err := aptStatusFrom(tc.out, func() (string, error) { return "", errors.New("no dpkg") })
			if err == nil || !strings.Contains(err.Error(), "no dpkg") {
				t.Errorf("aptStatusFrom(%q, failing arch) error = %v, want the arch failure", tc.out, err)
			}
		})
	}
}

func sameAptStatus(a, b aptStatus) bool {
	return a.version == b.version && a.installed == b.installed && a.held == b.held &&
		slices.Equal(a.foreignHeld, b.foreignHeld)
}

// TestAptStatusFrom_AgreesWithRealDpkg checks the parser against the real
// tool rather than against remembered output, on a host that has it. The
// fixtures above were captured from this command; this is what notices if
// dpkg ever changes the format.
func TestAptStatusFrom_AgreesWithRealDpkg(t *testing.T) {
	if _, err := exec.LookPath("dpkg-query"); err != nil {
		t.Skip("dpkg-query is not on this host")
	}
	out, err := exec.Command("dpkg-query", "-W", aptStatusFormat, "--", "bash").Output()
	if err != nil {
		t.Skipf("bash is not a dpkg-managed package here: %v", err)
	}
	st, err := aptStatusFrom(string(out), func() (string, error) { return dpkgNativeArch(t.Context()) })
	if err != nil || !st.installed {
		t.Fatalf("real dpkg output %q parsed as not installed (%v)", out, err)
	}
	if st.version == "" {
		t.Errorf("real dpkg output %q parsed to an empty version", out)
	}
}

// TestAptQuery_UnknownPackageAgreesWithRealDpkg pins aptUnknownPackage to
// the real tool's answer for a name it has no record of.
func TestAptQuery_UnknownPackageAgreesWithRealDpkg(t *testing.T) {
	if !systembin.Has("dpkg-query") {
		t.Skip("dpkg-query is not on this host")
	}
	st, err := aptQuery(t.Context(), "toolbelt-no-such-package")
	if err != nil || !sameAptStatus(st, aptStatus{}) {
		t.Errorf("aptQuery(unknown) = %+v, %v; want the zero status and no error", st, err)
	}
}

// TestAptQuery_ReadsTheUnknownAnswerUnderATranslatedLocale: dpkg translates
// its unknown-package message (de: "Kein Paket gefunden, das auf %s passt"),
// so the server's locale must not reach the query whose text is matched.
func TestAptQuery_ReadsTheUnknownAnswerUnderATranslatedLocale(t *testing.T) {
	t.Setenv("LANG", "de_DE.UTF-8")
	t.Setenv("LC_ALL", "de_DE.UTF-8")
	t.Setenv("LANGUAGE", "de")
	stubSystemBin(t, "dpkg-query", "#!/bin/sh\n"+
		"if [ \"$LC_ALL\" = C ]; then echo \"dpkg-query: no packages found matching $4\" >&2\n"+
		"else echo \"dpkg-query: Kein Paket gefunden, das auf $4 passt\" >&2; fi\nexit 1\n")

	st, err := aptQuery(t.Context(), "jq")
	if err != nil || !sameAptStatus(st, aptStatus{}) {
		t.Errorf("aptQuery(unknown) under a German locale = %+v, %v; want the zero status and no error", st, err)
	}
}

// TestAptQuery_UnknownAnswerIsReadFromStderrAndExit1: the answer counts
// however much stderr follows it, and never on a run the context ended.
func TestAptQuery_UnknownAnswerIsReadFromStderrAndExit1(t *testing.T) {
	const answer = "echo \"dpkg-query: no packages found matching $4\" >&2\n"
	t.Run("answer_before_a_long_stderr", func(t *testing.T) {
		stubSystemBin(t, "dpkg-query", "#!/bin/sh\n"+answer+
			"i=0; while [ $i -lt 60 ]; do echo \"dpkg-query: warning: unrelated diagnostic number $i\" >&2; i=$((i+1)); done\nexit 1\n")
		st, err := aptQuery(t.Context(), "jq")
		if err != nil || !sameAptStatus(st, aptStatus{}) {
			t.Errorf("aptQuery = %+v, %v; want the zero status and no error", st, err)
		}
	})
	t.Run("unterminated_answer", func(t *testing.T) {
		stubSystemBin(t, "dpkg-query", "#!/bin/sh\nprintf 'dpkg-query: no packages found matching %s' \"$4\" >&2\nexit 1\n")
		st, err := aptQuery(t.Context(), "jq")
		if err != nil || !sameAptStatus(st, aptStatus{}) {
			t.Errorf("aptQuery = %+v, %v; want the zero status and no error", st, err)
		}
	})
	t.Run("cancelled_run_is_not_absence", func(t *testing.T) {
		stubSystemBin(t, "dpkg-query", "#!/bin/sh\ntrap 'exit 1' TERM\n"+answer+"/bin/sleep 600 &\nwait\n")
		ctx, cancel := context.WithTimeout(t.Context(), time.Second)
		defer cancel()
		if _, err := aptQuery(ctx, "jq"); !errors.Is(err, context.DeadlineExceeded) {
			t.Errorf("aptQuery(cancelled) error = %v, want context.DeadlineExceeded", err)
		}
	})
}

// TestAptGetInstall_CancelledRefusalIsNotClassified: an apt-get that prints a
// refusal and exits 100 on aptStop's SIGINT was stopped, not refused.
func TestAptGetInstall_CancelledRefusalIsNotClassified(t *testing.T) {
	// The INT trap ends the sleep too: aptStop's SIGINT reaches apt-get alone.
	stubSystemBin(t, "apt-get", "#!/bin/sh\ntrap 'kill $!; exit 100' INT\n"+
		"echo \"E: dpkg was interrupted, you must manually run 'dpkg --configure -a' to correct the problem. \" >&2\n/bin/sleep 600 &\nwait\n")
	ctx, cancel := context.WithTimeout(t.Context(), time.Second)
	defer cancel()
	in := &installer{output: func(string) {}}
	err := in.aptGetInstall(ctx, []string{"jq"})
	if !errors.Is(err, context.DeadlineExceeded) || errors.Is(err, ErrDpkgInterrupted) {
		t.Errorf("aptGetInstall(cancelled) error = %v, want context.DeadlineExceeded and not ErrDpkgInterrupted", err)
	}
}

// TestAptQuery_ReadsTheNativeRecordOfAMultiArchPackage: dpkg-query -W on a bare
// name prints one record per installed architecture of a Multi-Arch: same
// package (dpkg-query(1), --show), and apt-get and apt-mark act on the native
// one for a bare name. The stub answers each format as dpkg does: records
// separated only by what the format prints.
func TestAptQuery_ReadsTheNativeRecordOfAMultiArchPackage(t *testing.T) {
	cases := []struct {
		native string
		want   aptStatus
	}{
		{native: "amd64", want: aptStatus{version: "2.41-12", installed: true, foreignHeld: []string{"i386"}}},
		{native: "i386", want: aptStatus{version: "2.41-12", installed: true, held: true}},
		{native: "arm64", want: aptStatus{foreignHeld: []string{"i386"}}},
	}
	for _, tc := range cases {
		t.Run("native "+tc.native, func(t *testing.T) {
			dir := filepath.Dir(stubSystemBin(t, "dpkg-query", "#!/bin/sh\ncase \"$2\" in\n"+
				"*Architecture*) printf 'amd64\\tinstall\\tinstalled\\t2.41-12\\ni386\\thold\\tinstalled\\t2.41-12\\n';;\n"+
				"*) printf 'install installed 2.41-12hold installed 2.41-12';;\nesac\n"))
			dpkg := "#!/bin/sh\n[ \"$1\" = --print-architecture ] && echo " + tc.native + "\n"
			if err := os.WriteFile(filepath.Join(dir, "dpkg"), []byte(dpkg), 0o755); err != nil {
				t.Fatalf("Setup: %v", err)
			}

			st, err := aptQuery(t.Context(), "libc6")
			if err != nil || !sameAptStatus(st, tc.want) {
				t.Errorf("aptQuery(libc6) on %s = %+v, %v; want %+v", tc.native, st, err, tc.want)
			}
		})
	}
}

// TestAptCandidateFrom covers aptCandidateFrom's "(none)" rejection (see
// its doc comment).
func TestAptCandidateFrom(t *testing.T) {
	const installable = `python3:
  Installed: (none)
  Candidate: 3.13.5-1
  Version table:
     3.13.5-1 500
`
	const virtual = `awk:
  Installed: (none)
  Candidate: (none)
  Version table:
`
	if got, err := aptCandidateFrom(installable); err != nil || got != "3.13.5-1" {
		t.Errorf("aptCandidateFrom(installable) = %q, %v; want 3.13.5-1, nil", got, err)
	}
	if _, err := aptCandidateFrom(virtual); err == nil {
		t.Error("a (none) candidate was accepted as a version")
	}
	if _, err := aptCandidateFrom("garbage\n"); err == nil {
		t.Error("output with no Candidate line was accepted")
	}
}

// TestDpkgInterrupted covers the stderr line heads aptGetInstall acts on:
// apt 3.0.3's untranslated "E: " lines, the trailing space of its
// dpkg-interrupted text and its sudo spelling, and nothing that only quotes
// them mid-line.
func TestDpkgInterrupted(t *testing.T) {
	cases := map[string]bool{
		"E: dpkg was interrupted, you must manually run 'dpkg --configure -a' to correct the problem. ":          true,
		"E: dpkg was interrupted, you must manually run 'sudo dpkg --configure -a' to correct the problem. ":     true,
		"E: Could not get lock /var/lib/dpkg/lock-frontend. It is held by process 123":                           false,
		"E: Could not get lock /var/cache/apt/archives/lock. It is held by process 123 (python3)":                false,
		"E: Unable to locate package nosuchthing":                                                                false,
		"postinst: E: dpkg was interrupted, you must manually run 'dpkg --configure -a' to correct the problem.": false,
		"Setting up dpkg (1.22.11) ...": false,
		"":                              false,
	}
	for line, want := range cases {
		if got := dpkgInterrupted(line); got != want {
			t.Errorf("dpkgInterrupted(%q) = %v, want %v", line, got, want)
		}
	}
}

// TestAptGetInstall_RunsOnceAndReportsApt pins one apt-get run per install:
// a held lock or any other failure is reported at once with apt's own text,
// and an interrupted dpkg is recognised however long the output before it.
func TestAptGetInstall_RunsOnceAndReportsApt(t *testing.T) {
	const lockMsg = "E: Could not get lock /var/cache/apt/archives/lock. It is held by process 123"
	const interrupted = "E: dpkg was interrupted, you must manually run 'dpkg --configure -a' to correct the problem."
	// 2^17 characters: longer than a scanner's default line limit, so a refusal
	// after it is only seen if the whole output is read.
	const longLine = "s=x; i=0; while [ $i -lt 17 ]; do s=$s$s; i=$((i+1)); done; echo \"$s\"\n"
	// 8 KiB of progress with no newline, past outputLineCap: the job log cuts
	// that line, which must not hide a refusal printed after it.
	const progress = "s=x; i=0; while [ $i -lt 13 ]; do s=$s$s; i=$((i+1)); done; printf '%s' \"$s\""
	cases := map[string]struct {
		script      string
		wantLine    string
		wantErrText string
		wantIs      error
		wantErr     bool
	}{
		"a held archives lock is reported at once": {
			script: "echo '" + lockMsg + "' >&2\nexit 100\n", wantErr: true,
			wantLine: lockMsg, wantErrText: lockMsg,
		},
		"any other failure is reported at once": {
			script: "echo 'E: Unable to locate package jq' >&2\nexit 100\n", wantErr: true,
			wantLine: "E: Unable to locate package jq", wantErrText: "E: Unable to locate package jq",
		},
		"an interrupted dpkg is reported at once as its reason": {
			script:  "echo \"" + interrupted + " \" >&2\nexit 100\n",
			wantErr: true, wantIs: ErrDpkgInterrupted,
			wantLine: interrupted, wantErrText: "dpkg --configure -a",
		},
		"an interrupted dpkg after a long line is still recognised": {
			script:  longLine + "echo \"" + interrupted + "\" >&2\nexit 100\n",
			wantErr: true, wantIs: ErrDpkgInterrupted, wantLine: interrupted,
		},
		"an interrupted dpkg after unterminated progress on stdout is still recognised": {
			script:  progress + "\necho \"" + interrupted + "\" >&2\nexit 100\n",
			wantErr: true, wantIs: ErrDpkgInterrupted, wantLine: interrupted,
		},
		"an interrupted dpkg after carriage-return progress on stderr is still recognised": {
			script: "i=0; while [ $i -lt 400 ]; do printf 'Waiting for cache lock %d%%\\r' $i >&2; i=$((i+1)); done\n" +
				"echo \"" + interrupted + "\" >&2\nexit 100\n",
			wantErr: true, wantIs: ErrDpkgInterrupted,
		},
		"stdout quoting the interrupted-dpkg refusal never classifies": {
			script:  "echo \"" + interrupted + "\"\necho 'E: Sub-process /usr/bin/dpkg returned an error code (1)' >&2\nexit 100\n",
			wantErr: true, wantLine: interrupted, wantErrText: "returned an error code",
		},
		"a refusal under another exit status never classifies": {
			script:  "echo \"" + interrupted + "\" >&2\nexit 1\n",
			wantErr: true, wantLine: interrupted, wantErrText: interrupted,
		},
		"a success runs once": {
			script:   "echo\necho '  Setting up jq (1.7.1-3) ...'\n",
			wantLine: "Setting up jq (1.7.1-3) ...",
		},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			runs := filepath.Join(t.TempDir(), "runs")
			stubSystemBin(t, "apt-get", "#!/bin/sh\necho run >> "+runs+"\n"+tc.script)

			var lines []string
			in := &installer{output: func(l string) { lines = append(lines, l) }}
			err := in.aptGetInstall(t.Context(), []string{"jq"})

			if (err != nil) != tc.wantErr {
				t.Errorf("aptGetInstall = %v, want error %v", err, tc.wantErr)
			}
			if tc.wantErrText != "" && (err == nil || !strings.Contains(err.Error(), tc.wantErrText)) {
				t.Errorf("aptGetInstall error = %v, want it to carry %q", err, tc.wantErrText)
			}
			if tc.wantIs != nil && !errors.Is(err, tc.wantIs) {
				t.Errorf("aptGetInstall error = %v, want it to wrap %v", err, tc.wantIs)
			}
			if tc.wantIs == nil && errors.Is(err, ErrDpkgInterrupted) {
				t.Errorf("aptGetInstall error = %v, want it not to wrap ErrDpkgInterrupted", err)
			}
			if tc.wantLine != "" && !slices.Contains(lines, tc.wantLine) {
				t.Errorf("streamed output %q does not carry %q", lines, tc.wantLine)
			}
			if slices.Contains(lines, "") {
				t.Errorf("streamed output %q carries a blank line", lines)
			}
			got, err := os.ReadFile(runs)
			if err != nil {
				t.Fatalf("Setup: read run count: %v", err)
			}
			if n := strings.Count(string(got), "run\n"); n != 1 {
				t.Errorf("apt-get ran %d times, want 1", n)
			}
		})
	}
}

// TestAptKnownName_UsesTheIndexAndFallsBackConservatively covers
// knownName's unbounded-install gate (see its doc comment).
func TestAptKnownName_UsesTheIndexAndFallsBackConservatively(t *testing.T) {
	idx := newAptIndex(slog.Default())
	idx.names = map[string]string{"gcc": "GNU C compiler", "docker.io": "Linux container runtime"}
	idx.fetched = time.Now()
	in := &installer{aptIdx: idx, output: func(string) {}, log: slog.Default()}

	if err := in.aptKnownName(t.Context(), "gcc"); err != nil {
		t.Errorf("a name in the index was refused: %v", err)
	}
	if err := in.aptKnownName(t.Context(), "docker.io"); err != nil {
		t.Errorf("an indexed name containing a dot was refused: %v", err)
	}
	if err := in.aptKnownName(t.Context(), "jq."); err == nil {
		t.Error("a name absent from the index was accepted, which is the unbounded-install path")
	}
	if err := in.aptKnownName(t.Context(), "gcc-"); err == nil {
		t.Error("a removal-shaped token reached the oracle")
	}

	// A nil index cannot load one, so it takes the fallback and must not
	// panic on the way.
	nilIdx := &installer{output: func(string) {}, log: slog.Default()}
	if err := nilIdx.aptKnownName(t.Context(), "jq."); err == nil {
		t.Error("a nil index accepted an expandable name")
	}
	if err := nilIdx.aptKnownName(t.Context(), "gcc"); err != nil {
		t.Errorf("a nil index refused an expansion-free name: %v", err)
	}
}

// TestAptFallbackAllows covers the no-index fallback directly rather
// than through knownName: the oracle succeeds at loading an index on a
// Debian host, making the branch unreachable end to end.
func TestAptFallbackAllows(t *testing.T) {
	for _, ok := range []string{"gcc", "libc6-dev", "nosuchpackage", "make"} {
		if err := aptFallbackAllows(ok); err != nil {
			t.Errorf("aptFallbackAllows(%q) = %v, want nil", ok, err)
		}
	}
	for _, refused := range []string{"jq.", "python3.13", "docker.io", "libjq+1", "g++"} {
		if err := aptFallbackAllows(refused); err == nil {
			t.Errorf("aptFallbackAllows(%q) = nil; apt would expand it as a regex", refused)
		}
	}
}

// TestAptIndexLoad_SkipsAnOverlongLine: dumpavail lines past aptLineCap are
// skipped, the packages after them are still read, and apt-cache finishes, so
// the load returns at once.
func TestAptIndexLoad_SkipsAnOverlongLine(t *testing.T) {
	s := stubApt(t)
	script := "#!/bin/sh\nprintf 'Package: jq\\nDescription: JSON processor\\n\\n'\n" +
		"head -c 2000000 /dev/zero | tr '\\0' a\necho\n" +
		"head -c 4000000 /dev/zero\nprintf '\\nPackage: later\\n'\n"
	if err := os.WriteFile(filepath.Join(s.dir, "apt-cache"), []byte(script), 0o755); err != nil {
		t.Fatalf("Setup: %v", err)
	}
	fakeAptHost(t, 1000)
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()

	names, err := newAptIndex(slog.New(slog.DiscardHandler)).load(ctx)
	if err != nil {
		t.Fatalf("load() error = %v, want the packages around the long lines", err)
	}
	if ctx.Err() != nil {
		t.Errorf("load() returned only at its deadline, want apt-cache to finish")
	}
	if names["jq"] != "JSON processor" {
		t.Errorf("load() jq = %q, want %q", names["jq"], "JSON processor")
	}
	if _, ok := names["later"]; !ok || len(names) != 2 {
		t.Errorf("load() = %d names, want jq and later, the package after the long lines", len(names))
	}
}

// TestParseAptAvailable covers the stanza format apt-cache dumpavail
// emits (see parseAptAvailable's doc comment for the field-scope why).
func TestParseAptAvailable(t *testing.T) {
	const doc = `Package: gcc
Version: 4:14.2.0-1
Section: devel
Description: GNU C compiler
 This is the GNU C compiler, a fairly portable optimizing compiler.

Package: libc6-dev
Version: 2.41-12
Section: libdevel
Description: GNU C Library: Development Libraries

Package: python3
Section: python
Description-en: interactive high-level object-oriented language

Package: nodesc
Version: 1.0
`
	got := parseAptAvailable(strings.NewReader(doc))
	want := map[string]string{
		"gcc":       "GNU C compiler",
		"libc6-dev": "GNU C Library: Development Libraries",
		"python3":   "interactive high-level object-oriented language",
		"nodesc":    "",
	}
	if len(got) != len(want) {
		t.Fatalf("parsed %d packages, want %d: %v", len(got), len(want), got)
	}
	for name, desc := range want {
		if got[name] != desc {
			t.Errorf("%s description = %q, want %q", name, got[name], desc)
		}
	}
	// The continuation line of gcc's long description must not become a
	// package, which is what happens if the parser keys on ": " anywhere
	// rather than on a stanza field at the start of a line.
	for name := range got {
		if strings.HasPrefix(name, " ") || strings.Contains(name, " ") {
			t.Errorf("a continuation line became a package name: %q", name)
		}
	}
}

// TestRankAptNames_PutsTheShortestPrefixMatchFirst is the apt half of
// CompareRank's tie-break measurement (see its doc comment).
func TestRankAptNames_PutsTheShortestPrefixMatchFirst(t *testing.T) {
	names := map[string]string{
		"python3":         "interactive high-level object-oriented language",
		"python-acme-doc": "ACME protocol client (documentation)",
		"python-attrs":    "Attributes without boilerplate",
		"python3-pip":     "Python package installer",
		"ipython3":        "enhanced interactive Python shell",
		"unrelated":       "nothing to do with it",
	}
	got, _ := rankAptNames(names, "python")
	if len(got) == 0 {
		t.Fatal("rankAptNames returned nothing")
	}
	if got[0].Name != "python3" {
		order := make([]string, 0, len(got))
		for i := range got {
			order = append(order, got[i].Name)
		}
		t.Errorf("first hit = %q, want python3 (order: %v)", got[0].Name, order)
	}
	for i := range got {
		if got[i].Name == "unrelated" {
			t.Error("a non-matching package was returned")
		}
	}
	if descHits, _ := rankAptNames(names, "nothing to do"); len(descHits) == 0 {
		t.Error("a description-only match returned nothing")
	}
}

// TestRankAptNames_CountsEveryMatchBeforeTheCap pins the count a consumer
// needs to say "8 of 11 shown": the hits stop at aptSearchLimit, the
// count does not.
func TestRankAptNames_CountsEveryMatchBeforeTheCap(t *testing.T) {
	names := map[string]string{"unrelated": "nothing to do with it"}
	for i := range 11 {
		names[fmt.Sprintf("zqx-%02d", i)] = "probe package"
	}
	hits, matched := rankAptNames(names, "zqx")
	if len(hits) != aptSearchLimit || matched != 11 {
		t.Errorf("rankAptNames(zqx) = %d hits, %d matched, want %d hits, 11 matched", len(hits), matched, aptSearchLimit)
	}
}

// TestAptIndexSearch_DistinguishesUnavailableFromEmpty covers the
// unavailable-vs-empty distinction Search's doc comment explains.
func TestAptIndexSearch_DistinguishesUnavailableFromEmpty(t *testing.T) {
	empty := newAptIndex(slog.Default())
	if hits, _, ok := empty.Search("gcc"); ok || hits != nil {
		t.Errorf("an unloaded index reported ok=%v hits=%v, want false/nil", ok, hits)
	}
	loaded := newAptIndex(slog.Default())
	loaded.names = map[string]string{"gcc": "GNU C compiler"}
	if hits, _, ok := loaded.Search("nosuchthing"); !ok || len(hits) != 0 {
		t.Errorf("a loaded index with no matches reported ok=%v hits=%v, want true/empty", ok, hits)
	}
	// Below the minimum query length there is nothing to rank: one
	// character matches tens of thousands of the 68,799 names.
	if hits, _, _ := loaded.Search("g"); len(hits) != 0 {
		t.Errorf("a single-character query returned %d hits, want 0", len(hits))
	}
	var nilIdx *aptIndex
	if hits, _, ok := nilIdx.Search("gcc"); ok || hits != nil {
		t.Error("a nil index did not report unavailable")
	}
}

// TestAptIndexStop_WaitsForTheRefreshItStarted pins the shutdown contract
// for the one goroutine a search can start: the refresh ends with its ctx,
// wait returns only once it has finished, and a refresh asked for after stop
// never starts. A refresh that outlives its engine reads package state the
// next test rewrites, which the race detector reports against whichever test
// runs next.
func TestAptIndexStop_WaitsForTheRefreshItStarted(t *testing.T) {
	if !AptAvailable() {
		t.Skip("apt is not usable here, so no refresh can start")
	}
	loading := func(idx *aptIndex) bool {
		idx.mu.RLock()
		defer idx.mu.RUnlock()
		return idx.loading
	}
	idx := newAptIndex(slog.Default())
	ctx, cancel := context.WithCancel(t.Context())
	idx.refresh(ctx)
	if !loading(idx) {
		t.Fatal("refresh() left no refresh in flight")
	}

	idx.stop()
	cancel()
	idx.wait()
	if loading(idx) {
		t.Error("after stop, cancel and wait: the refresh is still loading, want it finished")
	}
	idx.refresh(t.Context())
	if loading(idx) {
		t.Error("refresh() after stop started a refresh, want nothing started")
	}
}

// newAptEngine is an engine on temp dirs with the package index the full
// constructor attaches.
func newAptEngine(t *testing.T) *Engine {
	t.Helper()
	dir := t.TempDir()
	e, err := New(&Config{ConfigDir: dir, ToolsDir: dir + "/tools", Logger: slog.Default()})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { shutdownForTest(t, e) })
	return e
}

// TestSearchWithCounts_StatesWhyTheAptCorpusDidNotAnswer covers the three
// states. The bool alone cannot separate a host that has no apt from one
// whose index has not been read yet, and the two are byte-identical in a
// reply: a consumer reading only the bool tells a reader Debian packages
// are not searchable here, and the next search on the same process
// contradicts it.
func TestSearchWithCounts_StatesWhyTheAptCorpusDidNotAnswer(t *testing.T) {
	// The invariant a consumer of either field depends on, in every state.
	assertAgree := func(t *testing.T, sc SearchCounts) {
		t.Helper()
		if sc.AptAvailable != (sc.AptState == AptStateAvailable) {
			t.Errorf("AptAvailable = %v beside AptState %q: the bool must be the state narrowed",
				sc.AptAvailable, sc.AptState)
		}
	}

	t.Run("apt is not usable on this host", func(t *testing.T) {
		e := newAptEngine(t)
		// An empty directory is how hasSystemBin fails to find apt-get,
		// which is what AptAvailable reads. On an unprivileged runner the
		// euid check already answers false and this changes nothing, so
		// the case holds either way.
		useSystemBins(t, t.TempDir(), nil)

		sc := e.SearchWithCounts("gcc")
		if sc.AptState != AptStateUnavailable {
			t.Errorf("AptState = %q, want %q", sc.AptState, AptStateUnavailable)
		}
		if len(sc.Apt) != 0 || sc.AptMatched != 0 {
			t.Errorf("an unusable corpus answered %d rows (matched %d)", len(sc.Apt), sc.AptMatched)
		}
		assertAgree(t, sc)
	})

	t.Run("the index has not been read yet, then has", func(t *testing.T) {
		if !AptAvailable() {
			t.Skip("apt is not usable here, so a loaded corpus is unreachable")
		}
		e := newAptEngine(t)

		// A cold engine has parsed nothing, and the first search starts the
		// read rather than waiting for it.
		if sc := e.SearchWithCounts("gcc"); sc.AptState != AptStateIndexing {
			t.Errorf("AptState on a cold engine = %q, want %q", sc.AptState, AptStateIndexing)
		} else {
			assertAgree(t, sc)
		}

		if err := e.aptIdx.ensure(t.Context()); err != nil {
			t.Skipf("no package index available here: %v", err)
		}
		sc := e.SearchWithCounts("gcc")
		if sc.AptState != AptStateAvailable {
			t.Errorf("AptState with the index read = %q, want %q", sc.AptState, AptStateAvailable)
		}
		assertAgree(t, sc)
	})
}

// TestSearchWithCounts_FillsTheCandidateForTheCappedSet covers AptHit.Candidate
// (see its doc comment for why it is resolved per-result).
func TestSearchWithCounts_FillsTheCandidateForTheCappedSet(t *testing.T) {
	if !AptAvailable() {
		t.Skip("apt is not usable on this host")
	}
	dir := t.TempDir()
	e, err := New(&Config{ConfigDir: dir, ToolsDir: dir + "/tools", Logger: slog.Default()})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { shutdownForTest(t, e) })
	// Load synchronously rather than racing the background refresh.
	if err := e.aptIdx.ensure(t.Context()); err != nil {
		t.Skipf("no package index available here: %v", err)
	}
	sc := e.SearchWithCounts("bash")
	hits := sc.Apt
	if !sc.AptAvailable {
		t.Fatal("the package corpus reported unavailable after a successful load")
	}
	if len(hits) == 0 {
		t.Fatal("no hits for bash, which trixie certainly has")
	}
	if hits[0].Name != "bash" {
		t.Errorf("first hit = %q, want the exact match bash", hits[0].Name)
	}
	if hits[0].Candidate == "" {
		t.Errorf("bash carries no candidate version; a row would show nothing to compare against the catalog")
	}
}

// TestSyncAptHold covers why a pin needs a dpkg hold: apt can still
// upgrade a package as a DEPENDENCY of some other install, moving it
// underneath a pin that reported it frozen. apt-mark runs only when dpkg's
// record differs from the wanted hold, a hold is released even on a package
// that is not installed (apt-get -y refuses a held one), and only
// dpkg-query's unknown-package answer reads as absent (dpkg-query(1), EXIT
// STATUS); any other query failure is the sync's error.
func TestSyncAptHold(t *testing.T) {
	const unknown = "echo 'dpkg-query: no packages found matching jq' >&2; exit 1"
	record := func(want, status, version string) string {
		return "printf 'amd64\\t" + want + "\\t" + status + "\\t" + version + "\\n'"
	}
	cases := []struct {
		name    string
		dpkg    string // dpkg-query's script body; empty leaves it missing
		hold    bool
		marked  string
		wantErr string
	}{
		{name: "an unheld package is held", dpkg: record("install", "installed", "1.0"), hold: true, marked: "hold\n--\njq\n"},
		{name: "a held package is released", dpkg: record("hold", "installed", "1.0"), hold: false, marked: "unhold\n--\njq\n"},
		{name: "a held package stays held without apt-mark", dpkg: record("hold", "installed", "1.0"), hold: true},
		{name: "an unheld package stays unheld without apt-mark", dpkg: record("install", "installed", "1.0"), hold: false},
		{name: "a package that is not installed is never held", dpkg: record("install", "config-files", "1.0"), hold: true},
		{name: "a held package that is not installed is released", dpkg: record("hold", "not-installed", ""), hold: false, marked: "unhold\n--\njq\n"},
		{name: "a held package with only its config files left is released", dpkg: record("hold", "config-files", "1.0"), hold: false, marked: "unhold\n--\njq\n"},
		{name: "a held package that is not installed is not marked again", dpkg: record("hold", "not-installed", ""), hold: true},
		{name: "a package dpkg does not know needs no release", dpkg: unknown, hold: false},
		{name: "a package dpkg does not know is not held", dpkg: unknown, hold: true},
		{name: "a failed query fails the sync", dpkg: "echo 'dpkg-query: error: parsing file /var/lib/dpkg/status' >&2; exit 2", hold: true, wantErr: "parsing file"},
		{name: "exit 1 without the unknown-package answer fails the sync", dpkg: "exit 1", hold: false, wantErr: "dpkg-query jq"},
		{name: "unparseable output fails the sync", dpkg: "echo 'installed'", hold: true, wantErr: "dpkg-query jq"},
		{name: "a dpkg-query that cannot be resolved fails the sync", hold: false, wantErr: "dpkg-query"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			// Redirects and builtins only: the child's PATH is the trusted
			// set first, which under the stub is this directory alone, so a
			// script calling `touch` would fail for want of the binary and
			// its FAILURE would be mistaken for the behaviour under test.
			log := filepath.Join(t.TempDir(), "args")
			dir := filepath.Dir(stubSystemBin(t, "apt-mark",
				"#!/bin/sh\nfor a in \"$@\"; do echo \"$a\" >> "+log+"; done\n"))
			if tc.dpkg != "" {
				if err := os.WriteFile(filepath.Join(dir, "dpkg-query"), []byte("#!/bin/sh\n"+tc.dpkg+"\n"), 0o755); err != nil {
					t.Fatalf("Setup: %v", err)
				}
				if err := os.WriteFile(filepath.Join(dir, "dpkg"), []byte("#!/bin/sh\necho amd64\n"), 0o755); err != nil {
					t.Fatalf("Setup: %v", err)
				}
			}

			in := &installer{output: func(string) {}}
			err := in.syncAptHold(t.Context(), "jq", tc.hold)
			switch {
			case tc.wantErr == "" && err != nil:
				t.Fatalf("syncAptHold(jq, %v) = %v, want nil", tc.hold, err)
			case tc.wantErr != "" && (err == nil || !strings.Contains(err.Error(), tc.wantErr)):
				t.Fatalf("syncAptHold(jq, %v) = %v, want an error naming %q", tc.hold, err, tc.wantErr)
			}

			got, err := os.ReadFile(log)
			if err != nil && !errors.Is(err, os.ErrNotExist) {
				t.Fatalf("read args: %v", err)
			}
			// The -- guard travels too: a package name is untrusted input and
			// apt-mark would otherwise read a leading dash as a flag.
			if string(got) != tc.marked {
				t.Errorf("syncAptHold(jq, %v) over dpkg %q ran apt-mark %q, want %q", tc.hold, tc.dpkg, got, tc.marked)
			}
		})
	}

	// The gate runs BEFORE the subprocess: a refused name must not reach
	// apt-mark at all, so the check cannot be "apt-mark rejected it".
	t.Run("an invalid package name is refused without running apt-mark", func(t *testing.T) {
		sentinel := filepath.Join(t.TempDir(), "ran")
		dir := filepath.Dir(stubSystemBin(t, "apt-mark", "#!/bin/sh\n: > "+sentinel+"\n"))
		if err := os.WriteFile(filepath.Join(dir, "dpkg-query"), []byte("#!/bin/sh\nprintf 'amd64\\tinstall\\tinstalled\\t1.0\\n'\n"), 0o755); err != nil {
			t.Fatalf("Setup: %v", err)
		}

		in := &installer{output: func(string) {}}
		// Grammar-invalid only. A dotted name like "jq." is grammar-LEGAL by
		// design and is caught by the index oracle at install time instead; the
		// hold path runs the grammar gate alone, which is sufficient because
		// holding a name no package matches fails harmlessly at apt-mark rather
		// than installing something the caller never asked for.
		for _, bad := range []string{"pkg-", "jq;rm -rf /", "-jq", "", "JQ", "jq amd64"} {
			if err := in.syncAptHold(t.Context(), bad, true); err == nil {
				t.Errorf("syncAptHold(%q) = nil, want a refusal", bad)
			}
		}
		if _, err := os.Stat(sentinel); err == nil {
			t.Error("apt-mark ran for a name the grammar gate refused")
		}
	})
}

// TestParseDpkgPackages covers the two exclusions decided in
// aptBasePriorities's doc comment (dependencies via auto, base system
// via priority) plus the tab-separated empty-Priority column shift.
func TestParseDpkgPackages(t *testing.T) {
	dump := []byte(strings.Join([]string{
		"curl\t8.14.1-2\tinstalled\toptional\tno",            // a Dockerfile install
		"jq\t1.7.1-3\tinstalled\toptional\tno",               // ditto
		"ca-certificates\t20250419\tinstalled\tstandard\tno", // standard is NOT base: see aptBasePriorities
		"bash\t5.2.37-2\tinstalled\trequired\tyes",           // base system, excluded
		"less\t668-1\tinstalled\timportant\tno",              // base system, excluded
		"libc6\t2.41-12\tinstalled\trequired\tno",            // base system, excluded
		"libsmartcols1\t2.41-5\tinstalled\toptional\tno",     // a dependency, excluded by auto
		"gone\t1.0\tconfig-files\toptional\tno",              // purged: reports a version, files absent
		"halfway\t1.0\thalf-configured\toptional\tno",        // ditto
		"libfoo:i386\t2.0\tinstalled\toptional\tno",          // arch-qualified, reported bare
		"noprio\t1.0\tinstalled\t\tno",                       // empty Priority must not shift columns
	}, "\n"))
	auto := map[string]bool{"libsmartcols1": true}

	got := parseDpkgPackages(dump, auto)
	want := []AptPackage{
		{Name: "ca-certificates", Version: "20250419"},
		{Name: "curl", Version: "8.14.1-2"},
		{Name: "jq", Version: "1.7.1-3"},
		{Name: "libfoo", Version: "2.0"},
		{Name: "noprio", Version: "1.0"},
	}
	if !slices.Equal(got, want) {
		t.Errorf("parseDpkgPackages = %+v, want %+v", got, want)
	}
}

// TestAptAutoInstalled covers the dependency exclusion's parser. The file is
// stanza-oriented, so the package name and its flag are on different lines and
// a stanza WITHOUT the flag must not inherit the previous one's name.
func TestAptAutoInstalled(t *testing.T) {
	path := filepath.Join(t.TempDir(), "extended_states")
	body := strings.Join([]string{
		"Package: dep-one",
		"Architecture: amd64",
		"Auto-Installed: 1",
		"",
		"Package: asked-for",
		"Architecture: amd64",
		"Auto-Installed: 0",
		"",
		"Package: no-flag-at-all",
		"Architecture: amd64",
		"",
		// An ORPHAN flag: a stanza whose Package line is missing. Without
		// resetting the name at the stanza break, this marks the PREVIOUS
		// package as a dependency and hides a tool the reader installed.
		"Auto-Installed: 1",
		"",
		"Package: dep-two",
		"Auto-Installed: 1",
		"",
	}, "\n")
	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		t.Fatalf("Setup: %v", err)
	}

	got := aptAutoInstalled(path)
	for _, name := range []string{"dep-one", "dep-two"} {
		if !got[name] {
			t.Errorf("aptAutoInstalled: %q missing, want it excluded as a dependency", name)
		}
	}
	for _, name := range []string{"asked-for", "no-flag-at-all"} {
		if got[name] {
			t.Errorf("aptAutoInstalled: %q marked auto, want it shown", name)
		}
	}

	// An unreadable file shows MORE rather than fewer: apt's own default for
	// a package it has no record of is manual, and a reader can dismiss an
	// over-long list while an empty one reports a false fact.
	if auto := aptAutoInstalled(filepath.Join(t.TempDir(), "absent")); len(auto) != 0 {
		t.Errorf("aptAutoInstalled(absent) = %v, want an empty set", auto)
	}
}

// An extended-states file past the bound, or a named pipe, yields the empty
// set at once rather than being read whole or blocking.
func TestAptAutoInstalledRefusesAnOversizeOrNonRegularFile(t *testing.T) {
	dir := t.TempDir()
	big := filepath.Join(dir, "big")
	stanza := "Package: dep\nArchitecture: amd64\nAuto-Installed: 1\n\n"
	if err := os.WriteFile(big, []byte(strings.Repeat(stanza, maxExtendedStatesBytes/len(stanza)+1)), 0o600); err != nil {
		t.Fatal(err)
	}
	if auto := aptAutoInstalled(big); len(auto) != 0 {
		t.Errorf("aptAutoInstalled(a file past %d bytes) = %d names, want an empty set", maxExtendedStatesBytes, len(auto))
	}
	fifo := filepath.Join(dir, "fifo")
	if err := syscall.Mkfifo(fifo, 0o600); err != nil {
		t.Fatal(err)
	}
	done := make(chan map[string]bool, 1)
	go func() { done <- aptAutoInstalled(fifo) }()
	select {
	case auto := <-done:
		if len(auto) != 0 {
			t.Errorf("aptAutoInstalled(a named pipe) = %v, want an empty set", auto)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("aptAutoInstalled(a named pipe) has not returned after 5s")
	}
}

// TestAptEnv_PutsTheTrustedDirectoriesAheadOfTheInheritedPATH pins the wiring.
//
// It matters beyond tidiness: pinning argv[0] does not reach what apt itself, or
// a dpkg maintainer script, resolves for ITSELF. Without the reorder the
// published bin dir stays ahead of /usr/bin for those children, which is the
// exposure the pin exists to remove, on the one family that runs as root.
func TestAptEnv_PutsTheTrustedDirectoriesAheadOfTheInheritedPATH(t *testing.T) {
	t.Setenv("PATH", "/tools/bin:/usr/sbin")

	var gotPATH string
	for _, kv := range aptEnv() {
		if rest, ok := strings.CutPrefix(kv, "PATH="); ok {
			gotPATH = rest
		}
	}
	trusted := systembin.SearchPath()
	if !strings.HasPrefix(gotPATH, trusted+":") {
		t.Errorf("aptEnv PATH = %q, want it to start with the trusted set %q", gotPATH, trusted)
	}
	// Prepended, not replaced: Debian policy lets a maintainer script rely on
	// /usr/sbin, so dropping the inherited entries would trade a package's
	// postinst for a hardening the ordering already delivers.
	if !strings.Contains(gotPATH, "/usr/sbin") {
		t.Errorf("aptEnv PATH = %q, want the inherited entries kept after the trusted set", gotPATH)
	}
	// The debconf pair is what makes apt non-interactive; a reorder must not
	// disturb it.
	for _, want := range []string{"DEBIAN_FRONTEND=noninteractive", "DEBCONF_NONINTERACTIVE_SEEN=true"} {
		if !slices.Contains(aptEnv(), want) {
			t.Errorf("aptEnv() dropped %q", want)
		}
	}
}

// TestAptEnv_WithNoInheritedPATHIsTheTrustedSetAlone: a trailing separator
// would add an empty element, which resolves to the working directory.
func TestAptEnv_WithNoInheritedPATHIsTheTrustedSetAlone(t *testing.T) {
	t.Setenv("PATH", "")
	env := aptEnv()
	if got, want := env[len(env)-1], "PATH="+systembin.SearchPath(); got != want {
		t.Errorf("aptEnv() ends with %q, want %q", got, want)
	}
}
