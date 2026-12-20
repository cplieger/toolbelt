package toolbelt

import (
	"errors"
	"reflect"
	"strings"
	"time"

	"github.com/cplieger/go/jsonx/v2"
	"github.com/cplieger/toolbelt/v3/internal/weburl"
)

// jsonDecodeError renders a failure to decode JSON into a value of root's
// type without a byte of the document, keeping the decoder's error for
// errors.Is and errors.As. A value in an operator's file can be a secret,
// and a map key, such as a tool name, has not been validated when the decode
// fails, so the text is jsonx.Fault's: the class, the byte offset and the
// field path through root's type, a map key as [*]. Pass the type the
// document was decoded into, since Fault places a path only under it.
func jsonDecodeError(root reflect.Type, err error) error {
	return weburl.Fixed(decodeFailureText(root, err), err)
}

// decodeFailureText is jsonDecodeError's message. A bound jsonx enforces
// keeps its own text, which names the bound and the byte and, as its doc
// says, never the document. encoding/json returns a timestamp that does not
// parse as a bare *time.ParseError, with no field and no offset, so Fault
// cannot place it: the text names every timestamp field of root instead.
func decodeFailureText(root reflect.Type, err error) string {
	if le, ok := errors.AsType[*jsonx.LimitError](err); ok {
		return strings.TrimPrefix(le.Error(), "jsonx: ")
	}
	if f, ok := jsonx.Fault(err, root); ok {
		return strings.TrimPrefix(f.Error(), "jsonx: ")
	}
	if _, ok := errors.AsType[*time.ParseError](err); ok {
		msg := "a timestamp is not RFC 3339"
		if paths := jsonTimeFields(root, ""); len(paths) > 0 {
			msg += " in " + strings.Join(paths, " or ")
		}
		return msg
	}
	return "does not decode"
}

// jsonTimeFields lists the paths of t's time.Time fields in jsonx.Fault's
// grammar: a member by its JSON name, dot-joined, and a map element as [*].
// It does not walk into a slice or an array, whose element index the error
// does not give; no decoded type holds a timestamp there.
func jsonTimeFields(t reflect.Type, prefix string) []string {
	for t.Kind() == reflect.Pointer {
		t = t.Elem()
	}
	switch {
	case t == reflect.TypeFor[time.Time]():
		return []string{prefix}
	case t.Kind() == reflect.Map:
		return jsonTimeFields(t.Elem(), prefix+"[*]")
	case t.Kind() == reflect.Struct:
		return jsonTimeStructFields(t, prefix)
	default:
		return nil
	}
}

func jsonTimeStructFields(t reflect.Type, prefix string) []string {
	var out []string
	for f := range t.Fields() {
		name, _, _ := strings.Cut(f.Tag.Get("json"), ",")
		if name == "" {
			name = f.Name
		}
		if !f.IsExported() || name == "-" {
			continue
		}
		if prefix != "" {
			name = prefix + "." + name
		}
		out = append(out, jsonTimeFields(f.Type, name)...)
	}
	return out
}
