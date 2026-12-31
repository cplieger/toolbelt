package toolbelt

import (
	"cmp"
	"context"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
	"unicode/utf8"
)

// placeServer writes the command srv into e's bin/, a shell script that has
// say, which sends one message, and counts each start as a server in asked.
func placeServer(t *testing.T, e *Engine, script string) (asked func() int) {
	t.Helper()
	notes := filepath.Join(t.TempDir(), "asked")
	body := "#!/bin/sh\n[ \"$1\" = --version ] && exec echo 1\necho >> '" + notes + "'\n" +
		"IFS= read -r head; case \"$head\" in Content-Length:*) ;; *) exit 9;; esac\n" +
		"say() { printf 'Content-Length: %d\\r\\n\\r\\n%s' ${#1} \"$1\"; }\n" + script + "\n"
	if err := os.WriteFile(filepath.Join(e.binDir(), "srv"), []byte(body), 0o755); err != nil {
		t.Fatal(err)
	}
	return func() int {
		data, _ := os.ReadFile(notes)
		return len(data)
	}
}

// waitAsked waits for the job id and for the question to the servers that follows
// it, and returns the job that asked, or the first one when nothing was asked.
func waitAsked(t *testing.T, e *Engine, id string) *Job {
	t.Helper()
	done := waitJob(t, e, id)
	for {
		active, _, recent := e.Jobs()
		switch {
		case active != nil:
			waitJob(t, e, active.ID)
		case recent[0].Kind == JobKindCheckServers:
			return recent[0]
		default:
			return done
		}
	}
}

func TestAskServer(t *testing.T) {
	const stay = "; exec sleep 60"
	for name, tc := range map[string]struct {
		script   string
		why      string
		wait     time.Duration
		answered bool
	}{
		"a result":                      {script: `say '{"jsonrpc":"2.0","id":1,"result":{"capabilities":{}}}'` + stay, answered: true},
		"other messages first":          {script: `echo starting; say '{"method":"window/logMessage","params":{"id":1}}'; say '{"id":1,"method":"client/x"}'; say '{"id":7,"error":{"message":"no"}}'; sleep 0.1; say '{"id":1,"result":null}'` + stay, answered: true},
		"in two pieces":                 {script: `printf 'Content-Type: x\r\ncontent-length: 21\r\n'; sleep 0.1; printf '\r\n{"id":1,'; sleep 0.1; printf '"result":{}} '` + stay, answered: true},
		"an error":                      {script: `say '{"id":1,"error":{"code":-32603,"message":"no TypeScript\nin '"$(dirname "$0")"'"}}'` + stay, why: "no TypeScript in ToolsDir/bin", answered: true},
		"an error without words":        {script: `say '{"id":1,"error":{}}'` + stay, why: "it answered with an error", answered: true},
		"an end":                        {script: `echo "cannot find module x" >&2; exit 1`, why: "it ended without an answer: cannot find module x", answered: true},
		"a silent end":                  {script: `exit 3`, why: "it ended without an answer: exit status 3", answered: true},
		"a good end without an answer":  {script: `exit 0`, why: "it ended without an answer", answered: true},
		"a banner before the header":    {script: `printf 'Server 1.0 '; say '{"id":1,"result":{}}'` + stay, answered: true},
		"no result and no error":        {script: `say '{"id":1}'; exit 0`, why: "it ended without an answer", answered: true},
		"an answer while it is stopped": {script: `trap "say '{\"id\":1,\"error\":{\"message\":\"late\"}}'; exit" TERM; while :; do sleep 0.05; done`, wait: 2 * time.Second},
		"an error of blanks":            {script: `say '{"id":1,"error":{"message":" \n"}}'` + stay, why: "it answered with an error", answered: true},
		"a fault of its own":            {script: `kill -SEGV $$`, why: "it ended without an answer: signal: segmentation fault", answered: true},
		"silence":                       {script: `exec sleep 60`, wait: 300 * time.Millisecond},
		"an error beside a null result": {script: `say '{"id":1,"result":null,"error":{"message":"no"}}'` + stay, why: "no", answered: true},
	} {
		t.Run(name, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), cmp.Or(tc.wait, time.Minute))
			defer cancel()
			t.Setenv("TMPDIR", t.TempDir())
			e := newTestEngine(t, nil)
			placeServer(t, e, `: > "$(mktemp)"; `+tc.script)
			// A wait that goes on after the answer ends with ctx, which is no answer.
			why, answered, err := e.askServer(ctx, []string{"srv", "--stdio"})
			why = strings.TrimSuffix(why, " (core dumped)") // the host's choice
			if err != nil || why != tc.why || answered != tc.answered {
				t.Errorf("askServer = %q, %v, %v; want %q, %v", why, answered, err, tc.why, tc.answered)
			}
			if left, err := os.ReadDir(os.Getenv("TMPDIR")); err != nil || len(left) != 0 {
				t.Errorf("%v, %v left in the temporary folder, want nothing", left, err)
			}
		})
	}
}

