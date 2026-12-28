package toolbelt

import (
	"encoding/json/jsontext"
	"errors"
)

// errNotObject is a JSON value where the engine reads an object.
var errNotObject = errors.New("not a JSON object")

// eachMember reads the object dec stands before, calling member for each name
// with dec standing before its value, which member must read or skip. It lets a
// document of many MiB be read for the little that is kept of it.
func eachMember(dec *jsontext.Decoder, member func(name string) error) error {
	if dec.PeekKind() != '{' {
		if _, err := dec.ReadToken(); err != nil {
			return err
		}
		return errNotObject
	}
	if _, err := dec.ReadToken(); err != nil {
		return err
	}
	for dec.PeekKind() != '}' {
		name, err := dec.ReadToken()
		if err != nil {
			return err
		}
		if err := member(name.String()); err != nil {
			return err
		}
	}
	_, err := dec.ReadToken()
	return err
}
