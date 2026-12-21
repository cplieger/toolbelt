package unpack

import (
	"archive/tar"
	"archive/zip"
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/cplieger/go/filesafe"
)

// maxLinkTarget bounds a zip symlink entry's content, its target text.
const maxLinkTarget = 4096

// extractor is one extraction's state. dirs holds every directory it has
// created or checked to be a real one: no entry can later replace it, because
// every create refuses an existing name. at is the archive entry being
// unpacked, counted from 1 in the archive's order, and 0 while Single writes
// its one file.
type extractor struct {
	dst      *os.Root
	ctxErr   func() error
	dirs     map[string]bool
	lim      Limits
	streamed int64
	written  int64
	entries  int
	at       int
}

func newExtractor(ctx context.Context, dst *os.Root, lim Limits) *extractor {
	return &extractor{dst: dst, ctxErr: ctx.Err, dirs: map[string]bool{}, lim: lim}
}

// stream meters the decompressed archive stream.
func (x *extractor) stream(r io.Reader) io.Reader {
	return &meter{r: r, ctxErr: x.ctxErr, total: &x.streamed, limit: x.lim.MaxBytes}
}

// entry names the entry being unpacked in an error by its position, never by
// its name or link target, which are archive text.
func (x *extractor) entry() string {
	if x.at == 0 {
		return "the file"
	}
	return fmt.Sprintf("entry %d", x.at)
}

// refuse is the refusal of the entry being unpacked.
func (x *extractor) refuse(why string) error {
	return fmt.Errorf("unpack: %s: %s", x.entry(), why)
}

// count charges one entry against the entry limit.
func (x *extractor) count() error {
	x.entries++
	if x.entries > x.lim.MaxEntries {
		return &limitError{fmt.Sprintf("unpack: archive exceeds the %d entry limit", x.lim.MaxEntries)}
	}
	return nil
}

func (x *extractor) untar(stream io.Reader) error {
	tr := tar.NewReader(stream)
	for {
		hdr, err := tr.Next() // reads through the meter, which checks ctx
		if errors.Is(err, io.EOF) {
			// Read past the end-of-archive blocks so a decompressor checks its
			// trailer (gzip's CRC and length); the meter counts what follows.
			_, err = io.Copy(io.Discard, stream)
			return err
		}
		if err != nil {
			return tagRead(err)
		}
		x.at++
		if err := x.count(); err != nil {
			return err
		}
		if err := x.tarEntry(hdr, tr); err != nil {
			return err
		}
	}
}

func (x *extractor) tarEntry(hdr *tar.Header, body io.Reader) error {
	switch hdr.Typeflag {
	case tar.TypeXGlobalHeader:
		return nil // archive-wide metadata (git archive's commit id), no file
	case tar.TypeDir:
		return x.dir(hdr.Name)
	case tar.TypeReg, tar.TypeGNUSparse:
		return x.file(hdr.Name, hdr.FileInfo().Mode(), hdr.ModTime, body)
	case tar.TypeSymlink:
		return x.symlink(hdr.Name, hdr.Linkname)
	case tar.TypeLink:
		return x.hardlink(hdr.Name, hdr.Linkname)
	case tar.TypeChar:
		return x.refuse("character device entries are refused")
	case tar.TypeBlock:
		return x.refuse("block device entries are refused")
	case tar.TypeFifo:
		return x.refuse("FIFO entries are refused")
	default:
		return x.refuse("entries of an unknown tar type are refused")
	}
}

func (x *extractor) unzip(r *io.SectionReader) error {
	zr, err := zip.NewReader(r, r.Size())
	if err != nil {
		return tagRead(err)
	}
	for i, f := range zr.File {
		if err := x.ctxErr(); err != nil {
			return err
		}
		x.at = i + 1
		if err := x.count(); err != nil {
			return err
		}
		if err := x.zipEntry(f); err != nil {
			return err
		}
	}
	return nil
}

func (x *extractor) zipEntry(f *zip.File) error {
	mode := f.Mode()
	switch {
	case mode.IsDir():
		return x.dir(f.Name)
	case mode&fs.ModeSymlink != 0:
		target, err := x.zipContent(f, maxLinkTarget)
		if err != nil {
			return err
		}
		return x.symlink(f.Name, target)
	case mode.IsRegular():
		rc, err := f.Open()
		if err != nil {
			return tagRead(err)
		}
		defer rc.Close()
		return x.file(f.Name, mode, f.Modified, rc)
	default:
		return x.refuse("special file entries are refused")
	}
}