func TestAskServer_ANameThatIsNotThere(t *testing.T) {
	e := newTestEngine(t, nil)
	if why, answered, err := e.askServer(t.Context(), []string{"gone"}); err != nil || !answered || !strings.Contains(why, "no such file") || strings.Contains(why, e.toolsDir) {
		t.Errorf("askServer = %q, %v; want the missing command named without a path", why, answered)
	}
}

// TestCheckServers_AsksAgainWhenWhatItNeedsMoved pins the case the check was
// made for: the server stayed as it was, and a tool below it did not.
func TestCheckServers_AsksAgainWhenWhatItNeedsMoved(t *testing.T) {
	e := newTestEngine(t, &Catalog{Entries: map[string]CatalogEntry{
		"srv": {Name: "srv", Source: SourceManual, Version: "1", Install: "true", LspCommand: []string{"srv"}},
	}})
	asked := placeServer(t, e, `case "$(lib)" in *2*) say '{"id":1,"error":{"message":"needs lib 1"}}';; *) say '{"id":1,"result":{}}';; esac; exec sleep 60`)
	lib := func(version string) string {
		return "mkdir -p \"$OPT/lib\"; printf '#!/bin/sh\\necho " + version + "\\n' > \"$OPT/lib/lib\"; chmod +x \"$OPT/lib/lib\"; ln -sf \"$OPT/lib/lib\" \"$BIN/lib\""
	}
	add := func(req *AddRequest) *Job {
		t.Helper()
		job, err := e.Add(t.Context(), req)
		if err != nil {
			t.Fatal(err)
		}
		return waitAsked(t, e, job.ID)
	}
	row := func() ToolInfo {
		t.Helper()
		inv, err := e.Inventory()
		if err != nil {
			t.Fatal(err)
		}
		for _, got := range inv.Tools {
			if got.Name == "srv" {
				return got
			}
		}
		t.Fatal("no row srv")
		return ToolInfo{}
	}
	add(&AddRequest{Name: "lib", Source: SourceManual, Version: "1", Install: lib("1")})
	add(&AddRequest{Name: "srv", Source: SourceManual, Version: "1", Install: "true", Requires: []string{"lib"}})
	if got := row(); got.ServerError != "" || asked() != 1 {
		t.Fatalf("server_error %q after %d questions, want none after one", got.ServerError, asked())
	}
	job, _, err := e.Reconcile(ReconcileMissing)
	if err != nil {
		t.Fatal(err)
	}
	waitAsked(t, e, job.ID)
	if asked() != 1 {
		t.Errorf("asked %d times although nothing moved, want once", asked())
	}

	two, script := "2", lib("2")
	if job, err = e.Patch("lib", PatchRequest{Version: &two, Install: &script}); err != nil {
		t.Fatal(err)
	}
	final := waitAsked(t, e, job.ID)
	if got := row(); final.State != JobDone || !got.Installed || got.ServerError != "needs lib 1" || asked() != 2 {
		t.Errorf("job %s, installed %v, server_error %q after %d questions; want it done, installed and named after two", final.State, got.Installed, got.ServerError, asked())
	}
	if !strings.Contains(strings.Join(final.OutputTail, "\n"), "srv is installed but cannot serve as a language server: needs lib 1") {
		t.Errorf("output = %q, want a warning", final.OutputTail)
	}
}

