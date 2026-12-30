package decompressor

import (
	"errors"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/cplieger/go/core/systembin"
	"github.com/cplieger/go/unpack"
)

// TestForRunsTheSystemsProgram: each compressed form is read with its own
// program, which sees none of this process's environment.
func TestForRunsTheSystemsProgram(t *testing.T) {
	t.Setenv("GH_TOKEN", "sentinel-token")
	dir := t.TempDir()
	prev := systemPath
	systemPath = func(name string) (string, error) { return filepath.Join(dir, name), nil }
	t.Cleanup(func() { systemPath = prev })
	// The fakes say what they are and what they see, and take their input whole.
	for _, name := range []string{"xz", "zstd"} {
		script := "#!/bin/sh\n/bin/cat > /dev/null\necho " + name + "\n/usr/bin/env\n"
		if err := os.WriteFile(filepath.Join(dir, name), []byte(script), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	for f, program := range map[unpack.Format]string{unpack.Xz: "xz", unpack.Zstd: "zstd"} {
		with, err := For(f)
		if err != nil {
			t.Fatalf("For(%s) = %v", program, err)
		}
		r, err := unpack.Decompress(t.Context(), strings.NewReader("in"), f, 1<<20, MaxDict, with...)
		if err != nil {
			t.Fatalf("Decompress(%s) = %v", program, err)
		}
		got, err := io.ReadAll(r)
		if err != nil {
			t.Fatalf("read %s: %v", program, err)
		}
		// PWD is the shell's own, and unpack gives xz its memory limit in XZ_ variables.
		lines := slices.DeleteFunc(strings.Split(strings.TrimSpace(string(got)), "\n"), func(l string) bool {
			return strings.HasPrefix(l, "PWD=") || strings.HasPrefix(l, "XZ_")
		})
		if want := []string{program, "PATH=" + systembin.SearchPath()}; !slices.Equal(lines, want) {
			t.Errorf("%s ran as %q, want %q", program, lines, want)
		}
	}
}

func TestFailureSaysWhatUnpackLeavesOut(t *testing.T) {
	limit := &unpack.LimitError{Limit: unpack.MaxEntries, At: 250_000}
	other := errors.New("unpack: entry 1: device entries are refused")
	for want, tc := range map[string]struct {
		err error
		f   unpack.Format
	}{
		"unpack: input exceeds max_entries of 250000":                             {limit, unpack.Zip},
		"xz: unpack: the program that reads this format did not run to its end":   {unpack.ErrProgram, unpack.TarXz},
		"zstd: unpack: the program that reads this format did not run to its end": {unpack.ErrProgram, unpack.Zstd},
		"the downloaded file: unpack: the source could not be read":               {unpack.ErrSource, unpack.TarGz},
		"unpack: entry 1: device entries are refused":                             {other, unpack.TarGz},
	} {
		if got := Failure(tc.f, tc.err); got.Error() != want || !errors.Is(got, tc.err) {
			t.Errorf("Failure(%v) = %q, want %q", tc.err, got, want)
		}
	}
	if err := Failure(unpack.TarXz, nil); err != nil {
		t.Errorf("Failure(nil) = %v", err)
	}
}

func TestForNamesAMissingProgram(t *testing.T) {
	prev := systemPath
	systemPath = func(string) (string, error) { return "", systembin.ErrNotFound }
	t.Cleanup(func() { systemPath = prev })
	for f, want := range map[unpack.Format]string{
		unpack.TarXz: "the file is packed with xz, and this server has no such program in /usr/bin or /bin; Debian's package xz-utils brings it",
		unpack.Zstd:  "the file is packed with zstd, and this server has no such program in /usr/bin or /bin; Debian's package zstd brings it",
	} {
		if _, err := For(f); !errors.Is(err, systembin.ErrNotFound) || err.Error() != want {
			t.Errorf("For(%d) = %v, want %q", f, err, want)
		}
	}
	for _, f := range []unpack.Format{unpack.Zip, unpack.TarGz, unpack.Bz2, unpack.Raw} {
		if with, err := For(f); err != nil || with != nil {
			t.Errorf("For(%d) = %v, %v, want nothing: unpack reads it itself", f, with, err)
		}
	}
}