// zipContent reads a small entry whole, refusing one over limit bytes.
func (x *extractor) zipContent(f *zip.File, limit int64) (string, error) {
	rc, err := f.Open()
	if err != nil {
		return "", tagRead(err)
	}
	defer rc.Close()
	b, err := io.ReadAll(io.LimitReader(rc, limit+1))
	if err != nil {
		return "", tagRead(err)
	}
	if int64(len(b)) > limit {
		return "", x.refuse(fmt.Sprintf("the symlink target is over %d bytes", limit))
	}
	return string(b), nil
}

// fileMode is the mode a regular file entry lands with.
func fileMode(archived fs.FileMode) fs.FileMode {
	m := archived.Perm()&0o755 | 0o600
	if archived&0o111 != 0 {
		m |= 0o700
	}
	return m
}

func (x *extractor) dir(name string) error {
	rel, err := x.prepare(name)
	if err != nil || rel == "." || x.dirs[rel] {
		return err
	}
	fi, err := x.dst.Lstat(rel)
	switch {
	case errors.Is(err, fs.ErrNotExist):
		return named(x.entry(), x.mkdir(rel))
	case err != nil:
		return named(x.entry(), err)
	case !fi.IsDir():
		return x.refuse("the name is already taken")
	}
	x.dirs[rel] = true
	return nil
}

func (x *extractor) mkdir(rel string) error {
	if err := x.dst.Mkdir(rel, 0o755); err != nil {
		return err
	}
	// Mkdir's mode passes through the umask; the tree's must not depend on it.
	if err := x.dst.Chmod(rel, 0o755); err != nil {
		return err
	}
	x.dirs[rel] = true
	return nil
}

// file writes a regular file entry. Its archived modification time is applied
// because timestamp-validated caches (CPython's .pyc files) compare against it.
func (x *extractor) file(name string, mode fs.FileMode, mtime time.Time, body io.Reader) error {
	rel, err := x.prepare(name)
	if err != nil {
		return err
	}
	if rel == "." {
		return x.refuse("the name is the destination itself")
	}
	f, err := x.dst.OpenFile(rel, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return named(x.entry(), err)
	}
	m := &meter{r: body, ctxErr: x.ctxErr, total: &x.written, limit: x.lim.MaxBytes}
	_, err = io.Copy(f, m)
	if err == nil {
		err = f.Chmod(fileMode(mode)) // fchmod: the umask must not narrow it
	}
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err == nil && !mtime.IsZero() {
		err = x.dst.Chtimes(rel, time.Time{}, mtime)
	}
	return named(x.entry(), err)
}

func (x *extractor) symlink(name, target string) error {
	rel, err := x.prepare(name)
	if err != nil {
		return err
	}
	if rel == "." {
		return x.refuse("the name is the destination itself")
	}
	if !linkTargetInside(rel, target) {
		return x.refuse("the symlink target is not a canonical relative path inside the destination")
	}
	return named(x.entry(), x.dst.Symlink(target, rel))
}

// hardlink links name to old only when old is a regular file already in the
// tree. Root.Link does not follow old, so linking a symlink would copy it to
// another depth, where checkLinkTarget's verdict no longer holds.
func (x *extractor) hardlink(name, old string) error {
	rel, err := x.prepare(name)
	if err != nil {
		return err
	}
	refused := x.refuse("the hard link target is not a regular file already unpacked")
	oldRel, err := local(old)
	if err != nil || oldRel == "." || !x.dirs[path.Dir(oldRel)] && path.Dir(oldRel) != "." {
		return refused
	}
	fi, err := x.dst.Lstat(oldRel)
	if err != nil || !fi.Mode().IsRegular() {
		return refused
	}
	return named(x.entry(), x.dst.Link(oldRel, rel))
}

// maxName is Linux's PATH_MAX. A PAX record can carry a far longer name,
// whose every component would become a directory.
const maxName = 4096

// errNameTooLong and errNameLeaves are local's refusals, which name no entry.
var (
	errNameTooLong = fmt.Errorf("the name is over %d bytes", maxName)
	errNameLeaves  = errors.New("the name leaves the destination")
)

// local cleans an entry name into dst's form, refusing one that leaves dst.
func local(name string) (string, error) {
	if len(name) > maxName {
		return "", errNameTooLong
	}
	rel := path.Clean(name)
	if name == "" || rel != "." && !filepath.IsLocal(rel) {
		return "", errNameLeaves
	}
	return rel, nil
}