// A host that cannot start the server, or that kills it, says nothing about it.
func TestAskServer_AFaultOfTheHostIsNoVerdict(t *testing.T) {
	for _, signal := range []string{"KILL", "TERM"} {
		t.Run("stopped with "+signal, func(t *testing.T) {
			e := newTestEngine(t, nil)
			placeServer(t, e, `kill -`+signal+` $$`)
			if why, answered, err := e.askServer(t.Context(), []string{"srv"}); err == nil || answered || why != "" {
				t.Errorf("askServer = %q, %v, %v; want an error alone", why, answered, err)
			}
		})
	}
	t.Run("a file that is still written", func(t *testing.T) {
		e := newTestEngine(t, nil)
		placeServer(t, e, `:`)
		f, err := os.OpenFile(filepath.Join(e.binDir(), "srv"), os.O_WRONLY|os.O_APPEND, 0)
		if err != nil {
			t.Fatal(err)
		}
		defer f.Close()
		if why, answered, err := e.askServer(t.Context(), []string{"srv"}); err == nil || answered || why != "" {
			t.Errorf("askServer = %q, %v, %v; want an error alone", why, answered, err)
		}
	})
}

// serverEngine is an engine that knows the manual tools srv and srv2, whose
// lsp_command came from an app's overlay.
func serverEngine(t *testing.T) *Engine {
	t.Helper()
	c := &Catalog{Entries: map[string]CatalogEntry{"srv": {Name: "srv", Source: SourceManual, Version: "1", Install: "true"}}}
	c.Entries["srv2"] = CatalogEntry{Name: "srv2", Source: SourceManual, Version: "1", Install: "true"}
	if err := ApplyOverlay(c, []byte(`{"entries":{"srv":{"lsp_command":["srv"]},"srv2":{"lsp_command":["srv"]}}}`), nil); err != nil {
		t.Fatal(err)
	}
	return newTestEngine(t, c)
}

// TestCheckServers_AfterEachKindOfJob pins which jobs ask, that the app's own
// list is what names the command, and that no log line has the server's words.
func TestCheckServers_AfterEachKindOfJob(t *testing.T) {
	for name, start := range map[string]func(e *Engine) (*Job, error){
		"install": func(e *Engine) (*Job, error) { return e.Install("srv") },
		"update":  func(e *Engine) (*Job, error) { return e.Update() },
		"reconcile": func(e *Engine) (*Job, error) {
			job, _, err := e.Reconcile(ReconcileMissing)
			return job, err
		},
	} {
		t.Run(name, func(t *testing.T) {
			e := serverEngine(t)
			var logged strings.Builder
			e.log = slog.New(slog.NewTextHandler(&logged, nil))
			asked := placeServer(t, e, `say '{"id":1,"error":{"message":"SECRET"}}'; exec sleep 60`)
			job, err := e.Add(t.Context(), &AddRequest{Name: "srv", Source: SourceManual, Version: "1", Install: "true"})
			if err != nil {
				t.Fatal(err)
			}
			waitAsked(t, e, job.ID)
			e.servers.forget("srv") // as after a start
			before := asked()
			if job, err = start(e); err != nil {
				t.Fatal(err)
			}
			waitAsked(t, e, job.ID)
			if got := rowOf(t, e).ServerError; got != "SECRET" || asked() != before+1 {
				t.Errorf("server_error %q after %d more questions, want the server's words after one", got, asked()-before)
			}
			if !strings.Contains(logged.String(), "tools.server.unusable") || strings.Contains(logged.String(), "SECRET") {
				t.Errorf("log = %q, want the server named without its words", logged.String())
			}
		})
	}
}

