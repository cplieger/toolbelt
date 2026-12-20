package toolbelt

import (
	"maps"
	"strings"
	"testing"
)

var boundaryInputs = map[string]string{
	"url":  "https://h.invalid/" + boundaryMarker,
	"bidi": "a\u202e" + boundaryMarker,
}

// TestUpdateRefusesAnInvalidNameByIndex pins that Update names a refused
// argument by its index and enqueues nothing.
func TestUpdateRefusesAnInvalidNameByIndex(t *testing.T) {
	for name, in := range boundaryInputs {
		t.Run(name, func(t *testing.T) {
			e := newTestEngine(t, nil)
			job, err := e.Update("jq", in)
			if err == nil || job != nil {
				t.Fatalf("Update = %v, %v; want a refusal", job, err)
			}
			if !strings.Contains(err.Error(), "names[1]") || strings.Contains(err.Error(), boundaryMarker) {
				t.Errorf("Update error = %q, want names[1] and no %s", err, boundaryMarker)
			}
			if active := e.queue.Active(); active != nil {
				t.Errorf("a job was enqueued: %+v", active)
			}
		})
	}
}

// TestInvalidStateKeyIsNotEchoed pins that a state key that is not a tool name
// is neither swept nor printed by reconcile, and that the row is kept.
func TestInvalidStateKeyIsNotEchoed(t *testing.T) {
	for name, in := range boundaryInputs {
		t.Run(name, func(t *testing.T) {
			e := newTestEngine(t, nil)
			if err := e.store.MutateState(func(st *State) {
				st.Tools[in] = ToolStatus{InstalledVersion: "1.0", Bins: []string{"x"}}
			}); err != nil {
				t.Fatal(err)
			}
			var out []string
			if err := e.runReconcile(t.Context(), nil, func(s string) { out = append(out, s) }); err != nil {
				t.Fatalf("runReconcile: %v", err)
			}
			text := strings.Join(out, "\n")
			if strings.Contains(text, boundaryMarker) || !strings.Contains(text, "leaving 1 tools-state.json entries alone") {
				t.Errorf("reconcile output = %q, want the count line and no %s", text, boundaryMarker)
			}
			if _, ok := mustState(t, e.store).Tools[in]; !ok {
				t.Error("the invalid state row was dropped")
			}
		})
	}
}

// TestInvalidSystemBinaryIsRefused pins that New refuses a Config.System entry
// that is not a bare binary name, by index.
func TestInvalidSystemBinaryIsRefused(t *testing.T) {
	inputs := map[string]string{"path": "/usr/bin/" + boundaryMarker}
	maps.Copy(inputs, boundaryInputs)
	for name, in := range inputs {
		t.Run(name, func(t *testing.T) {
			_, err := New(&Config{ConfigDir: t.TempDir(), ToolsDir: t.TempDir(), System: []string{"git", in}})
			if err == nil || !strings.Contains(err.Error(), "System[1]") || strings.Contains(err.Error(), boundaryMarker) {
				t.Errorf("New error = %v, want System[1] and no %s", err, boundaryMarker)
			}
		})
	}
}

// TestNpmPackageVersionIsValidatedBeforeDisplay pins that a package.json
// version reaches a probe reason only when it is a valid version.
func TestNpmPackageVersionIsValidatedBeforeDisplay(t *testing.T) {
	for name, in := range boundaryInputs {
		t.Run(name, func(t *testing.T) {
			e := newTestEngine(t, nil)
			writeNpmPackage(t, e, "lib", `{"name":"lib","version":"`+in+`"}`)
			v, _ := e.probeNpmPackage("lib", "1.0.0")
			if v.OK || strings.Contains(v.Reason, boundaryMarker) || !strings.Contains(v.Reason, "an invalid version") {
				t.Errorf("verdict = %+v, want the invalid-version text and no %s", v, boundaryMarker)
			}
		})
	}
}

// TestPackageJSONDecodeErrorIsFixed pins that a package.json the decoder
// refuses is reported by its byte, never by the value it held, and leaves
// the verdict to the bin probe.
func TestPackageJSONDecodeErrorIsFixed(t *testing.T) {
	for doc, want := range map[string]string{
		`["lib"]`: "the package.json of lib does not decode: value does not fit its Go type at byte 1: want object, got array",
		`{"name":"lib","version":"1.0.0",secretish}`: "the package.json of lib does not decode: malformed JSON at byte 33",
	} {
		e := newTestEngine(t, nil)
		writeNpmPackage(t, e, "lib", doc)
		if v, decided := e.probeNpmPackage("lib", "1.0.0"); v.Reason != want || v.OK || decided {
			t.Errorf("package.json %s: verdict = %+v, decided %v, want not OK and undecided with reason %q", doc, v, decided, want)
		}
	}
}

// TestPackageJSONVersionMustBeAString pins that only a JSON string named
// exactly "version" is read as the version: an absent, null or empty one is
// no version and any other type an invalid one, and either leaves the
// verdict to the bin probe.
func TestPackageJSONVersionMustBeAString(t *testing.T) {
	for doc, want := range map[string]string{
		`null`:                               "the package.json of lib carries no version",
		`{"name":"lib"}`:                     "the package.json of lib carries no version",
		`{"name":"lib","version":null}`:      "the package.json of lib carries no version",
		`{"name":"lib","version":""}`:        "the package.json of lib carries no version",
		`{"name":"lib","Version":"1.0.0"}`:   "the package.json of lib carries no version",
		`{"name":"lib","version":1e400}`:     "the package.json of lib carries an invalid version",
		`{"name":"lib","version":true}`:      "the package.json of lib carries an invalid version",
		`{"name":"lib","version":["1.0.0"]}`: "the package.json of lib carries an invalid version",
	} {
		e := newTestEngine(t, nil)
		writeNpmPackage(t, e, "lib", doc)
		if v, decided := e.probeNpmPackage("lib", "1.0.0"); v.Reason != want || v.OK || decided {
			t.Errorf("package.json %s: verdict = %+v, decided %v, want not OK and undecided with reason %q", doc, v, decided, want)
		}
	}
}
