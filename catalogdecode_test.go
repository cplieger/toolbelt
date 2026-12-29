package toolbelt

import (
	"errors"
	"strings"
	"testing"

	"github.com/cplieger/go/core/jsonx"
)

// zeros is a catalog document whose ignored member holds n array elements,
// so the document counts n+1 elements.
func zeros(n int) []byte {
	return []byte(`{"x":[` + strings.Repeat("0,", n-1) + `0]}`)
}

// TestParseCatalogBounds pins the catalog's decode contract: an unknown
// member decodes, a repeated one is refused by its byte, and the byte and
// element bounds sit at maxCatalogBytes and maxCatalogElements.
func TestParseCatalogBounds(t *testing.T) {
	t.Run("an unknown member decodes", func(t *testing.T) {
		doc := `{"later":{"a":1},"entries":{"jq":{"name":"jq","source":"npm:jq","later":[1]}}}`
		if _, err := parseCatalog([]byte(doc)); err != nil {
			t.Errorf("parseCatalog(%s) = %v, want it decoded", doc, err)
		}
	})
	t.Run("a repeated member is refused by its byte", func(t *testing.T) {
		const doc = `{"entries":{"SECRET-a":{},"SECRET-a":{}}}`
		const want = "duplicate name at byte 26 in entries[*]"
		if _, err := parseCatalog([]byte(doc)); !refusedAs(err, jsonx.DuplicateName) || err.Error() != want {
			t.Errorf("parseCatalog = %v, want %q", err, want)
		}
	})
	t.Run("elements at the bound decode", func(t *testing.T) {
		if _, err := parseCatalog(zeros(maxCatalogElements - 1)); err != nil {
			t.Errorf("parseCatalog of %d elements = %v, want it decoded", maxCatalogElements, err)
		}
	})
	t.Run("one element past the bound is refused", func(t *testing.T) {
		_, err := parseCatalog(zeros(maxCatalogElements))
		if !refusedAs(err, jsonx.TooManyElements) || !strings.HasPrefix(err.Error(), "too many elements, over 1048576 at byte ") {
			t.Errorf("parseCatalog of %d elements = %v, want the element bound", maxCatalogElements+1, err)
		}
	})
	t.Run("a document past jsonx's default size decodes", func(t *testing.T) {
		doc := `{"generated":"` + strings.Repeat("a", 12<<20) + `"}`
		if _, err := parseCatalog([]byte(doc)); err != nil {
			t.Errorf("parseCatalog of %d bytes = %v, want it decoded", len(doc), err)
		}
	})
	t.Run("a document past maxCatalogBytes is refused", func(t *testing.T) {
		doc := `{"generated":"` + strings.Repeat("a", maxCatalogBytes) + `"}`
		_, err := parseCatalog([]byte(doc))
		if !refusedAs(err, jsonx.TooLong) || err.Error() != "too long, over 16777216" {
			t.Errorf("parseCatalog of %d bytes = %v, want the byte bound", len(doc), err)
		}
	})
}

// refusedAs reports whether err is jsonx's refusal of kind.
func refusedAs(err error, kind jsonx.Kind) bool {
	refused, ok := errors.AsType[*jsonx.Error](err)
	return ok && refused.Kind == kind
}
