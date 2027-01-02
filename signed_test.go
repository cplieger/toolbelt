package toolbelt

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/cplieger/forgeapi/v3"
	"github.com/cplieger/forgeapi/v3/github/githubtest"
)

// signedTool is a tool at GitHub whose versions are files, and which of them its
// build signed. What a signature says stands in its bundle, since no test can have
// a file that a real build signed.
type signedTool struct {
	files map[string]string
	fake  *githubtest.Fake
	// id is the number of the repository that has the name now.
	id int64
	*Engine
}

func newSignedTool(t *testing.T, files map[string]string) *signedTool {
	t.Helper()
	s := &signedTool{files: files, id: 42}
	prev := checkAttestation
	t.Cleanup(func() { checkAttestation = prev })
	checkAttestation = func(raw []byte, repositoryID int64, digest string) (bool, error) {
		if repositoryID != s.id {
			t.Errorf("asked with repository %d, want %d", repositoryID, s.id)
		}
		switch string(raw) {
		case `{"for":"` + digest + `"}`:
			return true, nil
		case `{"says":"release"}`:
			return false, nil
		}
		return true, errors.New("the signature is for another file")
	}
	client, cat := releaseFixture(t, files)
	s.Engine = newTestEngineClient(t, cat, client, nil)
	s.serve(t, s.id)
	return s
}

// serve lets the repository with this number have the name, without a signature.
func (s *signedTool) serve(t *testing.T, id int64) {
	t.Helper()
	s.id, s.fake = id, githubtest.New(t, forgeapi.ProductGitHubCom)
	s.fake.AddRepo(&githubtest.Repo{Owner: forgeapi.Owner{Login: "o"}, Name: "tool", ID: id, DefaultBranch: "main"})
	s.ask(s.fake.Client(t, ""))
}

// ask lets the engine ask c who built a file.
func (s *signedTool) ask(c *forgeapi.Client) {
	s.inst.forges.github = newForge(forgeapi.FamilyGitHub, &signedReader{ForgeReader: &restForge{client: s.client}, c: c}, nil, slog.Default())
}

// signedReader is an app's own reader that says which client it reads through.
type signedReader struct {
	ForgeReader
	c *forgeapi.Client
}

func (r *signedReader) ForgeClient() *forgeapi.Client { return r.c }

func (s *signedTool) sign(version, bundle string) {
	sum := sha256.Sum256([]byte(s.files[version]))
	digest := hex.EncodeToString(sum[:])
	s.fake.Attestations.Add("o/tool", "sha256:"+digest, "provenance", []byte(strings.ReplaceAll(bundle, "$DIGEST", digest)))
}

const fits = `{"for":"$DIGEST"}`

// TestSigned_WhatAnUpdateTakes pins the rule both apps' owners agreed on, for an
// update of all tools and for one that names the tool.
func TestSigned_WhatAnUpdateTakes(t *testing.T) {
	const one, two = "#!/bin/sh\necho tool 1", "#!/bin/sh\necho tool 2"
	for name, tc := range map[string]struct {
		before, now  string // the bundles of the two versions, "" for none
		all, named   string // the version in use after each
		provenance   string // of the version in use after the named update
		allErr       string
		notReachable bool
	}{
		"both are signed":             {before: fits, now: fits, all: "v2.0.0", named: "v2.0.0", provenance: provenanceAttested},
		"neither is":                  {all: "v2.0.0", named: "v2.0.0"},
		"only the new one is":         {now: fits, all: "v2.0.0", named: "v2.0.0", provenance: provenanceAttested},
		"the new one is not":          {before: fits, all: "v1.0.0", named: "v2.0.0", allErr: "v2.0.0 has no signature of the publisher's own build, and the publisher's own build signed v1.0.0"},
		"it has another file's":       {now: `{"for":"another"}`, all: "v1.0.0", named: "v1.0.0", allErr: "the signature that GitHub holds for v2.0.0 does not fit"},
		"GitHub's word on a release":  {now: `{"says":"release"}`, all: "v2.0.0", named: "v2.0.0"},
		"no answer, and none before":  {notReachable: true, all: "v2.0.0", named: "v2.0.0"},
		"no answer, and signed first": {before: fits, notReachable: true, all: "v1.0.0", named: "v2.0.0", allErr: "GitHub could not be asked who built v2.0.0"},
	} {
		t.Run(name, func(t *testing.T) {
			s := newSignedTool(t, map[string]string{"v1.0.0": one})
			if tc.before != "" {
				s.sign("v1.0.0", tc.before)
			}
			addFixtureTool(t, s.Engine, "tool", "v1.0.0", false)
			s.files["v2.0.0"] = two
			if tc.now != "" {
				s.sign("v2.0.0", tc.now)
			}
			if tc.notReachable {
				s.ask(noClient())
			}
			final := update(t, s.Engine)
			if row := rowOf(t, s.Engine); row.InstalledVersion != tc.all || (final.State == JobFailed) != (tc.allErr != "") || !strings.Contains(final.Error, tc.allErr) || !strings.Contains(row.LastError, tc.allErr) {
				t.Errorf("an update of all = %s %q, installed %s, last_error %q; want %s and %q", final.State, final.Error, row.InstalledVersion, row.LastError, tc.all, tc.allErr)
			}
			final = update(t, s.Engine, "tool")
			if row := rowOf(t, s.Engine); row.InstalledVersion != tc.named || row.Provenance != tc.provenance {
				t.Errorf("an update by name = %s %q, installed %s, provenance %q; want %s, %q", final.State, final.Error, row.InstalledVersion, row.Provenance, tc.named, tc.provenance)
			}
		})
	}
}

