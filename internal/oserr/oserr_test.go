package oserr

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"

	"github.com/cplieger/go/core/filesafe"
)

const marker = "MARKER"

// noPath fails t when err's text names the marked path or errors.As still
// reaches a path error or a filesafe refusal's name.
func noPath(t *testing.T, err error) {
	t.Helper()
	if strings.Contains(err.Error(), marker) {
		t.Errorf("text names the path: %q", err)
	}
	if _, ok := errors.AsType[*fs.PathError](err); ok {
		t.Errorf("errors.As reaches a *fs.PathError: %q", err)
	}
	if name, ok := filesafe.FailedName(err); ok {
		t.Errorf("filesafe.FailedName reaches %q", name)
	}
}

func TestReduceNil(t *testing.T) {
	if err := Reduce(nil); err != nil {
		t.Fatalf("Reduce(nil) = %v", err)
	}
}

func TestReduceKeepsAnErrorWithNoPath(t *testing.T) {
	plain := errors.New("plain")
	if got := Reduce(plain); got != plain {
		t.Fatalf("Reduce(plain) = %v, want the same error", got)
	}
}

func TestReducePathErrorToItsErrno(t *testing.T) {
	sentinel := errors.New("a class above the path error")
	err := Failure("open the thing", fmt.Errorf("%w: %w", sentinel, &fs.PathError{Op: "open", Path: "/srv/" + marker + "/x", Err: syscall.EACCES}))
	noPath(t, err)
	if got, want := err.Error(), "open the thing: permission denied"; got != want {
		t.Errorf("text = %q, want %q", got, want)
	}
	if !errors.Is(err, syscall.EACCES) || !errors.Is(err, fs.ErrPermission) || !errors.Is(err, sentinel) {
		t.Errorf("errors.Is lost the errno or the class above it: %v", err)
	}
	if errno, ok := errors.AsType[syscall.Errno](err); !ok || errno != syscall.EACCES {
		t.Errorf("errors.As reaches errno %v, %v; want EACCES, the one value a log reason reads", errno, ok)
	}
}

func TestReduceFilesafeRefusalKeepsItsTextAndMatches(t *testing.T) {
	dir := filepath.Join(t.TempDir(), marker)
	if err := os.Mkdir(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	cases := map[string]struct {
		path string
		want error
	}{
		"not a regular file, no errno": {dir, filesafe.ErrNotRegular},
		"wraps a path error":           {filepath.Join(dir, "absent"), fs.ErrNotExist},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			_, raw := filesafe.ReadBounded(t.Context(), tc.path, 16)
			if _, named := filesafe.FailedName(raw); !named {
				t.Fatalf("precondition: filesafe returned no named refusal: %v", raw)
			}
			err := Reduce(raw)
			noPath(t, err)
			if err.Error() != raw.Error() {
				t.Errorf("text = %q, want filesafe's own %q", err, raw)
			}
			if !errors.Is(err, tc.want) {
				t.Errorf("errors.Is(%v) = false for %q", tc.want, err)
			}
		})
	}
}

// TestReduceRendersOnlyTheFailureItChose pins that a tree joining a filesafe
// refusal with a raw path error elsewhere renders the refusal's own text
// alone, unwraps to that refusal's errno, and still matches both branches.
func TestReduceRendersOnlyTheFailureItChose(t *testing.T) {
	dir := filepath.Join(t.TempDir(), marker)
	_, refusal := filesafe.ReadBounded(t.Context(), filepath.Join(dir, "absent"), 16)
	if _, named := filesafe.FailedName(refusal); !named {
		t.Fatalf("precondition: filesafe returned no named refusal: %v", refusal)
	}
	sibling := &os.LinkError{Op: "rename", Old: dir + "/a", New: dir + "/b", Err: syscall.EXDEV}
	err := Reduce(errors.Join(sibling, refusal))
	noPath(t, err)
	if err.Error() != refusal.Error() {
		t.Errorf("text = %q, want the refusal's own %q", err, refusal)
	}
	if !errors.Is(err, fs.ErrNotExist) || !errors.Is(err, syscall.EXDEV) {
		t.Errorf("errors.Is lost a branch: %v", err)
	}
	if errno, ok := errors.AsType[syscall.Errno](err); !ok || errno != syscall.ENOENT {
		t.Errorf("errors.As reaches errno %v, %v; want the rendered refusal's ENOENT", errno, ok)
	}
	if _, ok := errors.AsType[*os.LinkError](err); ok {
		t.Errorf("errors.As reaches the sibling's *os.LinkError through %q", err)
	}
}
