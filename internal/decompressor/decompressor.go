// Package decompressor finds the image's own xz and zstd for an unpacking, and
// tells how one failed.
package decompressor

import (
	"errors"
	"fmt"

	"github.com/cplieger/go/core/systembin"
	"github.com/cplieger/go/unpack"
	"github.com/cplieger/toolbelt/v3/internal/weburl"
)

// MaxDict is the dictionary an xz or zstd download may use. zstd --ultra needs
// 128 MiB and xz -9 64 MiB; the program takes this much only when the file asks.
const MaxDict = 1 << 30

// systemPath is a variable so a test can point it at a stub.
var systemPath = systembin.Path

// debianPackage is where each program comes from.
var debianPackage = map[string]string{"xz": "xz-utils", "zstd": "zstd"}

// For returns what unpack needs to read f: the program for an xz or zstd form,
// nothing for the others. The program sees the trusted PATH and nothing else of
// this process's environment.
func For(f unpack.Format) ([]unpack.Option, error) {
	kind, name := program(f)
	if name == "" {
		return nil, nil
	}
	path, err := systemPath(name)
	if errors.Is(err, systembin.ErrNotFound) {
		return nil, weburl.Fixed(fmt.Sprintf("the file is packed with %s, and this server does not have that program; Debian's package %s brings it", name, debianPackage[name]), err)
	}
	if err != nil {
		return nil, fmt.Errorf("%s: %w", name, err)
	}
	return []unpack.Option{unpack.Command(kind, path, []string{"PATH=" + systembin.SearchPath()})}, nil
}

// program returns the compression of f that a program of the system reads and
// that program's name, "" for none.
func program(f unpack.Format) (kind unpack.Format, name string) {
	switch f {
	case unpack.Xz, unpack.TarXz:
		return unpack.Xz, "xz"
	case unpack.Zstd, unpack.TarZstd:
		return unpack.Zstd, "zstd"
	default:
		return f, ""
	}
}

// Failure is err, with which unpacking a download in format f ended, with what
// unpack leaves out: the program it speaks of, the limit's value and that its
// source is the downloaded file.
func Failure(f unpack.Format, err error) error {
	over, crossed := errors.AsType[*unpack.LimitError](err)
	switch _, name := program(f); {
	case crossed:
		return fmt.Errorf("%w of %d", err, over.At)
	case errors.Is(err, unpack.ErrProgram):
		return fmt.Errorf("%s: %w", name, err)
	case errors.Is(err, unpack.ErrSource):
		return fmt.Errorf("the downloaded file: %w", err)
	}
	return err
}
