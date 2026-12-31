// Package writers says who, beside root and this process's user, can change
// what a directory's path reaches, for a warning.
package writers

import (
	"errors"
	"fmt"
	"log/slog"
	"path/filepath"
	"strings"

	"github.com/cplieger/go/core/filesafe"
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
			log.Warn("tools.folder.writers_unknown", "detail", "Who else can write to this folder could not be found out, and an account that can may replace a program this server runs.",
				"dir", name, "reason", err.Error())
			return found
		}
	case who != "":
		if found := who + " " + where; found != last {
			log.Warn("tools.folder.writable_by_others", "detail", "Another account can write to this folder, so it can replace a program this server runs.",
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
	return explain(filesafe.Trust{}.CheckCustody(dir, true), dir)
}

// explain is find on filesafe's verdict on dir.
func explain(verdict error, dir string) (who, where string, err error) {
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
		if err := cause(ce); err != nil {
			return "", "", fmt.Errorf("%s: %w", ce.Kind, oserr.Reduce(err))
		}
		return "", "", errors.New(ce.Kind.String())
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
// number of components below "/" once every link is followed. Behind a link the
// depth alone does not tell which directory is meant.
func place(ce *filesafe.CustodyError, dir string) string {
	if ce.Kind == filesafe.CustodyLinkOwner {
		return "a link on its path"
	}
	resolved, err := filepath.EvalSymlinks(dir)
	switch {
	case err != nil, resolved != filepath.Clean(dir):
		return "a directory on its path"
	case ce.Depth < strings.Count(resolved, "/"):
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
