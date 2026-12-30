package toolbelt

import (
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"syscall"

	"github.com/cplieger/go/core/pathinside"
	"github.com/cplieger/go/unpack"
	"github.com/cplieger/toolbelt/v3/internal/decompressor"
	"github.com/cplieger/toolbelt/v3/internal/oserr"
)

// Aqua format names: what a definition's format field holds, what an asset
// name's extension resolves to, and what extractArtifact switches on.
// formatRaw is a plain binary, the one format aqua requires spelled out.
const (
	formatRaw    = "raw"
	formatTarGz  = "tar.gz"
	formatTarBz2 = "tar.bz2"
	formatTarXz  = "tar.xz"
	formatTarZst = "tar.zst"
	formatTar    = "tar"
	formatZip    = "zip"
	formatGz     = "gz"
	formatBz2    = "bz2"
	formatXz     = "xz"
	formatZst    = "zst"
)

// formats are the ones extractArtifact unpacks.
var formats = map[string]unpack.Format{
	formatRaw: unpack.Raw, formatGz: unpack.Gz, formatBz2: unpack.Bz2, formatXz: unpack.Xz, formatZst: unpack.Zstd,
	formatTar: unpack.Tar, formatTarGz: unpack.TarGz, formatTarBz2: unpack.TarBz2, formatTarXz: unpack.TarXz,
	formatTarZst: unpack.TarZstd, formatZip: unpack.Zip,
}

// extractable reports whether extractArtifact unpacks a canonical format.
func extractable(format string) bool {
	_, ok := formats[format]
	return ok
}

// formatOf returns an asset name without its archive or compression extension and
// the format that extension names, raw for none.
func formatOf(asset string) (stem, format string) {
	stem, f := unpack.FormatOf(asset)
	for name, known := range formats {
		if known == f {
			return stem, name
		}
	}
	return stem, asset[len(stem)+1:] // .rar, which nothing here reads
}

// canonicalFormat maps a short tar spelling a definition may declare (tgz,
// tbz, ...) onto the long name extractArtifact switches on. Any other value,
// the empty one included, is returned unchanged.
func canonicalFormat(format string) string {
	if stem, long := formatOf("x." + format); stem == "x" && format == strings.ToLower(format) {
		return long
	}
	return format
}

// Engine extraction limits, sanity bounds against a hostile or corrupt
// archive. The largest catalog archives measured on 2026-11-05: codeql 2.27.4
// (zip, 3,831 entries, 772 MB), zig 0.17.1 (20,792 entries, 374 MB), temurin
// 21 (542 entries, 362 MB); the Go 1.27.3 toolchain tree is 17,374 entries.
const (
	maxExtractBytes   int64 = 16 << 30
	maxExtractEntries int64 = 250_000
)

// extractArtifact unpacks a verified artifact into destDir, an empty
// directory, by its canonical format (see canonicalFormat). A format it cannot
// extract is an error, never a raw install: an archive written out as the binary
// passes every later check.
func extractArtifact(ctx context.Context, artifact *io.SectionReader, format, destDir, binName string) error {
	f, ok := formats[format]
	if !ok {
		return errors.New("unsupported archive format")
	}
	with, err := decompressor.For(f)
	if err != nil {
		return err
	}
	root, err := os.OpenRoot(destDir)
	if err != nil {
		return oserr.Failure("open the extraction directory", err)
	}
	defer root.Close()
	if !singleFile(format) {
		_, err = unpack.Extract(ctx, root, artifact, f, unpack.Limits{
			MaxBytes: maxExtractBytes, MaxEntries: maxExtractEntries, MaxEntryBytes: maxExtractBytes, MaxDict: decompressor.MaxDict,
		}, with...)
		return decompressor.Failure(f, err)
	}
	content, err := unpack.Decompress(ctx, artifact, f, maxExtractBytes, decompressor.MaxDict, with...)
	if err == nil {
		defer content.Close()
		err = writeNew(root, filepath.Base(binName), content)
	}
	return decompressor.Failure(f, err)
}

