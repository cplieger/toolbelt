// Package decompressor finds the image's own xz and zstd for an unpacking.
package decompressor

import (
	"fmt"

	"github.com/cplieger/go/core/systembin"
	"github.com/cplieger/go/unpack"
)

// MaxDict is the dictionary an xz or zstd download may use. zstd --ultra needs
// 128 MiB and xz -9 64 MiB; the program takes this much only when the file asks.
const MaxDict = 1 << 30

// systemPath is a variable so a test can point it at a stub.
var systemPath = systembin.Path

// For returns what unpack needs to read f: the program for an xz or zstd form,
// nothing for the others. The program sees the trusted PATH and nothing else of
// this process's environment.
func For(f unpack.Format) ([]unpack.Option, error) {
	var name string
	switch f {
	case unpack.Xz, unpack.TarXz:
		f, name = unpack.Xz, "xz"
	case unpack.Zstd, unpack.TarZstd:
		f, name = unpack.Zstd, "zstd"
	default:
		return nil, nil
	}
	path, err := systemPath(name)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", name, err)
	}
	return []unpack.Option{unpack.Command(f, path, []string{"PATH=" + systembin.SearchPath()})}, nil
}
