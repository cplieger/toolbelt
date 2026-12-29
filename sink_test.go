package toolbelt

import (
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/cplieger/go/core/textsafe"
)

// TestEverySinkCleansControlAndBidi pins that the job-output ring and its
// callback, the job error and the stored and inventory last_error each clean
// upstream text, keeping its printable part.
// httpapi and cmd/toolcatalog pin their own sinks.
func TestEverySinkCleansControlAndBidi(t *testing.T) {
	unsafe := func(s string) bool { return strings.ContainsFunc(s, textsafe.IsUnsafeSingleLine) }

	dir := t.TempDir()
	var outMu sync.Mutex
	var streamed []string
	e, err := New(&Config{
		ConfigDir: dir, ToolsDir: filepath.Join(dir, "tools"),
		OnJobOutput: func(_ string, lines []string) {
			outMu.Lock()
			defer outMu.Unlock()
			streamed = append(streamed, lines...)
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { shutdownForTest(t, e) })

	// The install prints a dirty line and succeeds, and the job then fails on
	// the missing probe, whose name the error quotes uncleaned.
	job, err := e.Add(t.Context(), &AddRequest{
		Name: "broken", Source: SourceManual, Version: "1.0.0", Probe: "PROBE\u202eMARK\x1b[31m",
		Install: `printf 'TAILMARK \342\200\256 \033[31m \302\205 x\n'`,
	})
	if err != nil {
		t.Fatal(err)
	}
	final := waitJob(t, e, job.ID)
	if final.State != JobFailed {
		t.Fatalf("job state = %s, want failed", final.State)
	}
	inv, err := e.Inventory()
	if err != nil {
		t.Fatal(err)
	}
	outMu.Lock()
	callback := strings.Join(streamed, "\n")
	outMu.Unlock()

	sinks := map[string]struct{ text, keep string }{
		"job output ring":      {strings.Join(final.OutputTail, "\n"), "TAILMARK"},
		"job output callback":  {callback, "TAILMARK"},
		"job error":            {final.Error, "PROBE"},
		"stored last_error":    {mustState(t, e.store).Tools["broken"].LastError, "PROBE"},
		"inventory last_error": {inv.Tools[0].LastError, "PROBE"},
	}
	for name, s := range sinks {
		t.Run(name, func(t *testing.T) {
			for line := range strings.SplitSeq(s.text, "\n") {
				if unsafe(line) {
					t.Errorf("%q carries a control or bidi rune", line)
				}
			}
			if !strings.Contains(s.text, s.keep) {
				t.Errorf("%q lost the printable text %q", s.text, s.keep)
			}
		})
	}
}

// TestInventoryCleansAStoredError pins that a last_error read back from the
// state file, which an operator can edit, is cleaned before display.
func TestInventoryCleansAStoredError(t *testing.T) {
	e := newTestEngine(t, nil)
	addManual(t, e, "tool", nil)
	if err := e.store.setToolStatus("tool", func(s *ToolStatus) { s.LastError = "EDITMARK\u202e\x1b[2J" }); err != nil {
		t.Fatal(err)
	}
	inv, err := e.Inventory()
	if err != nil {
		t.Fatal(err)
	}
	got := inv.Tools[0].LastError
	if strings.ContainsFunc(got, textsafe.IsUnsafeSingleLine) || !strings.Contains(got, "EDITMARK") {
		t.Errorf("inventory last_error = %q, want the stored text cleaned", got)
	}
}
