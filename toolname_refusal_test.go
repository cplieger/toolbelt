package toolbelt

import (
	"errors"
	"testing"
)

const (
	scopedToolName      = "@size-limit/preset-app"
	toolNameGrammarText = "one path segment of 1 to 80 ASCII letters, digits or '.', '-', '_', '+', '@', and not '.' or '..'"
	toolNameHintText    = " (keep an npm scope in the source, as in npm:@scope/name)"
	toolRefHintText     = " (name the tool by its key, not by its npm package)"
)

// TestToolNameRefusalTexts pins the public text of each tool name refusal.
func TestToolNameRefusalTexts(t *testing.T) {
	entry := func(fields string) []byte {
		return []byte(`{"entries":{"app":{"name":"app","source":"npm:app"` + fields + `}}}`)
	}
	parse := func(doc []byte) func(*testing.T) error {
		return func(*testing.T) error {
			_, err := parseCatalog(doc)
			return err
		}
	}
	cases := map[string]struct {
		refuse func(t *testing.T) error
		want   string
	}{
		"Add": {func(t *testing.T) error {
			_, err := newTestEngine(t, nil).Add(t.Context(), &AddRequest{Name: scopedToolName, Source: "npm:" + scopedToolName, Disabled: true})
			return err
		}, "invalid tool name: a name must be " + toolNameGrammarText + toolNameHintText},
		"manifest key": {func(*testing.T) error {
			_, err := ParseManifest([]byte(`{"version":2,"tools":{"` + scopedToolName + `":{"source":"npm:` + scopedToolName + `"}}}`))
			return err
		}, "invalid tool name: a key must be " + toolNameGrammarText + toolNameHintText},
		"catalog key": {
			parse([]byte(`{"entries":{"` + scopedToolName + `":{"source":"npm:app"}}}`)),
			"entries: key 0 in sorted order is not a valid tool name, which is " + toolNameGrammarText + toolNameHintText,
		},
		"catalog name": {
			parse([]byte(`{"entries":{"app":{"name":"` + scopedToolName + `","source":"npm:app"}}}`)),
			"entries.app.name: want " + toolNameGrammarText + toolNameHintText,
		},
		"unavailable key": {
			parse([]byte(`{"entries":{},"unavailable":{"` + scopedToolName + `":{"reason":"core:app"}}}`)),
			"unavailable: key 0 in sorted order is not a valid tool name, which is " + toolNameGrammarText,
		},
		"unavailable name": {
			parse([]byte(`{"entries":{},"unavailable":{"app":{"name":"` + scopedToolName + `","reason":"core:app"}}}`)),
			"unavailable.app.name: want " + toolNameGrammarText,
		},
		"display patch key": {func(*testing.T) error {
			return ApplyOverlay(&Catalog{Entries: map[string]CatalogEntry{}}, []byte(`{"entries":{"`+scopedToolName+`":{"description":"d"}}}`), nil)
		}, "entries: key 0 in sorted order is not a valid tool name, which is " + toolNameGrammarText},
		"overlay key": {func(*testing.T) error {
			return ApplyOverlay(&Catalog{Entries: map[string]CatalogEntry{}}, []byte(`{"entries":{"`+scopedToolName+`":{"name":"app","source":"npm:app"}}}`), nil)
		}, "entries: key 0 in sorted order is not a valid tool name, which is " + toolNameGrammarText + toolNameHintText},
		"Update": {func(t *testing.T) error {
			_, err := newTestEngine(t, nil).Update(scopedToolName)
			return err
		}, "names[0] is not a valid tool name, which is " + toolNameGrammarText + toolRefHintText},
		"requires": {
			parse(entry(`,"requires":["` + scopedToolName + `"]`)),
			"entries.app.requires: requires[0] is not a valid tool name, which is " + toolNameGrammarText + toolRefHintText,
		},
		"backend provider": {
			parse([]byte(`{"entries":{},"backends":{"npm":"` + scopedToolName + `"}}`)),
			"backends.npm: the provider must be a tool name, which is " + toolNameGrammarText + toolRefHintText,
		},
		"required name": {func(*testing.T) error {
			c := &Catalog{Entries: map[string]CatalogEntry{"app": {Name: "app", Source: "npm:app"}}}
			return errors.Join(VerifyCatalog(c, []string{scopedToolName})...)
		}, "require[0] is not a valid tool name, which is " + toolNameGrammarText + toolRefHintText},
		"alias": {
			parse(entry(`,"aliases":["` + scopedToolName + `"]`)),
			"entries.app.aliases: aliases[0] is not a valid tool name, which is " + toolNameGrammarText,
		},
		"System": {func(t *testing.T) error {
			_, err := New(&Config{ConfigDir: t.TempDir(), ToolsDir: t.TempDir(), System: []string{scopedToolName}})
			return err
		}, "toolbelt: invalid config: System[0] is not a binary name, which is " + toolNameGrammarText},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			if err := tc.refuse(t); err == nil || err.Error() != tc.want {
				t.Errorf("refusal = %v, want %q", err, tc.want)
			}
		})
	}
}
