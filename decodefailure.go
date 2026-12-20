package toolbelt

import (
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"slices"
	"strings"
	"time"

	"github.com/cplieger/go/jsonx/v2"
	"github.com/cplieger/go/textsafe"
	"github.com/cplieger/toolbelt/v3/internal/weburl"
)

// jsonDecodeError renders a failure to decode an operator's JSON file into a
// value of root's type as the field path and the expected type, or the byte
// offset, keeping the decoder's error for errors.Is and errors.As.
// The decoder's own text quotes the input (a number literal, a map key, a
// timestamp), and a value in an operator's file can be a secret.
func jsonDecodeError(root reflect.Type, err error) error {
	msg := "does not decode"
	if errors.Is(err, jsonx.ErrDuplicateKey) {
		msg = repeatedMember(err)
	} else if jsonxRefusal(err) {
		// These texts carry an offset and no document bytes.
		msg = strings.TrimPrefix(err.Error(), "jsonx: ")
	} else if se, ok := errors.AsType[*json.SyntaxError](err); ok {
		msg = fmt.Sprintf("not valid JSON at offset %d", se.Offset)
	} else if te, ok := errors.AsType[*json.UnmarshalTypeError](err); ok {
		want := jsonKind(te.Type)
		if path, ok := jsonFieldPath(root, strings.Split(te.Field, ".")); ok && te.Field != "" {
			msg = fmt.Sprintf("field %s: want %s", strings.Join(path, "."), want)
		} else {
			msg = fmt.Sprintf("value at offset %d: want %s", te.Offset, want)
		}
	} else if _, ok := errors.AsType[*time.ParseError](err); ok {
		msg = "a timestamp is not RFC 3339"
		if paths := jsonTimeFields(reflect.TypeFor[time.Time](), root, nil); len(paths) > 0 {
			msg = fmt.Sprintf("field %s: want %s", strings.Join(paths, " or "), jsonKind(reflect.TypeFor[time.Time]()))
		}
	}
	return weburl.Fixed(msg, err)
}

// repeatedMember renders a jsonx duplicate-key refusal by the byte where the
// repeated name starts: jsonx's own text quotes the key, which has not been
// validated.
func repeatedMember(err error) string {
	msg := "a member name is repeated in one object"
	if oe, ok := errors.AsType[*jsonx.OffsetError](err); ok {
		msg += fmt.Sprintf(": the repeated name starts at byte %d", oe.Offset)
	}
	return msg
}

// jsonxRefusal reports a jsonx.Unmarshal refusal whose text names no part
// of the document.
func jsonxRefusal(err error) bool {
	for _, sentinel := range []error{jsonx.ErrMalformed, jsonx.ErrInvalidUTF8, jsonx.ErrTrailingData, jsonx.ErrLimit, jsonx.ErrUnknownField} {
		if errors.Is(err, sentinel) {
			return true
		}
	}
	return false
}

// sanitizedError renders err's text through textsafe, keeping err for
// errors.Is and errors.As. It is for decoder text over published content
// such as a catalog, which is not secret but can carry control bytes.
func sanitizedError(err error) error {
	return weburl.Fixed(textsafe.SanitizeSingleLine(err.Error()), err)
}

// jsonFieldPath maps the decoder's dotted field path onto root's struct
// fields, replacing each map key with "*": a key has not been validated when
// the decode fails. A key may itself hold dots, so a map consumes as many
// segments as leave a path the element type resolves. ok is false when no
// split resolves.
func jsonFieldPath(t reflect.Type, segs []string) ([]string, bool) {
	for t.Kind() == reflect.Pointer || t.Kind() == reflect.Slice || t.Kind() == reflect.Array {
		t = t.Elem()
	}
	if len(segs) == 0 {
		return nil, true
	}
	switch t.Kind() {
	case reflect.Struct:
		return jsonStructFieldPath(t, segs)
	case reflect.Map:
		for i := 1; i <= len(segs); i++ {
			if rest, ok := jsonFieldPath(t.Elem(), segs[i:]); ok {
				return append([]string{"*"}, rest...), true
			}
		}
	default:
	}
	return nil, false
}

// jsonStructFieldPath resolves segs[0] to a field of struct type t by its JSON
// name, then the rest of the path below it.
func jsonStructFieldPath(t reflect.Type, segs []string) ([]string, bool) {
	for f := range t.Fields() {
		name, _, _ := strings.Cut(f.Tag.Get("json"), ",")
		if name == "" {
			name = f.Name
		}
		if f.IsExported() && name == segs[0] {
			rest, ok := jsonFieldPath(f.Type, segs[1:])
			return append([]string{name}, rest...), ok
		}
	}
	return nil, false
}

// jsonTimeFields lists the JSON paths of t's fields of type want, a map key
// as "*". time.Time's decoder reports a malformed string without the field,
// so the message names every candidate this way.
func jsonTimeFields(want, t reflect.Type, prefix []string) []string {
	for t.Kind() == reflect.Pointer || t.Kind() == reflect.Slice || t.Kind() == reflect.Array {
		t = t.Elem()
	}
	switch {
	case t == want:
		return []string{strings.Join(prefix, ".")}
	case t.Kind() == reflect.Map:
		return jsonTimeFields(want, t.Elem(), append(slices.Clone(prefix), "*"))
	case t.Kind() == reflect.Struct:
		var out []string
		for f := range t.Fields() {
			name, _, _ := strings.Cut(f.Tag.Get("json"), ",")
			if name == "" {
				name = f.Name
			}
			if f.IsExported() && name != "-" {
				out = append(out, jsonTimeFields(want, f.Type, append(slices.Clone(prefix), name))...)
			}
		}
		return out
	default:
		return nil
	}
}

// jsonKind names the JSON value a Go type decodes from.
func jsonKind(t reflect.Type) string {
	if t == reflect.TypeFor[time.Time]() {
		return "an RFC 3339 timestamp string"
	}
	switch t.Kind() {
	case reflect.String:
		return "a string"
	case reflect.Bool:
		return "true or false"
	case reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64:
		return "an integer"
	case reflect.Uint, reflect.Uint8, reflect.Uint16, reflect.Uint32, reflect.Uint64, reflect.Uintptr:
		return "a non-negative integer"
	case reflect.Float32, reflect.Float64:
		return "a number"
	case reflect.Map, reflect.Struct:
		return "an object"
	case reflect.Slice, reflect.Array:
		return "an array"
	default:
		return "another type"
	}
}