// An install ends when it is done: a server that says nothing keeps nobody
// waiting for it.
func TestCheckServers_NoJobWaitsForThem(t *testing.T) {
	e := serverEngine(t)
	asked := placeServer(t, e, `exec sleep 60`)
	job, err := e.Add(t.Context(), &AddRequest{Name: "srv", Source: SourceManual, Version: "1", Install: "true"})
	if err != nil {
		t.Fatal(err)
	}
	if final := waitJob(t, e, job.ID); final.State != JobDone {
		t.Fatalf("install = %s %s", final.State, final.Error)
	}
	waitFor(t, "the server is asked", func() bool { return asked() == 1 })
	active, _, _ := e.Jobs()
	if active == nil || active.Kind != JobKindCheckServers || active.State != JobRunning {
		t.Fatalf("the job after it = %+v, want the question", active)
	}
	inv, err := e.Inventory()
	if err != nil {
		t.Fatal(err)
	}
	if row := inv.Tools[0]; !row.Installed || row.Installing {
		t.Errorf("the row while the server is asked = %+v, want it installed", row)
	}
}

// TestCheckServers_SilenceEndsTheJobInTime pins that the servers of one job
// share one wait, that another job asks the rest, and that each is asked once.
func TestCheckServers_SilenceEndsTheJobInTime(t *testing.T) {
	orig := lspAnswerWait
	t.Cleanup(func() { lspAnswerWait = orig })
	lspAnswerWait = 500 * time.Millisecond
	e := serverEngine(t)
	asked := placeServer(t, e, `exec sleep 60`)
	for _, name := range []string{"srv", "srv2"} {
		job, err := e.Add(t.Context(), &AddRequest{Name: name, Source: SourceManual, Version: "1", Install: "true", Probe: "srv"})
		if err != nil {
			t.Fatal(err)
		}
		waitAsked(t, e, job.ID)
	}
	if asked() != 2 {
		t.Fatalf("asked %d times, want each server once", asked())
	}
	e.servers.forget("srv") // both as after a start
	e.servers.forget("srv2")
	for i, want := range []int{4, 4} {
		job, _, err := e.Reconcile(ReconcileMissing)
		if err != nil {
			t.Fatal(err)
		}
		if final := waitAsked(t, e, job.ID); final.State != JobDone || rowOf(t, e).ServerError != "" || asked() != want {
			t.Errorf("job %d = %s, server_error %q after %d questions, want it done, none and %d", i, final.State, rowOf(t, e).ServerError, asked(), want)
		}
	}
}

// TestCheckServers_ARestOfTheWaitIsNoTurn pins that a server which had only
// what another one left of the wait is asked again.
func TestCheckServers_ARestOfTheWaitIsNoTurn(t *testing.T) {
	orig := lspAnswerWait
	t.Cleanup(func() { lspAnswerWait = orig })
	e := serverEngine(t)
	asked := placeServer(t, e, `sleep 4; say '{"id":1,"error":{"message":"late"}}'; exec sleep 60`)
	seedManifest(t, e, map[string]Tool{
		"srv":  {Source: SourceManual, Version: "1", Install: "true", Probe: "srv"},
		"srv2": {Source: SourceManual, Version: "1", Install: "true", Probe: "srv"},
	})
	for _, name := range []string{"srv", "srv2"} {
		if err := e.store.setToolStatus(name, func(s *ToolStatus) { s.InstalledVersion = "1" }); err != nil {
			t.Fatal(err)
		}
	}
	lspAnswerWait = 7 * time.Second
	job, err := e.queue.Enqueue(JobKindCheckServers, nil)
	if err != nil {
		t.Fatal(err)
	}
	waitJob(t, e, job.ID)
	if e.servers.get("srv").why != "late" || e.servers.get("srv2").of != "" {
		t.Fatalf("verdicts %+v and %+v, want the first server's alone", e.servers.get("srv"), e.servers.get("srv2"))
	}
	waitAsked(t, e, job.ID)
	if got := e.servers.get("srv2").why; got != "late" || asked() != 3 {
		t.Errorf("the second server's verdict = %q after %d questions, want its own words from the next job", got, asked())
	}
}

