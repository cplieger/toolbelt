//go:build linux

package pin

import (
	"errors"

	"github.com/cplieger/go/slogx"
)

// ErrNoVersion reports that no complete version is installed and none could
// be installed, so there is nothing to activate.
var ErrNoVersion = errors.New("no complete version is installed")

// errNotDurable marks a write or a directory change that landed but whose
// commit could not be flushed, which pin treats as a failed sync.
var errNotDurable = errors.New("commit not durable: directory fsync failed")

// withOSReason is class followed by err's operating-system reason, when it
// has one: the log form of a reason whose cause can name a path.
func withOSReason(class string, err error) string {
	if r := slogx.Reason(err); r != "" {
		return class + ": " + r
	}
	return class
}

// withCause is class followed by err's text, when err is non-nil: the form a
// returned error carries.
func withCause(class string, err error) string {
	if err != nil {
		return class + ": " + err.Error()
	}
	return class
}
