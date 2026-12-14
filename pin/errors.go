//go:build linux

package pin

import (
	"errors"
	"syscall"
)

// ErrNoVersion reports that no complete version is installed and none could
// be installed, so there is nothing to activate.
var ErrNoVersion = errors.New("no complete version is installed")

// errNotDurable marks a write or a directory change that landed but whose
// commit could not be flushed, which pin treats as a failed sync.
var errNotDurable = errors.New("commit not durable: directory fsync failed")

// osReason returns the operating system's own reason for err, "" when err
// holds none. A log line carries it in place of err: a syscall.Errno's text is
// a fixed table entry, so it names no path, unlike the error text around it.
func osReason(err error) string {
	if errno, ok := errors.AsType[syscall.Errno](err); ok {
		return errno.Error()
	}
	return ""
}

// withOSReason is class followed by err's operating-system reason, when it
// has one: the log form of a reason whose cause can name a path.
func withOSReason(class string, err error) string {
	if r := osReason(err); r != "" {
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
