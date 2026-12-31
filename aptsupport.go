package toolbelt

import (
	"errors"
	"log/slog"
	"os"

	"github.com/cplieger/go/core/systembin"
)

// The reasons apt cannot install here, as a user reads them on an apt: row
// and in a search.
const (
	aptNeedsDebian = "apt packages need a Debian-derived image with apt-get"
	aptNeedsRoot   = "apt packages need the container to run as root"
)

// geteuid is a variable so tests can drive the apt paths against stub
// binaries without running as root.
var geteuid = os.Geteuid

// systemCommand and hasSystemBin are variables so tests can point the
// image-baked binaries every spawn and presence gate use at stubs.
var (
	systemCommand = systembin.Command
	hasSystemBin  = systembin.Has
)

// AptUnavailableReason says why this process cannot install apt packages, or
// is empty when it can. apt-get's presence and root are read on every call;
// a read-only root filesystem is not probed, since apt-get fails on it at
// once and the job error carries its message.
func AptUnavailableReason() string {
	if !aptManagesHost() {
		return aptNeedsDebian
	}
	if geteuid() != 0 {
		return aptNeedsRoot
	}
	return ""
}

// aptManagesHost reports whether apt is this host's package manager.
func aptManagesHost() bool { return hasSystemBin("apt-get") }

// AptAvailable reports whether this process can install apt packages (see
// [AptUnavailableReason]). Consumers surface it rather than offering an
// install that always fails.
//
// There is no sudo path by design: a library that shells out to sudo would
// be inventing a privilege escalation its caller did not ask for.
func AptAvailable() bool { return AptUnavailableReason() == "" }

// ErrAptUnavailable marks an apt operation attempted where apt cannot work.
// An error that Is this sentinel carries [AptUnavailableReason] as its text.
var ErrAptUnavailable = errors.New("toolbelt: apt is unavailable")

type aptUnavailableError struct{ reason string }

func (e aptUnavailableError) Error() string { return e.reason }

func (aptUnavailableError) Is(target error) bool { return target == ErrAptUnavailable }

// aptUnavailable is nil where apt can install, else an [ErrAptUnavailable]
// whose text is the reason.
func aptUnavailable() error {
	if r := AptUnavailableReason(); r != "" {
		return aptUnavailableError{reason: r}
	}
	return nil
}

// logAptSupport states once, at engine start, why apt packages are off.
func logAptSupport(log *slog.Logger) {
	if r := AptUnavailableReason(); r != "" {
		log.Info("tools.apt.unavailable", "detail", "Debian packages cannot be installed here.", "reason", r)
	}
}
