//go:build linux

package pin

import (
	"errors"
	"fmt"

	"github.com/cplieger/go/filesafe"
)

// ErrNoVersion reports that no complete version is installed and none could
// be installed, so there is nothing to activate.
var ErrNoVersion = errors.New("no complete version is installed")

// errNotDurable marks a write or a directory change that landed but whose
// commit could not be flushed, which pin treats as a failed sync.
var errNotDurable = errors.New("commit not durable: directory fsync failed")

// osFailure is op followed by err's operating-system reason
// (filesafe.ReduceOSError): the failure's own text names the file it was
// about, a path in the server's tree, and a returned error becomes LastError,
// which can reach an app's clients. errors.Is still matches the errno.
func osFailure(op string, err error) error {
	return fmt.Errorf("%s: %w", op, filesafe.ReduceOSError(err))
}

// osReason is the reason a log line gives an operating-system failure pin
// does not return, whose own text names the file it was about: its system
// reason alone (filesafe.ReduceOSError). Every other failure pin logs is one
// it composed itself, naming no server path, and is logged by its own text.
func osReason(err error) string {
	return filesafe.ReduceOSError(err).Error()
}