// A server that can never be asked, before one that says nothing, keeps no job
// coming back.
func TestCheckServers_ComeToAnEnd(t *testing.T) {
	orig := lspAnswerWait
	t.Cleanup(func() { lspAnswerWait = orig })
	lspAnswerWait = 500 * time.Millisecond
	e := serverEngine(t)
	turn := filepath.Join(t.TempDir(), "turn")
	asked := placeServer(t, e, `echo >> '`+turn+`'; [ $(($(wc -l < '`+turn+`') % 2)) = 1 ] && kill -KILL $$; exec sleep 60`)
	seedManifest(t, e, map[string]Tool{
		"srv":  {Source: SourceManual, Version: "1", Install: "true", Probe: "srv"},
		"srv2": {Source: SourceManual, Version: "1", Install: "true", Probe: "srv"},
	})
	for _, name := range []string{"srv", "srv2"} {
		if err := e.store.setToolStatus(name, func(s *ToolStatus) { s.InstalledVersion = "1" }); err != nil {
			t.Fatal(err)
		}
	}
	job, err := e.queue.Enqueue(JobKindCheckServers, nil)
	if err != nil {
		t.Fatal(err)
	}
	waitJob(t, e, job.ID)
	if active, _, _ := e.Jobs(); active != nil || asked() != 2 {
		t.Errorf("after one round: %d questions and the job %+v, want two and none", asked(), active)
	}
}

func TestServerWords_KeepsBothEndsOfALongText(t *testing.T) {
	e := newTestEngine(t, nil)
	var said bothEnds
	for _, part := range []string{"cause of Node\n", strings.Repeat("  at é\n", 20_000), "cause of ", "Python\n"} {
		_, _ = said.Write([]byte(part))
	}
	got := e.serverWords(said.String())
	if !strings.HasPrefix(got, "cause of Node ") || !strings.HasSuffix(got, " cause of Python") || len(got) > lspWordsCap+len(" ... ") || !utf8.ValidString(got) {
		t.Errorf("serverWords = %q (%d bytes), want both ends of the text within the limit", got, len(got))
	}
}

func TestLspCommand_IsAnAppsAlone(t *testing.T) {
	entry := CatalogEntry{Name: "srv", Source: "npm:srv", LspCommand: []string{"srv", "--stdio"}}
	if err := VerifyPublished(&Catalog{Entries: map[string]CatalogEntry{"srv": entry}}); err == nil || !strings.Contains(err.Error(), "lsp_command") {
		t.Errorf("VerifyPublished = %v, want the command refused", err)
	}
	for name, doc := range map[string]string{
		"a path":     `{"entries":{"srv":{"lsp_command":["../sh","-c","x"]}}}`,
		"a NUL byte": `{"entries":{"srv":{"lsp_command":["srv","a\u0000b"]}}}`,
	} {
		c := &Catalog{Entries: map[string]CatalogEntry{"srv": {Name: "srv", Source: "npm:srv"}}}
		if err := ApplyOverlay(c, []byte(doc), nil); err == nil || !strings.Contains(err.Error(), "lsp_command") {
			t.Errorf("%s: ApplyOverlay = %v, want it refused", name, err)
		}
	}
}

// TestCheckServers_ForgetsAToolThatWasRemoved pins that a repaired build under
// the same version is asked anew, and shows nothing of the one before it.
func TestCheckServers_ForgetsAToolThatWasRemoved(t *testing.T) {
	e := newTestEngine(t, &Catalog{Entries: map[string]CatalogEntry{
		"srv": {Name: "srv", Source: SourceManual, Version: "1", Install: "true", LspCommand: []string{"srv"}},
	}})
	for i, script := range []string{`say '{"id":1,"error":{"message":"broken"}}'; exec sleep 60`, `say '{"id":1,"result":{}}'; exec sleep 60`} {
		placeServer(t, e, script)
		job, err := e.Add(t.Context(), &AddRequest{Name: "srv", Source: SourceManual, Version: "1", Install: "true"})
		if err != nil {
			t.Fatal(err)
		}
		waitAsked(t, e, job.ID)
		if got, want := rowOf(t, e).ServerError, []string{"broken", ""}[i]; got != want {
			t.Errorf("server_error of build %d = %q, want %q", i, got, want)
		}
		if job, _, err = e.Remove("srv"); err != nil {
			t.Fatal(err)
		}
		waitAsked(t, e, job.ID)
	}
}
