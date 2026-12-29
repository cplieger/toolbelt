package toolbelt

import (
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"syscall"

	"github.com/cplieger/go/core/pathinside"
	"github.com/cplieger/toolbelt/v3/internal/oserr"
	"github.com/cplieger/toolbelt/v3/internal/unpack"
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

// extractable reports whether extractArtifact unpacks a canonical format.
func extractable(format string) bool {
	canonical, ok := unpack.Canonical(format)
	return format == formatRaw || ok && canonical == format
}

// canonicalFormat maps a short tar spelling a definition may declare (tgz,
// tbz, ...) onto the long name extractArtifact switches on. Any other value,
// the empty one included, is returned unchanged.
func canonicalFormat(format string) string {
	if canonical, ok := unpack.Canonical(format); ok {
		return canonical
	}
	return format
}

// Engine extraction limits, sanity bounds against a hostile or corrupt
// archive. The largest catalog archives measured on 2026-11-05: codeql 2.27.4
// (zip, 3,831 entries, 772 MB), zig 0.17.1 (20,792 entries, 374 MB), temurin
// 21 (542 entries, 362 MB); the Go 1.27.3 toolchain tree is 17,374 entries.
// archive/zip reads the whole central directory before the entry count
// applies, measured on go1.27.4 at about 240 bytes allocated per empty entry: 57 MB
// at this limit, 0.9 GB for a 385 MB archive of 4,000,000 of them.
const (
	maxExtractBytes   int64 = 16 << 30
	maxExtractEntries       = 250_000
)

// extractArtifact unpacks a verified artifact into destDir, an empty
// directory, through internal/unpack, by its canonical format (see
// canonicalFormat). A format it cannot extract is an error, never a raw
// install: an archive written out as the binary passes every later check.
func extractArtifact(ctx context.Context, artifact *io.SectionReader, format, destDir, binName string) error {
	lim := unpack.Limits{MaxBytes: maxExtractBytes, MaxEntries: maxExtractEntries}
	switch format {
	case formatTarGz, formatTarXz, formatTarBz2, formatTarZst, formatTar, formatZip:
		return withRoot(destDir, func(root *os.Root) error {
			return unpack.Archive(ctx, artifact, format, root, lim, systemCommand)
		})
	case formatRaw, formatGz, formatBz2, formatXz, formatZst:
		name := filepath.Base(binName)
		return withRoot(destDir, func(root *os.Root) error {
			return unpack.Single(ctx, artifact, format, root, name, lim, systemCommand)
		})
	default:
		return errors.New("unsupported archive format")
	}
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

func withRoot(dir string, fn func(*os.Root) error) error {
	root, err := os.OpenRoot(dir)
	if err != nil {
		return oserr.Failure("open the extraction directory", err)
	}
	defer root.Close()
	return fn(root)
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
