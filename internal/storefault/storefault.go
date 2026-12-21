// Package storefault marks a failure of the engine's own files (tools.json and
// the state file), so the HTTP projection answers it as a server fault and
// keeps its text off the wire.
package storefault

import "github.com/cplieger/toolbelt/v3/internal/verdict"

// storeError is a store failure; its text and chain are Err's.
type storeError struct{ Err error }

func (e *storeError) Error() string { return e.Err.Error() }
func (e *storeError) Unwrap() error { return e.Err }

// Wrap marks err as a store failure; nil stays nil.
func Wrap(err error) error {
	if err == nil {
		return nil
	}
	return &storeError{Err: err}
}

// Is reports whether err's chain holds a store failure, never reading under
// an engine verdict.
func Is(err error) bool {
	_, ok := verdict.AsType[*storeError](err)
	return ok
}
