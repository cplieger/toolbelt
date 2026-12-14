//go:build linux

package pin

import "errors"

// ErrNoVersion reports that no complete version is installed and none could
// be installed, so there is nothing to activate.
var ErrNoVersion = errors.New("no complete version is installed")

// errNotDurable marks a write that landed but whose commit could not be
// flushed, which pin refuses rather than report as written.
var errNotDurable = errors.New("commit not durable: directory fsync failed")
