package toolbelt

import (
	"cmp"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// versionedNpm has an npm on PATH that installs x at the version it is asked
// for, whose command is what programs holds for that version, and fails for a
// version programs lacks. newest is what the registry calls the latest.
func versionedNpm(t *testing.T, programs map[string]string, newest *string) (e *Engine, argv string) {
	t.Helper()
	dir := t.TempDir()
	argv = filepath.Join(dir, "argv")
	for version, program := range programs {
		if err := os.WriteFile(filepath.Join(dir, version), []byte("#!/bin/sh\n"+program+"\n"), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	script := "#!/bin/sh\necho \"$*\" >> '" + argv + "'\nfor last; do :; done\nmkdir -p \"$NPM_CONFIG_PREFIX/lib/node_modules/x\"\necho '{}' > \"$NPM_CONFIG_PREFIX/lib/node_modules/x/package.json\"\n" +
		"[ -e '" + dir + "'/block ] && [ \"$last\" = x@1.0.0 ] && sleep 60\n" +
		"cp '" + dir + "'/\"${last#x@}\" \"$NPM_CONFIG_PREFIX/bin/x.new\" && mv \"$NPM_CONFIG_PREFIX/bin/x.new\" \"$NPM_CONFIG_PREFIX/bin/x\"\n"
	if err := os.WriteFile(filepath.Join(dir, "npm"), []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	srv := httptest.NewTestServer(t, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		fmt.Fprintf(w, `{"version":%q}`, *newest)
	}))
	e = newTestEngineClient(t, &Catalog{Entries: map[string]CatalogEntry{}, Backends: map[string]string{SourceNpm: ""}}, srv.Client(), nil)
	job, err := e.Add(t.Context(), &AddRequest{Name: "x", Source: "npm:x", Version: "1.0.0"})
	if err != nil {
		t.Fatal(err)
	}
	if final := waitJob(t, e, job.ID); final.State != JobDone {
		t.Fatalf("install = %s %s", final.State, final.Error)
	}
	return e, argv
}

func update(t *testing.T, e *Engine, names ...string) *Job {
	t.Helper()
	job, err := e.Update(names...)
	if err != nil {
		t.Fatal(err)
	}
	return waitJob(t, e, job.ID)
}

// TestUpdate_APackageManagersBrokenVersionIsTakenBack pins the way back from a
// version installed over the working one, and what the job, the row and the next
// updates say.
func TestUpdate_APackageManagersBrokenVersionIsTakenBack(t *testing.T) {
	for name, broken := range map[string]string{
		"it crashes":             "echo 'Error: Cannot find module' >&2; exit 1",
		"it cannot start at all": "echo 'node: not found' >&2; exit 127",
	} {
		t.Run(name, func(t *testing.T) {
			newest := "2.0.0"
			e, argv := versionedNpm(t, map[string]string{"1.0.0": "echo x 1", "2.0.0": broken, "2.0.1": "echo x 2"}, &newest)
			final := update(t, e)
			row := rowOf(t, e)
			if final.State != JobFailed || !strings.Contains(final.Error, "installed 2.0.0 but its install check failed") || !strings.Contains(final.Error, "1.0.0 stays in use") {
				t.Errorf("update = %s %q, want it failed with both halves", final.State, final.Error)
			}
			if got := runTool(e, "x"); got != "x 1" || row.Version != "1.0.0" || row.InstalledVersion != "1.0.0" || !strings.Contains(row.LastError, "2.0.0") {
				t.Errorf("bin/x answers %q, row %s installed %s, last_error %q; want 1.0.0 back with the reason", got, row.Version, row.InstalledVersion, row.LastError)
			}

			if row.Latest != "" {
				t.Errorf("latest = %s, want nothing an update of all would pass over", row.Latest)
			}

			calls := len(readArgv(t, argv))
			final = update(t, e)
			if out := strings.Join(final.OutputTail, "\n"); final.State != JobDone || len(readArgv(t, argv)) != calls || !strings.Contains(out, "2.0.0 was not taken here on") {
				t.Errorf("the next update = %s after %d more calls of npm, output %q; want it to pass over 2.0.0", final.State, len(readArgv(t, argv))-calls, out)
			}
			if rowOf(t, e).LastError == "" {
				t.Error("the row forgot why it stays at 1.0.0")
			}
			if final = update(t, e, "x"); final.State != JobFailed || len(readArgv(t, argv)) != calls+2 {
				t.Errorf("an update by name = %s after %d more calls, want 2.0.0 tried and taken back again", final.State, len(readArgv(t, argv))-calls)
			}

			newest = "2.0.1"
			if final = update(t, e); final.State != JobDone || rowOf(t, e).InstalledVersion != "2.0.1" || rowOf(t, e).LastError != "" {
				t.Errorf("with 2.0.1 out: %s %q, installed %s; want it taken and the row clean", final.State, final.Error, rowOf(t, e).InstalledVersion)
			}
		})
	}
}

func reconcile(t *testing.T, e *Engine) *Job {
	t.Helper()
	job, _, err := e.Reconcile(ReconcileMissing)
	if err != nil {
		t.Fatal(err)
	}
	return waitJob(t, e, job.ID)
}

// When the old version cannot be had at that moment, or does not work any more,
// the job says so and the next pass goes on with it.
func TestUpdate_TheWayBackFails(t *testing.T) {
	for name, tc := range map[string]struct{ now, want string }{
		"it is not there": {"", "npm failed"},
		"it is broken":    {"#!/bin/sh\nexit 127\n", "installed 1.0.0 but its install check failed"},
	} {
		t.Run(name, func(t *testing.T) {
			newest := "2.0.0"
			e, argv := versionedNpm(t, map[string]string{"1.0.0": "echo x 1", "2.0.0": "exit 1"}, &newest)
			old := filepath.Join(filepath.Dir(argv), "1.0.0")
			working, err := os.ReadFile(old)
			if err != nil {
				t.Fatal(err)
			}
			if err := os.Remove(old); err != nil {
				t.Fatal(err)
			}
			if tc.now != "" {
				if err := os.WriteFile(old, []byte(tc.now), 0o755); err != nil {
					t.Fatal(err)
				}
			}
			final := update(t, e)
			if final.State != JobFailed || !strings.Contains(final.Error, "1.0.0 could not be installed again either") || !strings.Contains(final.Error, tc.want) {
				t.Errorf("update = %s %q, want both failures", final.State, final.Error)
			}
			if row := rowOf(t, e); row.Version != "1.0.0" || row.LastError == "" {
				t.Errorf("row = %s, last_error %q; want 1.0.0 asked for again", row.Version, row.LastError)
			}
			if err := os.WriteFile(old, working, 0o755); err != nil {
				t.Fatal(err)
			}
			if final := reconcile(t, e); final.State != JobDone || runTool(e, "x") != "x 1" {
				t.Errorf("the next pass = %s %q, x answers %q; want 1.0.0 back", final.State, final.Error, runTool(e, "x"))
			}
		})
	}
}

// A stop in the middle of the way back leaves a row that the next pass brings
// back.
func TestUpdate_AStopDuringTheWayBack(t *testing.T) {
	newest := "2.0.0"
	e, argv := versionedNpm(t, map[string]string{"1.0.0": "echo x 1", "2.0.0": "exit 1"}, &newest)
	block := filepath.Join(filepath.Dir(argv), "block")
	if err := os.WriteFile(block, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	job, err := e.Update()
	if err != nil {
		t.Fatal(err)
	}
	until(t, "npm installs 1.0.0 again", func() bool { return len(readArgv(t, argv)) == 3 })
	if !e.CancelJob(job.ID) {
		t.Fatal("the job is not there to be stopped")
	}
	waitJob(t, e, job.ID)
	st, err := e.store.State()
	if err != nil {
		t.Fatal(err)
	}
	if row, s := rowOf(t, e), st.Tools["x"]; row.Version != "1.0.0" || s.InstalledVersion != "1.0.0" || !s.unproven() {
		t.Errorf("row = %s, state %+v after the stop, want 1.0.0 with nothing proven", row.Version, s)
	}
	if err := os.Remove(block); err != nil {
		t.Fatal(err)
	}
	if final := reconcile(t, e); final.State != JobDone || runTool(e, "x") != "x 1" {
		t.Errorf("the next pass = %s %q, x answers %q; want 1.0.0 back", final.State, final.Error, runTool(e, "x"))
	}
}

// A pinned tool that a person updates by its name goes back to its pin, and no
// later pass tries again.
func TestUpdate_APinnedToolGoesBackToItsPin(t *testing.T) {
	newest := "2.0.0"
	e, argv := versionedNpm(t, map[string]string{"1.0.0": "echo x 1", "2.0.0": "exit 1"}, &newest)
	pin := true
	if _, err := e.Patch("x", PatchRequest{Pin: &pin}); err != nil {
		t.Fatal(err)
	}
	if final := update(t, e, "x"); final.State != JobFailed {
		t.Errorf("update = %s, want it failed", final.State)
	}
	calls := len(readArgv(t, argv))
	reconcile(t, e)
	m, err := e.store.LoadManifest()
	if err != nil {
		t.Fatal(err)
	}
	if row := m.Tools["x"]; row.Version != "1.0.0" || !row.Pin || len(readArgv(t, argv)) != calls || runTool(e, "x") != "x 1" {
		t.Errorf("row %+v after %d more calls of npm, want the pin at 1.0.0 and no call", row, len(readArgv(t, argv))-calls)
	}
}

// Installing the old version again, as after a deleted file, does not make the
// refused one wanted.
func TestUpdate_ARepairKeepsTheRefusal(t *testing.T) {
	newest := "2.0.0"
	e, argv := versionedNpm(t, map[string]string{"1.0.0": "echo x 1", "2.0.0": "exit 1"}, &newest)
	update(t, e)
	if err := os.Remove(filepath.Join(npmBinDir(e.toolsDir), "x")); err != nil {
		t.Fatal(err)
	}
	if final := reconcile(t, e); final.State != JobDone {
		t.Fatalf("the repair = %s %s", final.State, final.Error)
	}
	calls := len(readArgv(t, argv))
	if update(t, e); len(readArgv(t, argv)) != calls {
		t.Error("the update tried 2.0.0 again, want it passed over")
	}
}

// What a person wrote on the row while the version was tried stays.
// What cannot be written down is not begun.
func TestRefuse_WithoutARecord(t *testing.T) {
	e := newTestEngineClient(t, nil, nil, nil)
	asked := Tool{Source: "npm:x", Version: "2.0.0"}
	seedManifest(t, e, map[string]Tool{"x": asked})
	if err := os.Remove(e.store.statePath); err != nil && !os.IsNotExist(err) {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(e.store.statePath, "in-the-way"), 0o755); err != nil {
		t.Fatal(err)
	}
	if e.refuse("x", &asked, ReplacedVersion{Version: "1.0.0"}) {
		t.Error("refuse = true with a state file that cannot be written")
	}
}

func TestRefuse_LeavesAChangedRowAlone(t *testing.T) {
	e := newTestEngineClient(t, nil, nil, nil)
	seedManifest(t, e, map[string]Tool{"x": {Source: "npm:x", Version: "3.0.0"}})
	one := ReplacedVersion{Version: "1.0.0"}
	if e.refuse("x", &Tool{Source: "npm:x", Version: "2.0.0"}, one) || rowOf(t, e).Version != "3.0.0" {
		got := rowOf(t, e).Version
		t.Errorf("version = %s, want what the person wrote", got)
	}
	if e.refuse("x", &Tool{Source: "npm:x", Version: "3.0.0", VersionArgs: []string{"version"}}, one) || rowOf(t, e).Version != "3.0.0" {
		got := rowOf(t, e).Version
		t.Errorf("version = %s, want it left to the choice the person made since", got)
	}
}

// The row goes back as a whole, in one that is pinned too.
func TestRefuse_WritesVersionAndPython(t *testing.T) {
	e := newTestEngineClient(t, nil, nil, nil)
	asked := Tool{Source: "pip:x", Version: "2.0.0", Python: "3.15", Pin: true}
	seedManifest(t, e, map[string]Tool{"x": asked})
	asked.Pin = false
	if !e.refuse("x", &asked, ReplacedVersion{Version: "1.0.0", Python: "3.14"}) {
		t.Error("the row was left alone")
	}
	m, err := e.store.LoadManifest()
	if err != nil {
		t.Fatal(err)
	}
	if got := m.Tools["x"]; got.Version != "1.0.0" || got.Python != "3.14" || !got.Pin {
		t.Errorf("row = %+v, want 1.0.0 on 3.14, pinned", got)
	}
}

// TestNoteReplaced pins which change has something to go back to: another version
// or another Python, but not the same install again.
func TestNoteReplaced(t *testing.T) {
	for name, tc := range map[string]struct {
		ask  Tool
		want string
	}{
		"another version":  {Tool{Version: "2.0.0", Python: "3.14"}, "1.0.0"},
		"another Python":   {Tool{Version: "1.0.0", Python: "3.15"}, "1.0.0"},
		"the same again":   {Tool{Version: "1.0.0", Python: "3.14"}, ""},
		"only its scripts": {Tool{Version: "1.0.0", Python: "3.14", AllowScripts: true}, ""},
	} {
		t.Run(name, func(t *testing.T) {
			e := newTestEngineClient(t, nil, nil, nil)
			writeStub(t, e, "x", "echo x 1")
			st := ToolStatus{InstalledVersion: "1.0.0", Python: "3.14", Source: "pip:x", Bins: []string{"x"}}
			tc.ask.Source = "pip:x"
			got, err := e.noteReplaced(t.Context(), "x", &tc.ask, &st)
			if err != nil {
				t.Fatal(err)
			}
			state, err := e.store.State()
			if err != nil {
				t.Fatal(err)
			}
			if want := map[string]ReplacedVersion{"1.0.0": {Version: "1.0.0", Python: "3.14", Answered: true}}[tc.want]; got != want || state.Tools["x"].Replaced != want {
				t.Errorf("noteReplaced = %+v, on record %+v; want %+v in both", got, state.Tools["x"].Replaced, want)
			}
		})
	}
}

// What a person asks for while the new version is checked stands: the way back
// ends there and leaves the tool to the job of that change.
func TestUpdate_AChangeDuringTheCheck(t *testing.T) {
	newest, dir := "2.0.0", t.TempDir()
	e, argv := versionedNpm(t, map[string]string{
		"1.0.0": "echo x 1", "3.0.0": "echo x 3",
		"2.0.0": "touch '" + dir + "/asked'; while [ ! -e '" + dir + "/on' ]; do sleep 0.05; done; exit 1",
	}, &newest)
	job, err := e.Update()
	if err != nil {
		t.Fatal(err)
	}
	until(t, "2.0.0 is checked", func() bool { _, err := os.Stat(filepath.Join(dir, "asked")); return err == nil })
	three := "3.0.0"
	change, err := e.Patch("x", PatchRequest{Version: &three})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "on"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	waitJob(t, e, job.ID)
	if final := waitJob(t, e, change.ID); final.State != JobDone || runTool(e, "x") != "x 3" {
		t.Errorf("the change = %s %q, x answers %q; want 3.0.0", final.State, final.Error, runTool(e, "x"))
	}
	var asked []string
	for _, call := range readArgv(t, argv) {
		asked = append(asked, call[strings.LastIndex(call, "@")+1:])
	}
	if got := strings.Join(asked, " "); got != "1.0.0 2.0.0 3.0.0" {
		t.Errorf("npm installed %s, want no way back in between", got)
	}
}

// A stop between an install over the working version and its check leaves a note,
// so the next pass proves what is on disk, and still knows what to go back to.
func TestReconcile_AnInstallThatWasStoppedBeforeItsCheck(t *testing.T) {
	const works, breaks = "echo x 2", "exit 1"
	for name, tc := range map[string]struct {
		two, asked, recorded string // the program of 2.0.0, which is on disk, the row's version and the recorded one
		answer, version      string
		wantErr              string
		calls                int
	}{
		"the new version is broken":       {breaks, "2.0.0", "2.0.0", "x 1", "1.0.0", "1.0.0 stays in use", 1},
		"the new version works":           {works, "2.0.0", "2.0.0", "x 2", "2.0.0", "", 0},
		"put back before it was recorded": {works, "1.0.0", "1.0.0", "x 1", "1.0.0", "", 1},
		"stopped before it was recorded":  {works, "2.0.0", "1.0.0", "x 2", "2.0.0", "", 1},
	} {
		t.Run(name, func(t *testing.T) {
			newest := "2.0.0"
			e, argv := versionedNpm(t, map[string]string{"1.0.0": "echo x 1", "2.0.0": tc.two}, &newest)
			if err := os.WriteFile(filepath.Join(npmBinDir(e.toolsDir), "x"), []byte("#!/bin/sh\n"+tc.two+"\n"), 0o755); err != nil {
				t.Fatal(err)
			}
			if err := e.store.MutateManifest(func(m *Manifest) error {
				row := m.Tools["x"]
				row.Version = tc.asked
				m.Tools["x"] = row
				return nil
			}); err != nil {
				t.Fatal(err)
			}
			if err := e.store.setToolStatus("x", func(s *ToolStatus) {
				s.InstalledVersion, s.Replaced = tc.recorded, ReplacedVersion{Version: "1.0.0", Answered: true}
			}); err != nil {
				t.Fatal(err)
			}
			before := len(readArgv(t, argv))
			final := reconcile(t, e)
			if (final.State == JobDone && final.Error == "") != (tc.wantErr == "") || !strings.Contains(final.Error, tc.wantErr) {
				t.Errorf("the next pass = %s %q, want an error with %q", final.State, final.Error, tc.wantErr)
			}
			if got := len(readArgv(t, argv)) - before; got != tc.calls {
				t.Errorf("npm ran %d times, want %d", got, tc.calls)
			}
			st, err := e.store.State()
			if err != nil {
				t.Fatal(err)
			}
			if s := st.Tools["x"]; runTool(e, "x") != tc.answer || rowOf(t, e).Version != tc.version || s.InstalledVersion != tc.version || s.Replaced != (ReplacedVersion{}) {
				t.Errorf("x answers %q, row %s, state %+v; want %s and the note gone", runTool(e, "x"), rowOf(t, e).Version, s, tc.version)
			}
			before = len(readArgv(t, argv))
			if final := reconcile(t, e); final.State != JobDone || len(readArgv(t, argv)) != before {
				t.Errorf("the pass after = %s %q, output %q, want nothing to do", final.State, final.Error, final.OutputTail)
			}
		})
	}
}

// A note about another source's version is no way back for the new source's.
func TestCommitInstall_AnotherSourceDropsTheNote(t *testing.T) {
	note := ReplacedVersion{Version: "1.0.0", Answered: true}
	for name, tc := range map[string]struct {
		source string
		want   ReplacedVersion
	}{
		"the same source": {"npm:x", note},
		"another source":  {"npm:y", ReplacedVersion{}},
	} {
		t.Run(name, func(t *testing.T) {
			e := newTestEngine(t, nil)
			if err := e.store.setToolStatus("x", func(s *ToolStatus) {
				s.InstalledVersion, s.Source, s.Replaced = "1.0.0", "npm:x", note
			}); err != nil {
				t.Fatal(err)
			}
			if err := e.commitInstall("x", &Tool{Source: tc.source, Version: "2.0.0"}, &installOutcome{}); err != nil {
				t.Fatal(err)
			}
			st, err := e.store.State()
			if err != nil {
				t.Fatal(err)
			}
			if got := st.Tools["x"].Replaced; got != tc.want {
				t.Errorf("the note = %+v, want %+v", got, tc.want)
			}
		})
	}
}

// The way back runs no install script that the person has forbidden since.
func TestUpdate_TheWayBackRunsNoForbiddenScript(t *testing.T) {
	newest := "2.0.0"
	e, argv := versionedNpm(t, map[string]string{"1.0.0": "echo x 1", "2.0.0": "exit 1"}, &newest)
	allow, forbid, version := true, false, "2.0.0"
	job, err := e.Patch("x", PatchRequest{AllowScripts: &allow})
	if err != nil {
		t.Fatal(err)
	}
	waitJob(t, e, job.ID)
	if job, err = e.Patch("x", PatchRequest{AllowScripts: &forbid, Version: &version}); err != nil {
		t.Fatal(err)
	}
	waitJob(t, e, job.ID)
	calls := readArgv(t, argv)
	if last := calls[len(calls)-1]; !strings.HasSuffix(last, "x@1.0.0") || !strings.Contains(last, "--ignore-scripts=true") {
		t.Errorf("npm %q, want 1.0.0 back without its scripts", last)
	}
}

// TestPredecessor pins what counts as a version to go back to: a working one of
// the same source that a package manager is about to write over, with the choices
// it was installed with.
func TestPredecessor(t *testing.T) {
	noted := ReplacedVersion{Version: "0.9.0", Answered: true}
	one := ReplacedVersion{Version: "1.0.0", Python: "3.14", AllowScripts: true, Answered: true}
	silent := one
	silent.Answered = false
	for name, tc := range map[string]struct {
		source, program string
		st              ToolStatus
		want            ReplacedVersion
	}{
		"npm":                       {source: "npm:x", want: one},
		"pip":                       {source: "pip:x", want: one},
		"cargo":                     {source: "cargo:x", want: one},
		"go":                        {source: "go:example.com/x", want: one},
		"a download":                {source: "release:github/o/x"},
		"a script":                  {source: SourceManual},
		"another source":            {source: "npm:x", st: ToolStatus{Source: "npm:other"}},
		"another source, noted too": {source: "npm:x", st: ToolStatus{Source: "npm:other", Replaced: noted}},
		"the same source":           {source: "npm:x", st: ToolStatus{Source: "npm:x"}, want: one},
		"it does not work":          {source: "npm:x", program: "exit 127"},
		"it ends with an error":     {source: "npm:x", program: "exit 3", want: silent},
		"one that was noted":        {source: "npm:x", program: "exit 1", st: ToolStatus{Replaced: noted}, want: noted},
	} {
		t.Run(name, func(t *testing.T) {
			e := newTestEngineClient(t, nil, nil, nil)
			writeStub(t, e, "x", cmp.Or(tc.program, "echo x 1"))
			st := tc.st
			st.InstalledVersion, st.Python, st.AllowScripts, st.Bins = "1.0.0", "3.14", true, []string{"x"}
			if got := e.predecessor(t.Context(), "x", &Tool{Source: tc.source, Version: "2.0.0", Python: "3.15"}, &st); got != tc.want {
				t.Errorf("predecessor = %+v, want %+v", got, tc.want)
			}
		})
	}
}

// Only an error status that the old version did not give is a crash, and none
// that refuses the argument.
func TestReplacedVersion_Crashed(t *testing.T) {
	fine := ReplacedVersion{Version: "1.0.0", Answered: true}
	for name, tc := range map[string]struct {
		before ReplacedVersion
		now    probeVerdict
		want   bool
	}{
		"a crash":                {fine, probeVerdict{OK: true, exit: 1}, true},
		"an answer":              {fine, probeVerdict{OK: true}, false},
		"an unknown argument":    {fine, probeVerdict{OK: true, exit: 1, refused: true}, false},
		"no version before":      {ReplacedVersion{}, probeVerdict{OK: true, exit: 1}, false},
		"the old one did it too": {ReplacedVersion{Version: "1.0.0"}, probeVerdict{OK: true, exit: 1}, false},
	} {
		if got := tc.before.crashed(&tc.now); got != tc.want {
			t.Errorf("%s: crashed = %v, want %v", name, got, tc.want)
		}
	}
}

// A refused download leaves the row at the version in use, so no later pass
// tries to install the refused one.
func TestUpdate_ARefusedDownloadLeavesTheRow(t *testing.T) {
	client, cat := releaseFixture(t, map[string]string{"v1.0.0": "#!/bin/sh\necho tool", "v2.0.0": "#!/bin/sh\nexit 1"})
	e := newTestEngineClient(t, cat, client, nil)
	addFixtureTool(t, e, "tool", "v1.0.0", false)
	if final := update(t, e); final.State != JobFailed || !strings.Contains(final.Error, "v1.0.0 stays in use") {
		t.Errorf("update = %s %q, want it failed and the old version named", final.State, final.Error)
	}
	if got := rowOf(t, e); got.Version != "v1.0.0" || got.InstalledVersion != "v1.0.0" || got.LastError == "" {
		t.Errorf("row = %s, installed %s, last_error %q; want v1.0.0 with the reason", got.Version, got.InstalledVersion, got.LastError)
	}
	if final := update(t, e); final.State != JobDone {
		t.Errorf("the next update = %s %q, want it to pass over v2.0.0", final.State, final.Error)
	}
}

// What was refused is tried again after a week, or once the person changed what
// can make it work.
func TestToolStatus_RefusedUntil(t *testing.T) {
	now := time.Date(2027, 1, 8, 0, 0, 0, 0, time.UTC)
	refused := Tool{Source: "npm:x", Version: "2.0.0"}
	st := ToolStatus{Refused: RefusedVersion{At: now.Add(-6 * day), Choice: refusalOf(&refused)}}
	row := Tool{Source: "npm:x", Version: "1.0.0"}
	if got := st.refusedUntil(&row, "2.0.0", now); !got.Equal(now.Add(day)) {
		t.Errorf("refused until %s, want one more day", got)
	}
	for name, tc := range map[string]struct {
		row     Tool
		version string
		now     time.Time
	}{
		"another version":     {row, "2.0.1", now},
		"another source":      {Tool{Source: "npm:other", Version: "1.0.0"}, "2.0.0", now},
		"a week later":        {row, "2.0.0", now.Add(day)},
		"scripts are allowed": {Tool{Source: "npm:x", Version: "1.0.0", AllowScripts: true}, "2.0.0", now},
		"another command":     {Tool{Source: "npm:x", Version: "1.0.0", VersionArgs: []string{"version"}}, "2.0.0", now},
	} {
		if got := st.refusedUntil(&tc.row, tc.version, tc.now); !got.IsZero() {
			t.Errorf("%s: refused until %s, want it tried", name, got)
		}
	}
}
