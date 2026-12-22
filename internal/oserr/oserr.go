// Package oserr reduces a failure on a file before the module wraps it in an
// error it returns. An error from this module never names a path on the
// server, in its text or through errors.As, while errors.Is still matches
// the errno and the sentinels under it.
package oserr

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"syscall"

	"github.com/cplieger/go/filesafe"
)

// Reduce returns err, as the call that failed returned it, with no way to a
// path. An error holding no path error and no filesafe refusal about a name
// comes back unchanged, and nil stays nil. Otherwise the result renders a
// filesafe refusal's own text, which never names the file, or else the
// reason filesafe.ReduceOSError gives for the first path error. It matches
// with errors.Is whatever err matched, and errors.As reaches only its
// syscall.Errno: no path error, and nothing filesafe.FailedName reads.
func Reduce(err error) error {
	_, named := filesafe.FailedName(err)
	if !named && !pathBearing(err) {
		return err
	}
	text := err.Error()
	if !named {
		text = filesafe.ReduceOSError(err).Error()
	}
	r := &reduced{text: text, is: func(target error) bool { return errors.Is(err, target) }}
	if errno, ok := errors.AsType[syscall.Errno](err); ok {
		r.errno = errno
	}
	return r
}

// Failure is step followed by Reduce(err): a failed step on a file, named
// by the step's own words.
func Failure(step string, err error) error {
	return fmt.Errorf("%s: %w", step, Reduce(err))
}

// pathBearing reports whether err's tree holds one of the standard library's
// path-rendering errors.
func pathBearing(err error) bool {
	_, p := errors.AsType[*fs.PathError](err)
	_, l := errors.AsType[*os.LinkError](err)
	_, s := errors.AsType[*os.SyscallError](err)
	return p || l || s
}

// reduced is a failure with its path out of reach: only its matcher holds
// the original, and Unwrap gives its errno alone.
type reduced struct {
	errno error
	is    func(error) bool
	text  string
}

func (e *reduced) Error() string { return e.text }

func (e *reduced) Is(target error) bool { return e.is(target) }

func (e *reduced) Unwrap() error { return e.errno }
