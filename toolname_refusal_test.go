package toolbelt

import (
	"context"
	"errors"
	"strings"
	"testing"
)

// scopedToolName is an npm scoped package name written as a tool name, the
// form web-terminal-kiro's tools.json held.
const scopedToolName = "@size-limit/preset-app"

// toolNameRuleText is the public text that ends every tool-name refusal.
const toolNameRuleText = "one path segment of at most 80 letters, digits or '.', '-', '_', '+', '@', and not '.' or '..' (keep an npm scope in the source, as in npm:@scope/name)"

// TestToolNameRefusalsNameTheRemedy pins that every refusal of a tool name
// ends with the grammar and where an npm scope goes, and never quotes the
// refused name, on each path a tool name enters.
func TestToolNameRefusalsNameTheRemedy(t *testing.T) {
	entry := func(fields string) []byte {
		return []byte(`{"entries":{"app":{"name":"app","source":"npm:app"` + fields + `}}}`)
	}
	cases := map[string]struct {
		refuse func(t *testing.T) error
		want   string
	}{
		"Add": {func(t *testing.T) error {
			_, err := newTestEngine(t, nil).Add(context.Background(), &AddRequest{Name: scopedToolName, Source: "npm:" + scopedToolName})
			return err
		}, "invalid tool name: a name must be " + toolNameRuleText},
		"Update": {func(t *testing.T) error {
			_, err := newTestEngine(t, nil).Update(scopedToolName)
			return err
		}, "names[0] is not a valid tool name, which is " + toolNameRuleText},
		"manifest key": {func(*testing.T) error {
			_, err := ParseManifest([]byte(`{"version":2,"tools":{"` + scopedToolName + `":{"source":"npm:` + scopedToolName + `"}}}`))
			return err
		}, "invalid tool name: a key must be " + toolNameRuleText},
		"catalog key": {func(*testing.T) error {
			_, err := parseCatalog([]byte(`{"entries":{"` + scopedToolName + `":{"source":"npm:app"}}}`))
			return err
		}, "entries: key 0 in sorted order is not a valid tool name, which is " + toolNameRuleText},
		"catalog name": {func(*testing.T) error {
			_, err := parseCatalog([]byte(`{"entries":{"app":{"name":"` + scopedToolName + `","source":"npm:app"}}}`))
			return err
		}, "entries.app.name: want " + toolNameRuleText},
		"alias": {func(*testing.T) error {
			_, err := parseCatalog(entry(`,"aliases":["` + scopedToolName + `"]`))
			return err
		}, "entries.app.aliases: aliases[0] is not a valid tool name, which is " + toolNameRuleText},
		"requires": {func(*testing.T) error {
			_, err := parseCatalog(entry(`,"requires":["` + scopedToolName + `"]`))
			return err
		}, "entries.app.requires: requires[0] is not a valid tool name, which is " + toolNameRuleText},
		"overlay key": {func(*testing.T) error {
			return ApplyOverlay(&Catalog{Entries: map[string]CatalogEntry{}}, []byte(`{"entries":{"`+scopedToolName+`":{"name":"app","source":"npm:app"}}}`), nil)
		}, "entries: key 0 in sorted order is not a valid tool name, which is " + toolNameRuleText},
		"required name": {func(*testing.T) error {
			c := &Catalog{Entries: map[string]CatalogEntry{"app": {Name: "app", Source: "npm:app"}}}
			return errors.Join(VerifyCatalog(c, []string{scopedToolName})...)
		}, "require[0] is not a valid tool name, which is " + toolNameRuleText},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			err := tc.refuse(t)
			if err == nil || err.Error() != tc.want {
				t.Fatalf("refusal = %v, want %q", err, tc.want)
			}
			if strings.Contains(err.Error(), "size-limit") {
				t.Errorf("refusal %q quotes the refused name", err)
			}
		})
	}
}

// TestNonToolNameRefusalsKeepTheGrammar pins that a binary name and a backend
// provider, which no npm package names, are refused with the grammar alone.
func TestNonToolNameRefusalsKeepTheGrammar(t *testing.T) {
	_, err := New(&Config{ConfigDir: t.TempDir(), ToolsDir: t.TempDir(), System: []string{"a/b"}})
	if err == nil || strings.Contains(err.Error(), "npm scope") || !strings.HasSuffix(err.Error(), toolNameGrammar) {
		t.Errorf("System refusal = %v, want the grammar alone", err)
	}
	_, err = parseCatalog([]byte(`{"entries":{},"backends":{"npm":"a/b"}}`))
	if err == nil || strings.Contains(err.Error(), "npm scope") || !strings.HasSuffix(err.Error(), toolNameGrammar) {
		t.Errorf("backend provider refusal = %v, want the grammar alone", err)
	}
}
