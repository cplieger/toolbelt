package toolbelt

import (
	"bytes"
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"os"
	"path/filepath"
	"slices"

	"github.com/cplieger/go/core/filesafe"
	"github.com/cplieger/go/core/slogx"
	"github.com/cplieger/toolbelt/v3/internal/storefault"
)

// ErrManifestInvalid is wrapped by every refusal of a tools.json document:
// ParseManifest's, New's, WriteManifest's, ReplaceManifest's and
// SyncManifest's. The refusals' error texts do not name it.
var ErrManifestInvalid = errors.New("toolbelt: invalid manifest")

// manifestError carries a refusal's own text and matches ErrManifestInvalid,
// so wrapping it changes no error a consumer already shows.
type manifestError struct{ err error }

func (e *manifestError) Error() string      { return e.err.Error() }
func (e *manifestError) Unwrap() error      { return e.err }
func (*manifestError) Is(target error) bool { return target == ErrManifestInvalid }

func invalidManifest(err error) error { return &manifestError{err: err} }

// ErrManifestStale is matched by the [*StaleManifestError] of a ReplaceManifest
// whose expected digest is not the file's.
var ErrManifestStale = errors.New("toolbelt: tools.json changed since it was read")

// StaleManifestError is ReplaceManifest's refusal to write over a tools.json
// the caller has not seen. Its text never quotes the file.
type StaleManifestError struct {
	// Current is the bytes on disk.
	Current []byte
}

func (*StaleManifestError) Error() string { return ErrManifestStale.Error() }

// Is makes errors.Is(err, ErrManifestStale) match.
func (*StaleManifestError) Is(target error) bool { return target == ErrManifestStale }

// SeenKind is what a caller's read of tools.json found.
type SeenKind uint8

// The kinds of read SyncManifest takes.
const (
	SeenValid  SeenKind = iota + 1 // a document ParseManifest accepts
	SeenAbsent                     // nothing at the path
	// SeenUnreadable is a document ParseManifest refuses, a non-regular file
	// or a read error.
	SeenUnreadable
)

// WriteManifest validates content as ParseManifest does, also refusing a
// member Manifest does not define, and writes it verbatim to configDir's
// tools.json with the engine's file mode, atomically.
// It is for a consumer with no engine running on configDir (use
// Engine.ReplaceManifest otherwise) and checks no catalog, so it cannot refuse
// a document that drops an essential row. A write that landed but could not
// be fsynced is no error but a warning on slog.Default.
func WriteManifest(configDir string, content []byte) error {
	if configDir == "" {
		return errors.New("toolbelt: WriteManifest needs a config dir")
	}
	if _, err := parseManifest(content, true); err != nil {
		return err
	}
	unlock, err := newStore(configDir, nil, slog.Default()).lockToSave()
	if err != nil {
		return err
	}
	defer unlock()
	durable, err := atomicWrite(context.Background(), filepath.Join(configDir, manifestFile), content)
	if err != nil {
		return fmt.Errorf("toolbelt: write %s: %w", manifestFile, err)
	}
	if !durable {
		slog.Warn("tools.list.not_durable", "detail", "tools.json is saved, but the disk did not confirm it.", "path", manifestFile, "reason", errNotDurable)
	}
	return nil
}

// ReplaceManifest writes content verbatim as tools.json under the store lock,
// then enqueues a ReconcileMissing pass. expected is the SHA-256 of the file
// the caller read; nil compares nothing. It writes nothing and returns
// ErrShuttingDown once Shutdown has begun, and returns the refusal when
// expected is set and a regular file there has another digest (a
// *StaleManifestError), is past the read bound (ErrManifestInvalid) or cannot
// be read (the read's error), when ParseManifest refuses content or it holds a
// member Manifest does not define, or when content drops a row of the current
// manifest the live catalog marks essential (an *EssentialError naming it).
func (e *Engine) ReplaceManifest(content []byte, expected *[sha256.Size]byte) error {
	done, err := e.admit()
	if err != nil {
		return err
	}
	defer done()
	if err := e.store.replace(content, expected, e.cat()); err != nil {
		return err
	}
	e.queueReconcile()
	return nil
}

// SyncManifest adopts tools.json as the caller read it: seen holds a regular file's bytes
// (non-nil, possibly empty) and is nil otherwise. It does nothing and reports false when the
// file no longer holds that read. A valid file the engine did not write, or one an engine write
// folded a hand edit into, is applied; an absent one becomes the seed, written back. Both report
// true and enqueue a ReconcileMissing pass. When nothing else of the engine's is left in ConfigDir
// either, the folder went away and nobody has asked for the seed: it warns, does nothing and
// reports false. Once Shutdown has begun it adopts nothing and returns
// ErrShuttingDown. A failed seed write returns its error and adopts
// nothing, so the caller's next read retries it. An unreadable file is refused and its error
// returned. A polling caller passes an absent or unreadable read only once two consecutive polls
// saw it; until then reads keep the applied manifest.
func (e *Engine) SyncManifest(seen []byte, kind SeenKind) (changed bool, err error) {
	done, err := e.admit()
	if err != nil {
		return false, err
	}
	defer done()
	if kind == SeenAbsent && e.store.folderGone() {
		e.log.Warn("tools.list.folder_gone", "detail", "tools.json is gone with all else in its folder, so the list from before stays in use.", "path", manifestFile)
		return false, nil
	}
	changed, err = e.store.sync(seen, kind)
	if changed {
		e.queueReconcile()
	}
	return changed, err
}

