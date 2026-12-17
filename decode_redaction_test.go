package toolbelt

import (
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/cplieger/go/jsonx/v2"
)

// TestManifestDecodeErrorsOmitTheValue keeps a value or a key from the
// operator's tools.json out of ParseManifest's error: the error names the
// class, the byte, the field path with a key as [*] and the JSON kinds, or
// the wanted schema version.
func TestManifestDecodeErrorsOmitTheValue(t *testing.T) {
	const marker = "4242424242"
	for name, tc := range map[string]struct{ doc, want string }{
		"schema version": {`{"version":` + marker + `}`, "unsupported manifest schema version, want 2"},
		"overflowing version": {
			`{"version":9` + marker + marker + marker + `}`,
			"parse: value does not fit its Go type at byte 42 in version",
		},
		"wrong type under a key": {
			fmt.Sprintf(`{"version":%d,"tools":{"k%s":{"disabled":"%s"}}}`, ManifestVersion, marker, marker),
			"parse: value does not fit its Go type at byte 60 in tools[*].disabled: want boolean, got string",
		},
		"dotted key": {
			fmt.Sprintf(`{"version":%d,"tools":{"a.%s.b":{"requires":"%s"}}}`, ManifestVersion, marker, marker),
			"parse: value does not fit its Go type at byte 63 in tools[*].requires: want array, got string",
		},
		"wrong type in a list": {
			fmt.Sprintf(`{"version":%d,"tools":{"k%s":{"requires":["a",%s]}}}`, ManifestVersion, marker, marker),
			"parse: value does not fit its Go type at byte 63 in tools[*].requires[1]: want string, got number",
		},
		"syntax": {`{"version":2,"tools":{"` + marker + `" x}}`, "parse: malformed JSON at byte 34"},
		"invalid UTF-8": {
			fmt.Sprintf(`{"version":%d,"tools":{"t":{"version":"%s`+"\xff"+`"}}}`, ManifestVersion, marker),
			"parse: invalid Unicode text in a string at byte 37",
		},
		"lone surrogate": {
			fmt.Sprintf(`{"version":%d,"tools":{"t":{"version":"%s\ud800"}}}`, ManifestVersion, marker),
			"parse: invalid Unicode text in a string at byte 37",
		},
		"repeated tool": {
			fmt.Sprintf(`{"version":%d,"tools":{"k%s":{},"k%s":{}}}`, ManifestVersion, marker, marker),
			"parse: duplicate object key at byte 39",
		},
		"repeated member in another case": {
			fmt.Sprintf(`{"version":%d,"Version":%s}`, ManifestVersion, marker),
			"parse: duplicate object key at byte 13",
		},
		"nesting past the bound": {
			fmt.Sprintf(`{"version":%d,"tools":{"t":{"requires":%s"%s"%s}}}`, ManifestVersion, strings.Repeat("[", 62), marker, strings.Repeat("]", 62)),
			// The 65th opener is the 62nd "[", whose following byte is 38+62.
			"parse: nesting depth over 64 at byte 100",
		},
		"trailing data": {fmt.Sprintf(`{"version":%d} {"k":"%s"}`, ManifestVersion, marker), "parse: trailing data after top-level value at byte 14"},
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

// TestStateDecodeErrorOmitsTheValue keeps a tools-state.json value out of
// the error a refused state file returns.
func TestStateDecodeErrorOmitsTheValue(t *testing.T) {
	const marker = "MARKER-ts"
	for name, tc := range map[string]struct{ doc, want string }{
		"timestamp":      {`{"tools":{"jq":{"installed_at":"` + marker + `"}}}`, "a timestamp is not RFC 3339 in tools[*].updated_at or tools[*].installed_at"},
		"timestamp type": {`{"tools":{"` + marker + `":{"updated_at":false}}}`, "value does not fit its Go type at byte 41 in tools[*].updated_at"},
		"wrong type":     {`{"tools":{"` + marker + `":{"bins":"` + marker + `"}}}`, "value does not fit its Go type at byte 41 in tools[*].bins: want array, got string"},
		"repeated tool":  {`{"tools":{"` + marker + `":{},"` + marker + `":{}}}`, "duplicate object key at byte 25"},
		"unknown member": {`{"tools":{},"` + marker + `":1}`, "object member names no struct field at byte 12"},
		"trailing data":  {`{"tools":{}} {"` + marker + `":1}`, "trailing data after top-level value at byte 13"},
	} {
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			if err := os.WriteFile(filepath.Join(dir, "tools-state.json"), []byte(tc.doc), 0o600); err != nil {
				t.Fatal(err)
			}
			_, err := newStore(dir, nil, slog.Default()).State()
			if !errors.Is(err, ErrStateUnreadable) || strings.Contains(err.Error(), marker) || !strings.Contains(err.Error(), tc.want) {
				t.Errorf("State() error = %v, want ErrStateUnreadable with %q and no part of the file's values", err, tc.want)
			}
		})
	}
}

// TestCatalogDecodeErrorNamesNoKey keeps an entry key, which an overlay can
// use for a private tool, and its control bytes out of a catalog's or an
// overlay's decode error, which names the path with the key as [*].
func TestCatalogDecodeErrorNamesNoKey(t *testing.T) {
	doc := []byte(`{"entries":{"SECRET-a\u001b[31m":7}}`)
	for name, decode := range map[string]func([]byte) error{
		"catalog": func(b []byte) error { _, err := parseCatalog(b); return err },
		"overlay": func(b []byte) error { _, err := decodeOverlay(b); return err },
	} {
		t.Run(name, func(t *testing.T) {
			err := decode(doc)
			if err == nil || strings.ContainsAny(err.Error(), "\x1b\n") || strings.Contains(err.Error(), "SECRET") ||
				!strings.Contains(err.Error(), "in entries[*]: want object, got number") {
				t.Errorf("decode error = %v, want the path with the key as [*] and no byte of the key", err)
			}
		})
	}
}

