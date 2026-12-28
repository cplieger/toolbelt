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
	*Engine
}

func newSignedTool(t *testing.T, files map[string]string) *signedTool {
	t.Helper()
	prev := checkAttestation
	t.Cleanup(func() { checkAttestation = prev })
	checkAttestation = func(raw []byte, repositoryID int64, digest string) (bool, error) {
		if repositoryID != 42 {
			t.Errorf("asked with repository %d, want 42", repositoryID)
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
	e := newTestEngineClient(t, cat, client, nil)
	fake := githubtest.New(t, forgeapi.ProductGitHubCom)
	fake.AddRepo(&githubtest.Repo{Owner: forgeapi.Owner{Login: "o"}, Name: "tool", ID: 42, DefaultBranch: "main"})
	s := &signedTool{files: files, fake: fake, Engine: e}
	e.inst.forges.github = newForge(forgeapi.FamilyGitHub, &signedReader{ForgeReader: &restForge{client: client}, c: fake.Client(t, "")}, nil, slog.Default())
	return s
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
		"the new one is not":          {before: fits, all: "v1.0.0", named: "v2.0.0", allErr: "v2.0.0 has no signature of the publisher's own build, as v1.0.0 has"},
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
				reader := &restForge{client: s.client}
				s.inst.forges.github = newForge(forgeapi.FamilyGitHub, &signedReader{ForgeReader: reader, c: unreachable(t)}, nil, slog.Default())
			}
			final := update(t, s.Engine)
			if row := rowOf(t, s.Engine); row.InstalledVersion != tc.all || (final.State == JobFailed) != (tc.allErr != "") || !strings.Contains(final.Error, tc.allErr) || !strings.Contains(row.LastError, tc.allErr) {
				t.Errorf("an update of all = %s %q, installed %s, last_error %q; want %s and %q", final.State, final.Error, row.InstalledVersion, row.LastError, tc.all, tc.allErr)
			}
			if tc.notReachable && tc.before != "" {
				// The row goes on asking for v2.0.0, so naming the tool is an install.
				job, err := s.Install("tool")
				if err != nil {
					t.Fatal(err)
				}
				waitJob(t, s.Engine, job.ID)
			}
			final = update(t, s.Engine, "tool")
			if row := rowOf(t, s.Engine); row.InstalledVersion != tc.named || row.Provenance != tc.provenance {
				t.Errorf("an update by name = %s %q, installed %s, provenance %q; want %s, %q", final.State, final.Error, row.InstalledVersion, row.Provenance, tc.named, tc.provenance)
			}
		})
	}
}

// unreachable is a client whose every request is answered with a fault.
func unreachable(t *testing.T) *forgeapi.Client {
	t.Helper()
	fake := githubtest.New(t, forgeapi.ProductGitHubCom)
	c := fake.Client(t, "")
	c.Close()
	return c
}

// A file from elsewhere is not asked about.
func TestSignedBy_OnlyGitHubsFiles(t *testing.T) {
	s := newSignedTool(t, map[string]string{"v1.0.0": "x"})
	path := filepath.Join(t.TempDir(), "artifact")
	if err := os.WriteFile(path, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	art := downloaded{data: openArtifact(t, path), asset: "x"}
	got, err := s.signedBy(t.Context(), &Tool{Source: "aqua:o/tool", Version: "v1.0.0"}, &ToolStatus{Signed: "v0", InstalledVersion: "v0"}, "https://dl.example.com/v1.0.0/x", art)
	if got || err != nil {
		t.Errorf("signedBy = %v, %v; want nothing asked and nothing held", got, err)
	}
}

// The version held back stays held for a week, and one line of the log says how to
// take it.
func TestSigned_AHeldVersionIsPassedOver(t *testing.T) {
	s := newSignedTool(t, map[string]string{"v1.0.0": "#!/bin/sh\necho tool 1"})
	s.sign("v1.0.0", fits)
	addFixtureTool(t, s.Engine, "tool", "v1.0.0", false)
	s.files["v2.0.0"] = "#!/bin/sh\necho tool 2"
	update(t, s.Engine)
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
		got, err := newForge(forgeapi.FamilyGitHub, tc.passed, nil, slog.Default()).client(t.Context())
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
	if final := update(t, s.Engine); final.State != JobFailed || !strings.Contains(final.Error, "v3.0.0 has no signature of the publisher's own build, as v2.0.0 has") {
		t.Errorf("an update of all = %s %q, want v3.0.0 held back for v2.0.0's signature", final.State, final.Error)
	}
}
