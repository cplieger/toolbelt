// Package unpack extracts a verified archive through an os.Root. No entry
// lands outside the root, writes through a symlink, or keeps a privilege the
// archive records: owners, setuid, setgid and sticky bits and device nodes
// never reach the tree.
package unpack

import (
	"bufio"
	"compress/bzip2"
	"compress/gzip"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	"github.com/cplieger/go/core/textsafe"
	"github.com/cplieger/toolbelt/v3/internal/oserr"
)

// Limits bounds one extraction. MaxBytes caps the decompressed stream read
// and, separately, the file content written; MaxEntries caps the archive's
// entries plus the parent directories they need and do not declare.
type Limits struct {
	MaxBytes   int64
	MaxEntries int
}

// FilterFunc builds the system decompressor run for the xz and zstd formats.
// The command must stop when ctx is done (exec.CommandContext). Archive and
// Single own the returned command: they set its stdin, stdout, stderr,
// WaitDelay and an environment whose PATH is systembin.SearchPath alone, and
// reap it before they return.
type FilterFunc func(ctx context.Context, name string, args ...string) (*exec.Cmd, error)

// Format names, aqua's long spellings.
const (
	formatRaw    = "raw"
	formatTar    = "tar"
	formatTarGz  = "tar.gz"
	formatTarBz2 = "tar.bz2"
	formatTarXz  = "tar.xz"
	formatTarZst = "tar.zst"
	formatZip    = "zip"
	formatGz     = "gz"
	formatBz2    = "bz2"
	formatXz     = "xz"
	formatZst    = "zst"
)

// extensions maps a name's extension onto aqua's format name, the tar forms
// first so tar.gz is matched before gz. It lists only the formats Archive and
// Single extract:
// https://aquaproj.github.io/docs/reference/registry-config/format
var extensions = []struct{ ext, format string }{
	{formatTarGz, formatTarGz},
	{"tgz", formatTarGz},
	{formatTarBz2, formatTarBz2},
	{"tbz2", formatTarBz2},
	{"tbz", formatTarBz2},
	{formatTarXz, formatTarXz},
	{"txz", formatTarXz},
	{formatTarZst, formatTarZst},
	{formatTar, formatTar},
	{formatZip, formatZip},
	{formatGz, formatGz},
	{formatBz2, formatBz2},
	{formatXz, formatXz},
	{formatZst, formatZst},
}

// FormatOf returns name without its archive or compression extension and the
// format that extension names, the extension matched without regard to case.
// A name with no such extension is raw, what an aqua definition with no
// format field means.
func FormatOf(name string) (stem, format string) {
	// Matched on a tail of the extension's own byte length rather than on
	// a lowered copy: lowering can change the length (U+0130 lowers to an
	// ASCII i) and the stem is sliced from the original.
	for _, e := range extensions {
		ext := "." + e.ext
		if len(name) >= len(ext) && strings.EqualFold(name[len(name)-len(ext):], ext) {
			return name[:len(name)-len(ext)], e.format
		}
	}
	return name, formatRaw
}

// Canonical returns the format an extension spelled exactly (tgz, tar.gz,
// gz) names, and false for any other value.
func Canonical(spelling string) (string, bool) {
	for _, e := range extensions {
		if e.ext == spelling {
			return e.format, true
		}
	}
	return "", false
}

// filterNames maps a format needing a system decompressor onto its binary.
var filterNames = map[string]string{
	formatTarXz: "xz", formatXz: "xz",
	formatTarZst: "zstd", formatZst: "zstd",
}

// Archive extracts src (zip or any tar format, read from offset 0) into dst.
// It refuses an entry whose name leaves dst, crosses a symlink or already
// exists, a special file, a symlink linkTargetInside refuses, and a hard
// link to anything but a regular file in the destination, naming the entry by
// its number in the archive. Files keep their archived mtime and at most
// 0o755 (see fileMode); directories are 0o755. A nil filter refuses tar.xz
// and tar.zst. On error the partial tree is the caller's to remove.
func Archive(ctx context.Context, src *io.SectionReader, format string, dst *os.Root, lim Limits, filter FilterFunc) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	x := newExtractor(ctx, dst, lim)
	r := io.NewSectionReader(src, 0, src.Size())
	var err error
	switch format {
	case formatZip:
		err = x.unzip(r)
	case formatTar:
		err = x.untar(x.stream(r))
	case formatTarGz:
		err = x.gunzip(r, x.untar)
	case formatTarBz2:
		err = x.untar(x.stream(bzip2.NewReader(r)))
	case formatTarXz, formatTarZst:
		err = x.filtered(ctx, filter, filterNames[format], r, x.untar)
	default:
		return errors.New("unpack: the archive format is not supported")
	}
	if err == nil {
		err = checkTree(dst)
	}
	return safe(err)
}

