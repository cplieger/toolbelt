// Package serverlock lets two servers share a folder: each locks a file for as long
// as it changes something there, and the other waits.
package serverlock

import (
	"context"
	"errors"
	"log/slog"
	"path/filepath"
	"sync/atomic"

	"github.com/cplieger/go/core/filesafe"
	"github.com/cplieger/toolbelt/v3/internal/oserr"
)

// Lock is a lock on one file that every server knows. A file that cannot be locked,
// as on a share without locks, is one warning and no lock.
type Lock struct {
	log    *slog.Logger
	path   string
	warned atomic.Bool
}

// New is a lock on path, whose folder has to exist by the first use.
func New(log *slog.Logger, path string) *Lock { return &Lock{log: log, path: path} }

// Try takes the lock unless another server has it.
func (l *Lock) Try() (release func(), ok bool) {
	lease, err := filesafe.TryLease(l.path)
	if errors.Is(err, filesafe.ErrLeaseHeld) || errors.Is(err, filesafe.ErrRaced) {
		return nil, false
	}
	return l.taken(lease, err), true
}

// CleanUp runs clean, which deletes what an earlier process left, unless another
// server works: then it is no left-over.
func (l *Lock) CleanUp(clean func()) {
	if release, ok := l.Try(); ok {
		defer release()
		clean()
	}
}

// Acquire takes the lock, and calls waiting once before it waits for another
// server. Its only error is ctx's.
func (l *Lock) Acquire(ctx context.Context, waiting func()) (release func(), err error) {
	if release, ok := l.Try(); ok {
		return release, nil
	}
	waiting()
	lease, err := filesafe.AcquireLease(ctx, l.path)
	if gone := ctx.Err(); gone != nil {
		if err == nil {
			_ = lease.Close() // the last attempt got it, for a caller that has gone
		}
		return nil, gone
	}
	return l.taken(lease, err), nil
}

func (l *Lock) taken(lease *filesafe.Lease, err error) (release func()) {
	if err == nil {
		return func() { _ = lease.Close() } // nothing was written through it
	}
	if !l.warned.Swap(true) {
		l.log.Warn("tools.lock.unavailable", "detail", "This file cannot be locked, so two servers that share its folder do not wait for each other.",
			"file", filepath.Base(l.path), "reason", oserr.Reduce(err))
	}
	return func() {}
}