// TestOverlayRefusesARepeatedNameOrInvalidText pins that an overlay with one
// tool twice, or with text that is not Unicode, is refused rather than
// decoded with one row lost or the text replaced.
func TestOverlayRefusesARepeatedNameOrInvalidText(t *testing.T) {
	for name, tc := range map[string]struct {
		doc    string
		target error
	}{
		"repeated tool":  {`{"entries":{"SECRET-a":{"description":"one"},"SECRET-a":{"description":"two"}}}`, jsonx.ErrDuplicateKey},
		"invalid UTF-8":  {`{"entries":{"tool-a":{"description":"` + "\xff" + `"}}}`, jsonx.ErrInvalidUTF8},
		"lone surrogate": {`{"entries":{"tool-a":{"description":"\ud800"}}}`, jsonx.ErrInvalidUTF8},
	} {
		t.Run(name, func(t *testing.T) {
			if _, err := decodeOverlay([]byte(tc.doc)); !errors.Is(err, tc.target) || strings.Contains(err.Error(), "SECRET") {
				t.Errorf("decodeOverlay = %v, want %v naming no key", err, tc.target)
			}
		})
	}
}

// TestOverlayRepeatedNameNamesItsByte pins that the refusal points at the
// opening quote of the second "SECRET-a" instead of quoting it.
func TestOverlayRepeatedNameNamesItsByte(t *testing.T) {
	const doc = `{"entries":{"SECRET-a":{"description":"one"},"SECRET-a":{"description":"two"}}}`
	const want = "duplicate object key at byte 45"
	if _, err := decodeOverlay([]byte(doc)); err == nil || err.Error() != want {
		t.Errorf("decodeOverlay = %v, want %q", err, want)
	}
}

// TestWriteManifestRefusesAnUnknownMemberByName keeps the name of a member
// Manifest does not define out of the strict parse's refusal, which names
// the byte where the member's name starts instead.
func TestWriteManifestRefusesAnUnknownMemberByName(t *testing.T) {
	const marker = "SECRETFIELD4242"
	for name, tc := range map[string]struct{ doc, want string }{
		"at the top": {fmt.Sprintf(`{"version":%d,"tools":{},"%s":1}`, ManifestVersion, marker), "parse: object member names no struct field at byte 24"},
		"in a row":   {fmt.Sprintf(`{"version":%d,"tools":{"t":{"source":"manual","%s":1}}}`, ManifestVersion, marker), "parse: object member names no struct field at byte 45"},
	} {
		t.Run(name, func(t *testing.T) {
			err := WriteManifest(t.TempDir(), []byte(tc.doc))
			if !errors.Is(err, ErrManifestInvalid) || err.Error() != tc.want {
				t.Errorf("WriteManifest = %v, want ErrManifestInvalid with %q", err, tc.want)
			}
		})
	}
}

// TestPublicDecodeBoundariesNameNoKey drives a refused document through the
// exported entry points an app calls, WriteManifest, ReplaceManifest and
// ApplyOverlay, and pins that the error carries no byte of a key.
func TestPublicDecodeBoundariesNameNoKey(t *testing.T) {
	const marker = "SECRETKEY4242"
	repeated := fmt.Sprintf(`{"version":%d,"tools":{"%s":{},"%s":{}}}`, ManifestVersion, marker, marker)
	// The member is spelled Disabled: the path names the declared field.
	wrongType := fmt.Sprintf(`{"version":%d,"tools":{"%s":{"Disabled":1}}}`, ManifestVersion, marker)
	for name, tc := range map[string]struct{ doc, want string }{
		"repeated tool": {repeated, "parse: duplicate object key at byte 41"},
		"wrong type":    {wrongType, "parse: value does not fit its Go type at byte 51 in tools[*].disabled: want boolean, got number"},
	} {
		t.Run("WriteManifest "+name, func(t *testing.T) {
			if err := WriteManifest(t.TempDir(), []byte(tc.doc)); !errors.Is(err, ErrManifestInvalid) || err.Error() != tc.want {
				t.Errorf("WriteManifest = %v, want ErrManifestInvalid with %q", err, tc.want)
			}
		})
		t.Run("ReplaceManifest "+name, func(t *testing.T) {
			e := newTestEngine(t, nil)
			if err := e.ReplaceManifest([]byte(tc.doc), nil); !errors.Is(err, ErrManifestInvalid) || err.Error() != tc.want {
				t.Errorf("ReplaceManifest = %v, want ErrManifestInvalid with %q", err, tc.want)
			}
		})
	}
	t.Run("ApplyOverlay wrong type", func(t *testing.T) {
		c := &Catalog{Entries: map[string]CatalogEntry{}}
		err := ApplyOverlay(c, []byte(`{"entries":{"`+marker+`":{"featured":"yes"}}}`), nil)
		if err == nil || strings.Contains(err.Error(), marker) || !strings.Contains(err.Error(), "in entries[*].featured: want boolean, got string") {
			t.Errorf("ApplyOverlay = %v, want the path with the key as [*]", err)
		}
	})
}