// Single writes the decompressed content of src, a raw, gz, bz2, xz or zst
// file, to dst/name with mode 0o755, under the same limits and filter rules
// as Archive. name must be a single path component.
func Single(ctx context.Context, src *io.SectionReader, format string, dst *os.Root, name string, lim Limits, filter FilterFunc) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if name == "." || strings.Contains(name, "/") || !filepath.IsLocal(name) {
		return errors.New("unpack: the file name is not one path component")
	}
	x := newExtractor(ctx, dst, lim)
	r := io.NewSectionReader(src, 0, src.Size())
	write := func(stream io.Reader) error { return x.file(name, 0o755, time.Time{}, stream) }
	var err error
	switch format {
	case formatRaw:
		err = write(x.stream(r))
	case formatGz:
		err = x.gunzip(r, write)
	case formatBz2:
		err = write(x.stream(bzip2.NewReader(r)))
	case formatXz, formatZst:
		err = x.filtered(ctx, filter, filterNames[format], r, write)
	default:
		return errors.New("unpack: the file format is not supported")
	}
	return safe(err)
}

// gunzip runs consume over the gzip members in r, metered.
func (x *extractor) gunzip(r io.Reader, consume func(io.Reader) error) error {
	src := bufio.NewReader(r)
	z, err := gzip.NewReader(src)
	if err != nil {
		return tagRead(err)
	}
	defer z.Close()
	z.Multistream(false)
	return consume(x.stream(&gzipMembers{z: z, src: src}))
}

// gzipMembers reads every gzip member in src, as gzip -d does, and ends the
// stream at zero bytes running to the end, the padding gzip -d ignores. Any
// other byte after padding is refused.
type gzipMembers struct {
	z   *gzip.Reader
	src *bufio.Reader
	end error // sticky: io.ReadFull drops an error sent with the bytes it wanted
}

func (g *gzipMembers) Read(p []byte) (int, error) {
	if g.end != nil {
		return 0, g.end
	}
	for {
		n, err := g.z.Read(p)
		if !errors.Is(err, io.EOF) {
			return n, err
		}
		// A member ended with its CRC and length checked.
		more, perr := g.next()
		if perr != nil || !more {
			g.end = io.EOF
			if perr != nil {
				g.end = perr
			}
			if n > 0 {
				return n, nil
			}
			return 0, g.end
		}
		if n > 0 {
			return n, nil
		}
	}
}

// next skips zero padding and reports whether another member follows.
func (g *gzipMembers) next() (bool, error) {
	padded := false
	for {
		b, err := g.src.ReadByte()
		switch {
		case errors.Is(err, io.EOF):
			return false, nil
		case err != nil:
			return false, err
		case b == 0:
			padded = true
			continue
		case padded:
			return false, errors.New("gzip: data after the trailing padding")
		}
		if err := g.src.UnreadByte(); err != nil {
			return false, err
		}
		if err := g.z.Reset(g.src); err != nil {
			return false, err
		}
		g.z.Multistream(false)
		return true, nil
	}
}

// limitError is a limit this package enforced.
type limitError struct{ msg string }

func (e *limitError) Error() string { return e.msg }

// streamError is a failure reading the archive's bytes, as opposed to a
// decision this package made or a write to the destination.
type streamError struct{ err error }

func (e *streamError) Error() string { return "unpack: reading the archive: " + e.err.Error() }
func (e *streamError) Unwrap() error { return e.err }

// tagRead marks err, returned by a read of the archive, as a streamError
// holding its operating-system reason alone, since a read of the archive's
// file names its path. The end of input, this package's own decisions and an
// error already marked stay as they are.
func tagRead(err error) error {
	switch {
	case err == nil, errors.Is(err, io.EOF), own(err):
		return err
	}
	if _, ok := errors.AsType[*streamError](err); ok {
		return err
	}
	return &streamError{oserr.Reduce(err)}
}

// own reports whether err is a decision this package made while reading: a
// limit or the caller's cancellation.
func own(err error) bool {
	if _, ok := errors.AsType[*limitError](err); ok {
		return true
	}
	return errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded)
}

// safeError renders its cause on one line with every unsafe rune replaced and
// at most errorKeep bytes kept, because a filter's stderr comes from the
// archive and each invalid byte in it grows to a three-byte rune.
type safeError struct{ err error }

// errorKeep holds a whole stderrKeep stderr of valid text with its context.
const errorKeep = 2 * stderrKeep

func (e *safeError) Error() string {
	return textsafe.SanitizeSingleLineBounded(e.err.Error(), errorKeep)
}
func (e *safeError) Unwrap() error { return e.err }

func safe(err error) error {
	if err == nil {
		return nil
	}
	return &safeError{err}
}

// meter counts the bytes read through it into total, failing past limit, and
// stops reading once the extraction's context is done.
type meter struct {
	r      io.Reader
	ctxErr func() error
	total  *int64
	limit  int64
}

// Read returns no data with the limit error: io.ReadFull drops an error that
// arrives with the bytes it asked for, so the limit would pass unseen.
func (m *meter) Read(p []byte) (int, error) {
	if err := m.ctxErr(); err != nil {
		return 0, err
	}
	if *m.total > m.limit {
		return 0, m.exceeded()
	}
	if room := m.limit - *m.total; int64(len(p))-1 > room {
		p = p[:room+1]
	}
	n, err := m.r.Read(p)
	*m.total += int64(n)
	if *m.total > m.limit {
		return 0, m.exceeded()
	}
	return n, tagRead(err)
}

func (m *meter) exceeded() error {
	return &limitError{fmt.Sprintf("unpack: archive exceeds the %d byte limit", m.limit)}
}
