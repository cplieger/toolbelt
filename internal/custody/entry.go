//go:build linux

package custody

import (
	"fmt"
	"os"
	"syscall"
)

// EntryPrivate reports whether the file or directory at path can be modified
// only by root, euid and the declared users. Custody of the directory holding
// it does not answer this: directory write permission governs adding and
// renaming entries, not rewriting one that exists. reason completes the
// sentence "<path> ...", ending in the TrustedUIDs hint when a user could be
// declared, and an access-control list that could not be read is reported as
// such rather than as a writer. reason names no path; cause, the failure that
// stopped the check, can. The caller has already checked the entry's type.
func (t Trust) EntryPrivate(path string, euid int) (reason string, private bool, cause error) {
	fi, err := os.Lstat(path)
	if err != nil {
		return "could not be examined", false, err
	}
	// A link's own mode grants nothing on Linux, and chmod follows it.
	if fi.Mode()&os.ModeSymlink != 0 {
		return "is a symlink, which will not be executed", false, nil
	}
	stat, ok := fi.Sys().(*syscall.Stat_t)
	if !ok {
		return "has no ownership information", false, nil
	}
	if !t.allowsOwner(int(stat.Uid), euid) {
		return fmt.Sprintf("is owned by uid %d%s", stat.Uid, t.hint()), false, nil
	}
	writers, err := writersOf(path, fi, stat)
	if err != nil {
		return "could not be judged", false, err
	}
	if p, stranger := t.firstStranger(writers, euid); stranger {
		return "is writable by " + p.String() + t.hintFor(p), false, nil
	}
	return "", true, nil
}