// writeNew writes content to name in root, where nothing of that name may be. Its
// own errors name no path; content's are passed on.
func writeNew(root *os.Root, name string, content io.Reader) error {
	const step = "write the unpacked file"
	f, err := root.OpenFile(name, os.O_WRONLY|os.O_CREATE|os.O_EXCL, binExecMode)
	if err != nil {
		return oserr.Failure(step, err)
	}
	defer f.Close()
	if _, err := io.Copy(failingAs{f, step}, content); err != nil {
		return err
	}
	if err := f.Close(); err != nil {
		return oserr.Failure(step, err)
	}
	return nil
}

// failingAs is a file whose write errors name the step and no path.
type failingAs struct {
	f    *os.File
	step string
}

func (w failingAs) Write(p []byte) (int, error) {
	n, err := w.f.Write(p)
	if err != nil {
		err = oserr.Failure(w.step, err)
	}
	return n, err
}

// singleFile reports whether an artifact of a canonical format is one file and no
// archive.
func singleFile(format string) bool {
	switch format {
	case formatRaw, formatGz, formatBz2, formatXz, formatZst:
		return true
	}
	return false
}

// binExecMode is the mode an installed binary is pinned to: runnable by
// anyone who can reach the tools dir, writable only by its owner.
const binExecMode os.FileMode = 0o755

// changeMode is a package var so a test can stand in for a filesystem that
// ignores or refuses a mode.
var changeMode = (*os.File).Chmod

// makeExecutable asks for binExecMode on the file at path and accepts what the
// filesystem stores: a share with fixed modes ignores the request, and an
// inherited access-control list widens it. It fails when this process can then
// not execute the file, a noexec mount included. O_NOFOLLOW refuses a symlink at
// the name and O_NONBLOCK keeps a FIFO there from blocking the open. Its errors
// name no path: the caller names the file.
func makeExecutable(path string) error {
	f, err := os.OpenFile(path, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
	if err != nil {
		return oserr.Reduce(err)
	}
	defer func() { _ = f.Close() }()
	chmodErr := changeMode(f, binExecMode)
	fi, err := f.Stat()
	const execute = 1 // X_OK
	switch {
	case err != nil:
		return oserr.Reduce(err)
	// Both, since access(2) lets root execute a file without the bit on ZFS and
	// execve(2) does not.
	case fi.Mode().Perm()&0o111 != 0 && syscall.Access(path, execute) == nil:
		return nil
	case chmodErr != nil:
		return oserr.Reduce(chmodErr)
	}
	return errors.New("the filesystem does not let this server run it")
}

// insideStrictly reports whether target lies lexically beneath root and is
// not root itself, both judged on one filepath.Rel result: the result is
// chmodded and published as bin/<name>, so a registry entry naming the
// version directory must be refused. resolveDeclaredFiles resolves symlinks
// with filepath.EvalSymlinks first and tests the resolved path.
func insideStrictly(root pathinside.Root, target string) bool {
	if root == "" {
		return false
	}
	rel, err := filepath.Rel(string(root), target)
	return err == nil && rel != "." && !pathinside.RelEscapes(rel)
}

// safeJoin joins root and rel, rejecting any path that escapes root
// (absolute rel or .. traversal) and any path that resolves to root
// itself. Guards files[].src from the registry against writing outside
// the tool's install dir.
//
// Absoluteness is refused separately because filepath.Clean CLAMPS a
// traversal at the filesystem root ("/.." cleans to "/") while
// filepath.Join re-attaches it to a relative base.
func safeJoin(root pathinside.Root, rel string) (string, error) {
	if rel == "" {
		return "", errors.New("empty path")
	}
	if filepath.IsAbs(rel) {
		return "", errors.New("absolute path not allowed")
	}
	joined := filepath.Join(string(root), rel)
	if !insideStrictly(root, joined) {
		return "", errors.New("path escapes install dir")
	}
	return joined, nil
}
