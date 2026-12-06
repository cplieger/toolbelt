package toolbelt

import (
	"errors"
	"log/slog"
	"os"
	"sync"

	"github.com/cplieger/toolbelt/v3/internal/systembin"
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

var aptSupport = sync.OnceValue(detectAptSupport)

// detectAptSupport checks root only. A read-only root filesystem is not
// probed: apt-get fails on it at once and the job error carries its message.
func detectAptSupport() string {
	if geteuid() != 0 {
		return aptNeedsRoot
	}
	return ""
}

// AptUnavailableReason says why this process cannot install apt packages, or
// is empty when it can. Root is read once per process; apt-get's presence on
// every call.
func AptUnavailableReason() string {
	if !aptManagesHost() {
		return aptNeedsDebian
	}
	return aptSupport()
}

// aptManagesHost reports whether apt is this host's package manager.
func aptManagesHost() bool { return systembin.Has("apt-get") }

// AptAvailable reports whether this process can install apt packages (see
// [AptUnavailableReason]). Consumers surface it rather than offering an
// install that always fails.
//
// There is no sudo path by design: a library that shells out to sudo would
// be inventing a privilege escalation its caller did not ask for.
func AptAvailable() bool { return AptUnavailableReason() == "" }

// ErrAptUnavailable marks an apt operation attempted where apt cannot work.
// An error that Is this sentinel carries [AptUnavailableReason] as its text.
var ErrAptUnavailable = errors.New("apt is unavailable")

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
		log.Info("toolbelt: apt packages are unavailable", "reason", r)
	}
}
