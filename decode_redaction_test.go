package toolbelt

import (
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// TestManifestDecodeErrorsOmitTheValue keeps a value from the operator's
// tools.json out of ParseManifest's error: the error names the field and the
// expected type, the offset or the wanted schema version.
func TestManifestDecodeErrorsOmitTheValue(t *testing.T) {
	const marker = "4242424242"
	for name, tc := range map[string]struct{ doc, want string }{
		"schema version": {`{"version":` + marker + `}`, "unsupported manifest schema version, want 2"},
		"overflowing version": {
			`{"version":9` + marker + marker + marker + `}`,
			"parse: field version: want an integer",
		},
		"wrong type under a key": {
			fmt.Sprintf(`{"version":%d,"tools":{"k%s":{"disabled":"%s"}}}`, ManifestVersion, marker, marker),
			"parse: field tools.*.disabled: want true or false",
		},
		"dotted key": {
			fmt.Sprintf(`{"version":%d,"tools":{"a.%s.b":{"requires":"%s"}}}`, ManifestVersion, marker, marker),
			"parse: field tools.*.requires: want an array",
		},
		"syntax": {`{"version":2,"tools":{"` + marker + `" x}}`, "parse: not valid JSON at offset 36"},
	} {
		t.Run(name, func(t *testing.T) {
			_, err := ParseManifest([]byte(tc.doc))
			if !errors.Is(err, ErrManifestInvalid) {
				t.Errorf("ParseManifest = %v, want ErrManifestInvalid", err)
			}
			if err == nil || err.Error() != tc.want {
				t.Errorf("ParseManifest(%s) = %v, want %q", tc.doc, err, tc.want)
			}
		})
	}
}

// TestStateDecodeWarningOmitsTheValue keeps a tools-state.json value out of
// the warning the store logs when it resets an unreadable state file.
func TestStateDecodeWarningOmitsTheValue(t *testing.T) {
	const marker = "MARKER-ts"
	for name, tc := range map[string]struct{ doc, want string }{
		"timestamp":      {`{"tools":{"jq":{"installed_at":"` + marker + `"}}}`, "field tools.*.updated_at or tools.*.installed_at: want an RFC 3339 timestamp string"},
		"timestamp type": {`{"tools":{"` + marker + `":{"updated_at":false}}}`, "field tools.*.updated_at: want an RFC 3339 timestamp string"},
		"wrong type":     {`{"tools":{"` + marker + `":{"bins":"` + marker + `"}}}`, "field tools.*.bins: want an array"},
	} {
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			if err := os.WriteFile(filepath.Join(dir, "tools-state.json"), []byte(tc.doc), 0o600); err != nil {
				t.Fatal(err)
			}
			logs := &lockedBuffer{}
			st := newStore(dir, nil, slog.New(slog.NewJSONHandler(logs, nil)))
			if got := st.State(); len(got.Tools) != 0 {
				t.Errorf("State() = %+v, want the reset empty state", got)
			}
			out := logs.String()
			if strings.Contains(out, marker) || !strings.Contains(out, tc.want) {
				t.Errorf("log = %s, want %q and no part of the file's values", out, tc.want)
			}
		})
	}
}

// TestCatalogDecodeErrorIsSanitized passes a catalog decoder's text, which
// quotes the published document, through textsafe.
func TestCatalogDecodeErrorIsSanitized(t *testing.T) {
	doc := []byte(`{"entries":{"a\u001b[31m":7}}`)
	for name, decode := range map[string]func([]byte) error{
		"catalog": func(b []byte) error { _, err := parseCatalog(b); return err },
		"overlay": func(b []byte) error { _, err := decodeOverlay(b); return err },
	} {
		t.Run(name, func(t *testing.T) {
			err := decode(doc)
			if err == nil || strings.ContainsAny(err.Error(), "\x1b\n") || !strings.Contains(err.Error(), "entries") {
				t.Errorf("decode error = %q, want the decoder's text with no control byte", err)
			}
		})
	}
}