// prepare returns name's path in dst, creating its missing parents. A parent
// that is a symlink is refused even when it stays inside dst, because os.Root
// follows in-root links and the entry would land somewhere its name does not say.
func (x *extractor) prepare(name string) (string, error) {
	rel, err := local(name)
	if err != nil {
		return "", x.refuse(err.Error())
	}
	dir := path.Dir(rel)
	if dir == "." || x.dirs[dir] {
		return rel, nil
	}
	for end := 0; end < len(dir); {
		if i := strings.IndexByte(dir[end+1:], '/'); i >= 0 {
			end += 1 + i
		} else {
			end = len(dir)
		}
		if err := x.parent(dir[:end]); err != nil {
			return "", err
		}
	}
	return rel, nil
}

// parent makes sure p, a parent of the entry being unpacked, is a real
// directory, creating it when it is missing.
func (x *extractor) parent(p string) error {
	if x.dirs[p] {
		return nil
	}
	fi, err := x.dst.Lstat(p)
	switch {
	case errors.Is(err, fs.ErrNotExist):
		// A created parent counts as an entry, or a few deep names would
		// make directories past the entry limit.
		if cerr := x.count(); cerr != nil {
			return cerr
		}
		return named(x.entry()+": a parent directory", x.mkdir(p))
	case err != nil:
		return named(x.entry()+": a parent directory", err)
	case fi.Mode()&fs.ModeSymlink != 0:
		return x.refuse("a parent directory is a symlink")
	case !fi.IsDir():
		return x.refuse("a parent directory is not a directory")
	}
	x.dirs[p] = true
	return nil
}

// named labels a failure with what failed, an entry's position or the
// filter, reduced to the failed operation and its operating-system reason: a
// file dst opened and a filter's binary each name an absolute path. A limit,
// a cancellation and a stream error stay as they are.
func named(label string, err error) error {
	if err == nil || own(err) {
		return err
	}
	if _, ok := errors.AsType[*streamError](err); ok {
		return err
	}
	if op := failedOp(err); op != "" {
		label += ": " + op
	}
	return fmt.Errorf("unpack: %s: %w", label, filesafe.ReduceOSError(err))
}

// failedOp is the operation or system call the first path or system call
// error in err's tree names, or "".
func failedOp(err error) string {
	if pe, ok := errors.AsType[*fs.PathError](err); ok {
		return pe.Op
	}
	if le, ok := errors.AsType[*os.LinkError](err); ok {
		return le.Op
	}
	if se, ok := errors.AsType[*os.SyscallError](err); ok {
		return se.Syscall
	}
	return ""
}

// linkTargetInside accepts a symlink target that is a relative path,
// canonical but for "." and empty elements, whose leading ".." climb no
// higher than the link's own directory depth. With every parent a real
// directory, such a link resolves inside the tree whatever is created later,
// because the verdict reads only the text and depth.
func linkTargetInside(name, target string) bool {
	// A cleaned path holds ".." only as leading elements: Clean removes every
	// name/.. pair, so equality also refuses a ".." after a name. "." and
	// empty elements (./x, x//y, x/) resolve as the cleaned form does.
	clean := path.Clean(target)
	if target == "" || path.IsAbs(target) || clean != withoutDots(target) {
		return false
	}
	ups := 0
	for rest := clean; rest == ".." || strings.HasPrefix(rest, "../"); rest = strings.TrimPrefix(rest[2:], "/") {
		ups++
	}
	return ups <= strings.Count(path.Clean(name), "/")
}

// withoutDots is p with its "." and empty elements dropped, "." when none
// is left.
func withoutDots(p string) string {
	kept := slices.DeleteFunc(strings.Split(p, "/"), func(e string) bool { return e == "" || e == "." })
	if len(kept) == 0 {
		return "."
	}
	return strings.Join(kept, "/")
}

// checkTree re-judges every symlink in dst, those the archive did not create
// directly included: each must pass linkTargetInside and resolve inside dst
// or dangle there. Its errors name no path, since every name in dst came
// from the archive.
func checkTree(dst *os.Root) error {
	return fs.WalkDir(dst.FS(), ".", func(name string, d fs.DirEntry, err error) error {
		if err != nil {
			return named("the unpacked tree", err)
		}
		if d.Type()&fs.ModeSymlink == 0 {
			return nil
		}
		target, err := dst.Readlink(name)
		if err != nil {
			return named("the unpacked tree", err)
		}
		if !linkTargetInside(name, target) {
			return errors.New("unpack: a symlink in the unpacked tree has a target that is not a canonical relative path inside the destination")
		}
		if _, err := dst.Stat(name); err != nil && !errors.Is(err, fs.ErrNotExist) {
			return errors.New("unpack: a symlink in the unpacked tree does not resolve inside the destination")
		}
		return nil
	})
}
