// Package storefault marks a failure of the engine's own files (tools.json and
// the state file), so the HTTP projection answers it as a server fault and
// keeps its text, which names host paths, off the wire.
package storefault

import "errors"

// Error is a store failure; its text and chain are Err's.
type Error struct{ Err error }

func (e *Error) Error() string { return e.Err.Error() }
func (e *Error) Unwrap() error { return e.Err }

// Wrap marks err as a store failure; nil stays nil.
func Wrap(err error) error {
	if err == nil {
		return nil
	}
	return &Error{Err: err}
}

// Is reports whether err's chain holds a store failure.
func Is(err error) bool {
	_, ok := errors.AsType[*Error](err)
	return ok
}
