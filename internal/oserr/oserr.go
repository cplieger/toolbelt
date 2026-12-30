// Package oserr reduces a failure on a file before the module wraps it in an
// error it returns, so neither its text nor errors.As reaches a path.
package oserr

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"syscall"

	"github.com/cplieger/go/core/filesafe"
)

// Reduce returns err, as the call that failed returned it, with no way to a
// path; an err holding no path error and no filesafe refusal of a name comes
// back unchanged, nil included. The result renders the first such refusal's
// own text, else filesafe.ReduceOSError's reason for the first path error,
// matches with errors.Is whatever err matched, and unwraps to the errno of
// the failure it renders alone.
func Reduce(err error) error {
	var shown error
	if refusal, ok := errors.AsType[namedRefusal](err); ok {
		shown = refusal
	} else if pathBearing(err) {
		shown = filesafe.ReduceOSError(err)
	} else {
		return err
	}
	r := &reduced{text: shown.Error(), is: func(target error) bool { return errors.Is(err, target) }}
	if errno, ok := errors.AsType[syscall.Errno](shown); ok {
		r.errno = errno
	}
	return r
}

// Failure is step followed by Reduce(err).
func Failure(step string, err error) error {
	return fmt.Errorf("%s: %w", step, Reduce(err))
}

// namedRefusal is a filesafe refusal of a name: its text never holds the
// name, which Name returns. No other error type in the module has a Name
// method.
type namedRefusal interface {
	error
	Name() string
}

func pathBearing(err error) bool {
	_, p := errors.AsType[*fs.PathError](err)
	_, l := errors.AsType[*os.LinkError](err)
	_, s := errors.AsType[*os.SyscallError](err)
	return p || l || s
}

// reduced holds the original failure only in its matcher.
type reduced struct {
	errno error
	is    func(error) bool
	text  string
}

func (e *reduced) Error() string { return e.text }

func (e *reduced) Is(target error) bool { return e.is(target) }

func (e *reduced) Unwrap() error { return e.errno }
