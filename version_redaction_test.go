package toolbelt

import (
	"strings"
	"testing"
)

// TestRefusedUpstreamVersionIsNeverEchoed pins rule 1 for a version a
// registry reported: a value that fails the source's version grammar is never
// quoted back, because a registry can put a URL with a credential in its
// version field and strconv.Quote leaves printable text intact. The refusal
// reaches the Add error, the install job's error and stored LastError, and
// the update job's output, so each is checked.
func TestRefusedUpstreamVersionIsNeverEchoed(t *testing.T) {
	const marker = "MARKERc4f1"
	const reported = "https://user:" + marker + "@evil.example/a?x=" + marker

	assertClean := func(t *testing.T, where, text string) {
		t.Helper()
		if strings.Contains(text, marker) {
			t.Errorf("%s = %q, must not carry the refused version", where, text)
		}
		if !strings.Contains(text, "release tag") {
			t.Errorf("%s = %q, want it to name the grammar", where, text)
		}
	}

	t.Run("add", func(t *testing.T) {
		client, cat := updateFixture(t, reported, "tool")
		e := newTestEngineClient(t, cat, client, nil)
		_, err := e.Add(t.Context(), &AddRequest{Name: "tool"})
		if err == nil {
			t.Fatal("Add accepted a version outside the release-tag grammar")
		}
		assertClean(t, "Add error", err.Error())
	})

	t.Run("install", func(t *testing.T) {
		client, cat := updateFixture(t, reported, "tool")
		seed := &Manifest{Tools: map[string]Tool{"tool": {Source: "aqua:o/tool"}}}
		e := newTestEngineClient(t, cat, client, seed)
		job, err := e.Install("tool")
		if err != nil {
			t.Fatal(err)
		}
		final := waitJob(t, e, job.ID)
		if final.State != JobFailed {
			t.Fatalf("install job = %s, want failed (tail %v)", final.State, final.OutputTail)
		}
		assertClean(t, "job error", final.Error)
		assertClean(t, "stored error", mustState(t, e.store).Tools["tool"].LastError)
		for _, line := range final.OutputTail {
			if strings.Contains(line, marker) {
				t.Errorf("job output line %q must not carry the refused version", line)
			}
		}
	})

	t.Run("update", func(t *testing.T) {
		client, cat := updateFixture(t, reported, "tool")
		e := newTestEngineClient(t, cat, client, nil)
		addFixtureTool(t, e, "tool", "v1.0.0", false)
		job, err := e.Update()
		if err != nil {
			t.Fatal(err)
		}
		final := waitJob(t, e, job.ID)
		checked := false
		for _, line := range final.OutputTail {
			if strings.Contains(line, "version check failed") {
				assertClean(t, "update output", line)
				checked = true
			} else if strings.Contains(line, marker) {
				t.Errorf("job output line %q must not carry the refused version", line)
			}
		}
		if !checked {
			t.Errorf("update output %v, want the version check failure", final.OutputTail)
		}
	})
}