func (e *Engine) queueReconcile() {
	if _, _, err := e.Reconcile(ReconcileMissing); err != nil {
		e.log.Warn("tools.reconcile.not_queued", "detail", "tools.json has changed, but the job that follows it could not start.", "reason", slogx.Reason(err))
	}
}

// manifestRead is one read of tools.json.
type manifestRead struct {
	m    *Manifest // the parsed document, when valid
	err  error     // why it is not valid, when unreadable
	data []byte    // the bytes of a regular file; nil for any other read
	kind SeenKind
	// oversize marks a regular file refused unread past maxStoreFileBytes.
	oversize bool
}

// readFailed reports a read that found a regular file it could not read.
func (r *manifestRead) readFailed() bool {
	return r.kind == SeenUnreadable && r.data == nil && !errors.Is(r.err, filesafe.ErrNotRegular)
}

// same reports whether two reads saw one file. A file past the read bound has
// no bytes to compare, so it matches any read of more than the bound: a caller
// that read the whole file must still get SyncManifest's refusal.
func (r *manifestRead) same(o *manifestRead) bool {
	if r.pastBound() || o.pastBound() {
		return r.kind == o.kind && r.pastBound() && o.pastBound()
	}
	return r.kind == o.kind && (r.data == nil) == (o.data == nil) && bytes.Equal(r.data, o.data)
}

func (r *manifestRead) pastBound() bool { return r.oversize || len(r.data) > maxStoreFileBytes }

// base answers what a read (merge false) or a merge write builds on, given r:
// the disk's manifest when valid; otherwise, while r is held (the applied
// record is another read), the applied record's answer; else r's own answer,
// the seed when absent and r's error when unreadable. A merge over an
// unreadable r is always refused, so no write replaces the person's bytes.
func (s *store) base(r *manifestRead, merge bool) (*Manifest, error) {
	if r.kind == SeenValid {
		return r.m, nil
	}
	if r.kind == SeenUnreadable && merge {
		return nil, s.refusal(r)
	}
	from := r
	if s.applied.kind != 0 && !s.applied.same(r) {
		from = &s.applied
	}
	switch from.kind {
	case SeenValid:
		return ParseManifest(from.data)
	case SeenAbsent:
		return s.seedManifest(), nil
	default:
		return nil, s.refusal(r)
	}
}

// refusal is r's own error when r has refused bytes or nothing unreadable was
// adopted; otherwise the adopted read's, so a later absence never reads as
// the seed over a file the store refused.
func (s *store) refusal(r *manifestRead) error {
	if r.kind == SeenUnreadable && (r.data != nil || s.applied.kind != SeenUnreadable) {
		return r.err
	}
	return s.applied.err
}

// expect refuses r when it read a file other than expected (nil expects any).
// Nothing a person could lose lies at an absent or non-regular file.
func (r *manifestRead) expect(expected *[sha256.Size]byte) error {
	switch {
	case expected == nil:
		return nil
	case r.oversize:
		return baseError(r.err)
	case r.readFailed():
		return storefault.Wrap(r.err)
	case r.data == nil || sha256.Sum256(r.data) == *expected:
		return nil
	}
	return &StaleManifestError{Current: r.data}
}

func (s *store) replace(content []byte, expected *[sha256.Size]byte, c *Catalog) error {
	next, err := parseManifest(content, true)
	if err != nil {
		return err
	}
	unlock, err := s.lockToSave()
	if err != nil {
		return err
	}
	defer unlock()
	r := s.readManifestLocked()
	if err := r.expect(expected); err != nil {
		return err
	}
	if cur, err := s.base(&r, false); err == nil {
		for _, name := range slices.Sorted(maps.Keys(cur.Tools)) {
			if _, kept := next.Tools[name]; !kept && essential(c, name) {
				return &EssentialError{Tool: name}
			}
		}
	}
	if err := s.commitManifestLocked(bytes.Clone(content)); err != nil {
		return err
	}
	s.foreign = false
	return nil
}

// folderGone reports that ConfigDir holds no file of the engine's: it was deleted, it is
// empty since its disk went away, or it is another one. Who deletes tools.json alone
// leaves the lock file of the last save. Ask before a lock, which makes that file.
func (s *store) folderGone() bool {
	for _, name := range []string{manifestFile, stateFile, listLockFile} {
		if _, err := os.Lstat(filepath.Join(filepath.Dir(s.manifestPath), name)); !errors.Is(err, os.ErrNotExist) {
			return false
		}
	}
	return true
}

func (s *store) sync(seen []byte, kind SeenKind) (changed bool, err error) {
	unlock, err := s.lockToSave()
	if err != nil {
		return false, err
	}
	defer unlock()
	r := s.readManifestLocked()
	if !r.same(&manifestRead{kind: kind, data: seen}) {
		return false, nil
	}
	switch kind {
	case SeenValid:
		if s.applied.same(&r) && !s.foreign {
			return false, nil
		}
		s.applied, s.foreign = r, false
		return true, nil
	case SeenAbsent:
		if err := s.writeSeedLocked(); err != nil {
			return false, err
		}
		s.foreign = false
		return true, nil
	default:
		s.applied, s.foreign = r, false
		return false, r.err
	}
}