// A file from elsewhere is not asked about, and has no signature.
func TestSignedBy_OnlyGitHubsFiles(t *testing.T) {
	s := newSignedTool(t, map[string]string{"v1.0.0": "x"})
	path := filepath.Join(t.TempDir(), "artifact")
	if err := os.WriteFile(path, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	art := downloaded{data: openArtifact(t, path), asset: "x"}
	const address, held = "https://dl.example.com/v1.0.0/x", "v1.0.0 has no signature of the publisher's own build"
	tool := &Tool{Source: "aqua:o/tool", Version: "v1.0.0"}
	if got, err := s.signedBy(t.Context(), "tool", tool, &ToolStatus{}, address, art); got != 0 || err != nil {
		t.Errorf("without a signed version, signedBy = %v, %v; want the file taken", got, err)
	}
	signed := &ToolStatus{Signed: "v0", InstalledVersion: "v0", Source: tool.Source}
	if _, err := s.signedBy(t.Context(), "tool", tool, signed, address, art); err == nil || !strings.Contains(err.Error(), held) {
		t.Errorf("after a signed version, signedBy = %v; want %q", err, held)
	}
	s.named = []string{"tool"}
	if got, err := s.signedBy(t.Context(), "tool", tool, signed, address, art); got != 0 || err != nil {
		t.Errorf("for an update by name, signedBy = %v, %v; want the file taken", got, err)
	}
}

// Whoever takes over a repository's name signs with a repository of another number,
// which is no signature of the publisher that signed before.
func TestSigned_ANameSomebodyElseHasNow(t *testing.T) {
	s := newSignedTool(t, map[string]string{"v1.0.0": "#!/bin/sh\necho tool 1"})
	s.sign("v1.0.0", fits)
	addFixtureTool(t, s.Engine, "tool", "v1.0.0", false)
	s.serve(t, 43)
	s.files["v2.0.0"] = "#!/bin/sh\necho tool 2"
	s.sign("v2.0.0", fits)
	if final := update(t, s.Engine); final.State != JobFailed || !strings.Contains(final.Error, "another repository that has the name now, number 43 at GitHub where it was 42") || rowOf(t, s.Engine).InstalledVersion != "v1.0.0" {
		t.Errorf("an update of all = %s %q, installed %s; want v1.0.0 kept", final.State, final.Error, rowOf(t, s.Engine).InstalledVersion)
	}
	if update(t, s.Engine, "tool"); rowOf(t, s.Engine).InstalledVersion != "v2.0.0" || rowOf(t, s.Engine).Provenance != provenanceAttested {
		t.Errorf("an update by name left %+v, want v2.0.0, signed by its new owner", rowOf(t, s.Engine))
	}
}

// Naming a tool names that one, and not what it needs.
func TestSigned_ADependencyOfANamedTool(t *testing.T) {
	s := newSignedTool(t, map[string]string{"v1.0.0": "#!/bin/sh\necho tool 1"})
	s.sign("v1.0.0", fits)
	addFixtureTool(t, s.Engine, "tool", "v1.0.0", false)
	s.files["v2.0.0"] = "#!/bin/sh\necho tool 2"
	s.ask(noClient())
	update(t, s.Engine) // GitHub does not answer, so the row goes on asking for v2.0.0
	s.serve(t, 42)
	job, err := s.Add(t.Context(), &AddRequest{Name: "other", Source: SourceManual, Version: "1", Install: "true", Probe: "tool", Requires: []string{"tool"}})
	if err != nil {
		t.Fatal(err)
	}
	waitJob(t, s.Engine, job.ID)
	st, err := s.store.State()
	if err != nil {
		t.Fatal(err)
	}
	if got := st.Tools["tool"]; got.InstalledVersion != "v1.0.0" || got.Signed != "v1.0.0" || got.SignedBy != 42 {
		t.Errorf("tool = %+v, want v1.0.0 in use and its signature remembered", got)
	}
}

// A GitHub that does not answer is waited for once in a job, where nothing hangs on
// the answer.
func TestSignedBy_OneSilenceIsEnough(t *testing.T) {
	s := newSignedTool(t, map[string]string{"v1.0.0": "x"})
	path := filepath.Join(t.TempDir(), "artifact")
	if err := os.WriteFile(path, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	art := downloaded{data: openArtifact(t, path), asset: "x"}
	const address = "https://github.com/o/tool/releases/download/v1.0.0/x"
	s.ask(noClient())
	if by, err := s.signedBy(t.Context(), "tool", &Tool{Version: "v1.0.0"}, &ToolStatus{}, address, art); by != 0 || err != nil || !s.noAnswer {
		t.Fatalf("signedBy without an answer = %d, %v; want it to go on and remember", by, err)
	}
	s.serve(t, 42)
	s.sign("v1.0.0", fits)
	if by, err := s.signedBy(t.Context(), "tool", &Tool{Version: "v1.0.0"}, &ToolStatus{}, address, art); by != 0 || err != nil {
		t.Errorf("the next tool of the job = %d, %v; want nobody asked", by, err)
	}
	if by, err := s.signedBy(t.Context(), "tool", &Tool{Version: "v1.0.0"}, &ToolStatus{Signed: "v0", SignedBy: 42}, address, art); by != 42 || err != nil {
		t.Errorf("one that was signed before = %d, %v; want it asked about", by, err)
	}
}

// The version held back stays held for a week, and one line of the log says how to
// take it.
func TestSigned_AHeldVersionIsPassedOver(t *testing.T) {
	s := newSignedTool(t, map[string]string{"v1.0.0": "#!/bin/sh\necho tool 1"})
	logs := captureLogs(s.Engine)
	s.sign("v1.0.0", fits)
	addFixtureTool(t, s.Engine, "tool", "v1.0.0", false)
	s.files["v2.0.0"] = "#!/bin/sh\necho tool 2"
	update(t, s.Engine)
	if !logs.has("WARN", "tools.version.waits_for_person", "tool=tool", "version=v2.0.0", "signed_before=v1.0.0", `POST {prefix}/update {"names":["tool"]}`) {
		t.Error("no line of the log says how to take the version that waits")
	}
	final := update(t, s.Engine)
	if out := strings.Join(final.OutputTail, "\n"); final.State != JobDone || !strings.Contains(out, "v2.0.0") {
		t.Errorf("the next update of all = %s %q, output %q; want it to pass over v2.0.0", final.State, final.Error, out)
	}
	if row := rowOf(t, s.Engine); row.Version != "v1.0.0" || row.Provenance != provenanceAttested || !strings.Contains(row.LastError, "An update of this tool by its name takes it all the same") {
		t.Errorf("row %s, provenance %q, last_error %q; want v1.0.0, still attested, and the way to take v2.0.0", row.Version, row.Provenance, row.LastError)
	}
}

// The engine finds a client for the question whatever the app passed.
func TestForge_Client(t *testing.T) {
	fake := githubtest.New(t, forgeapi.ProductGitHubCom)
	c := fake.Client(t, "")
	for name, tc := range map[string]struct {
		passed ForgeReader
		want   *forgeapi.Client
	}{
		"the client itself":      {c, c},
		"a reader that names it": {&signedReader{c: c}, c},
		"a reader that has none": {&signedReader{}, nil},
		"another reader":         {struct{ ForgeReader }{&restForge{}}, nil},
		"nothing":                {nil, nil},
	} {
		got, err := newForge(forgeapi.FamilyGitHub, tc.passed, nil, slog.Default()).client(t.Context(), tc.passed)
		if err != nil || got == nil || tc.want != nil && got != tc.want || tc.want == nil && got == c {
			t.Errorf("%s: client = %p, %v; want %p or one of the engine's own", name, got, err, tc.want)
		}
	}
}

// The version that stands in for a broken one does not end the rule, and is not
// called signed.
func TestSigned_AKeptVersionInUse(t *testing.T) {
	files := map[string]string{"v1.0.0": "#!/bin/sh\necho tool 1"}
	s := newSignedTool(t, files)
	addFixtureTool(t, s.Engine, "tool", "v1.0.0", false)
	files["v2.0.0"] = "#!/bin/sh\necho tool 2"
	s.sign("v2.0.0", fits)
	update(t, s.Engine)
	path, err := filepath.EvalSymlinks(filepath.Join(s.binDir(), "tool"))
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, nil, 0o755); err != nil {
		t.Fatal(err)
	}
	delete(files, "v2.0.0")
	reconcile(t, s.Engine)
	if row := rowOf(t, s.Engine); row.InstalledVersion != "v1.0.0" || row.Provenance != "" {
		t.Fatalf("row = %s, provenance %q; want v1.0.0 in use and nothing said of it", row.InstalledVersion, row.Provenance)
	}
	files["v3.0.0"] = "#!/bin/sh\necho tool 3"
	if final := update(t, s.Engine); final.State != JobFailed || !strings.Contains(final.Error, "v3.0.0 has no signature of the publisher's own build, and the publisher's own build signed v2.0.0") {
		t.Errorf("an update of all = %s %q, want v3.0.0 held back for v2.0.0's signature", final.State, final.Error)
	}
}
