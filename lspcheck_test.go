package toolbelt

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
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

func TestAskServer(t *testing.T) {
	orig := lspAnswerWait
	t.Cleanup(func() { lspAnswerWait = orig })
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
		"an answer while it is stopped": {script: `trap "say '{\"id\":1,\"error\":{\"message\":\"late\"}}'; exit" TERM; while :; do sleep 0.05; done`, wait: 300 * time.Millisecond},
		"silence":                       {script: `exec sleep 60`, wait: 300 * time.Millisecond},
	} {
		t.Run(name, func(t *testing.T) {
			lspAnswerWait = orig
			if tc.wait != 0 {
				lspAnswerWait = tc.wait
			}
			e := newTestEngine(t, nil)
			placeServer(t, e, tc.script)
			start := time.Now()
			why, answered, err := e.askServer(t.Context(), []string{"srv", "--stdio"})
			if err != nil || why != tc.why || answered != tc.answered {
				t.Errorf("askServer = %q, %v, %v; want %q, %v", why, answered, err, tc.why, tc.answered)
			}
			if took := time.Since(start); took > 20*time.Second {
				t.Errorf("askServer took %s, want it to end with the answer", took)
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
		return waitJob(t, e, job.ID)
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
	waitJob(t, e, job.ID)
	if asked() != 1 {
		t.Errorf("asked %d times although nothing moved, want once", asked())
	}

	two, script := "2", lib("2")
	if job, err = e.Patch("lib", PatchRequest{Version: &two, Install: &script}); err != nil {
		t.Fatal(err)
	}
	final := waitJob(t, e, job.ID)
	if got := row(); final.State != JobDone || !got.Installed || got.ServerError != "needs lib 1" || asked() != 2 {
		t.Errorf("job %s, installed %v, server_error %q after %d questions; want it done, installed and named after two", final.State, got.Installed, got.ServerError, asked())
	}
	if !strings.Contains(strings.Join(final.OutputTail, "\n"), "srv is installed but cannot serve as a language server: needs lib 1") {
		t.Errorf("output = %q, want a warning", final.OutputTail)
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
		waitJob(t, e, job.ID)
		if got, want := rowOf(t, e).ServerError, []string{"broken", ""}[i]; got != want {
			t.Errorf("server_error of build %d = %q, want %q", i, got, want)
		}
		if job, _, err = e.Remove("srv"); err != nil {
			t.Fatal(err)
		}
		waitJob(t, e, job.ID)
	}
}
