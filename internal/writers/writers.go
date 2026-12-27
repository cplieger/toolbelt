// Package writers says who, beside root and this process's user, can change
// what a directory's path reaches, for a warning.
package writers

import (
	"errors"
	"fmt"
	"log/slog"
	"path/filepath"
	"strings"

	"github.com/cplieger/go/filesafe"
	"github.com/cplieger/toolbelt/v3/internal/oserr"
)

// Warn logs one line about dir, called name in it, when another account can
// write there or when that could not be found out, and returns the finding, ""
// for none. It logs nothing when the finding is last, the one the caller got
// before, so a repeated call warns only of a change.
func Warn(log *slog.Logger, dir, name, last string) string {
	who, where, err := find(dir)
	switch {
	case err != nil:
		if found := "unknown: " + err.Error(); found != last {
			log.Warn("who else can write to this directory could not be found out; an account that can may replace a program this server runs",
				"dir", name, "reason", err.Error())
			return found
		}
	case who != "":
		if found := who + " " + where; found != last {
			log.Warn("another account can write to this directory, so it can replace a program this server runs",
				"dir", name, "account", who, "through", where)
			return found
		}
	default:
		return ""
	}
	return last
}

// find names the first account that can change what dir's path reaches and
// where, or the error that kept filesafe from judging it.
func find(dir string) (who, where string, err error) {
	verdict := filesafe.Trust{}.CheckCustody(dir, true)
	ce, ok := errors.AsType[*filesafe.CustodyError](verdict)
	switch {
	case verdict == nil:
		return "", "", nil
	case !ok:
		return "", "", verdict
	}
	switch ce.Kind {
	case filesafe.CustodyOwner, filesafe.CustodyWriter, filesafe.CustodyStickyControl, filesafe.CustodyLinkOwner:
		if ce.ID < 0 && ce.Kind == filesafe.CustodyOwner {
			return "", "", errors.New("the filesystem reports no owner")
		}
		return account(ce), place(ce, dir), nil
	default:
		return "", "", oserr.Reduce(errors.Join(errors.New(ce.Kind.String()), cause(ce)))
	}
}

func account(ce *filesafe.CustodyError) string {
	switch ce.Principal {
	case filesafe.PrincipalNamedUser:
		return fmt.Sprintf("user %d", ce.ID)
	case filesafe.PrincipalNamedGroup, filesafe.PrincipalOwningGroup:
		return fmt.Sprintf("group %d", ce.ID)
	default:
		return "everyone"
	}
}

// place tells the directory itself from one above it by filesafe's depth, the
// number of components below "/" once every link is followed.
func place(ce *filesafe.CustodyError, dir string) string {
	if ce.Kind == filesafe.CustodyLinkOwner {
		return "a link on its path"
	}
	resolved, err := filepath.EvalSymlinks(dir)
	if err == nil && ce.Depth < strings.Count(filepath.Clean(resolved), "/") {
		return "a directory above it"
	}
	return "the directory itself"
}

func cause(ce *filesafe.CustodyError) error {
	for _, err := range ce.Unwrap() {
		if !errors.Is(err, filesafe.ErrNoCustody) {
			return err
		}
	}
	return nil
}
