package verdict

import (
	"errors"
	"fmt"
	"syscall"
	"testing"
)

var (
	errMark  = errors.New("mark")
	errOther = errors.New("other")
)

// decided is a Decided whose cause must never be read.
type decided struct {
	mark  error
	cause error
}

func (d decided) Error() string { return "decided" }
func (d decided) Class() Class  { return Mark(d.mark) }
func (d decided) Unwrap() error { return d.cause }

// typed is an error type an AsType caller looks for.
type typed struct{ name string }

func (e *typed) Error() string { return e.name }

// isOnly matches target through an Is method alone.
type isOnly struct{ target error }

func (isOnly) Error() string          { return "is only" }
func (e isOnly) Is(target error) bool { return target == e.target }

func TestIs_ADecidedNodeAnswersByItsMark(t *testing.T) {
	for name, tc := range map[string]struct {
		err  error
		want bool
	}{
		"the mark":                      {err: decided{mark: errMark}, want: true},
		"no mark over the target":       {err: decided{cause: errMark}},
		"another mark over the target":  {err: decided{mark: errOther, cause: errMark}},
		"the mark, wrapped":             {err: fmt.Errorf("op: %w", decided{mark: errMark}), want: true},
		"a sibling after a no-mark one": {err: errors.Join(decided{cause: errOther}, errMark), want: true},
		"plain, as errors.Is":           {err: fmt.Errorf("op: %w", errMark), want: true},
		"through an Is method":          {err: isOnly{errMark}, want: true},
		"absent":                        {err: errOther},
		"nil":                           {},
	} {
		if got := Is(tc.err, errMark); got != tc.want {
			t.Errorf("%s: Is = %v, want %v", name, got, tc.want)
		}
	}
	if !Is(nil, nil) || Is(errMark, nil) || Is(decided{}, nil) {
		t.Error("Is with a nil target differs from errors.Is")
	}
	if Is(sliceError{"a"}, sliceError{"a"}) {
		t.Error("Is compared an incomparable target, which errors.Is never does")
	}
}

// sliceError is an error type whose values cannot be compared.
type sliceError []string

func (e sliceError) Error() string { return e[0] }

// asWrites writes a candidate and declines it.
type asWrites struct{}

func (asWrites) Error() string { return "writes" }

func (asWrites) As(target any) bool {
	if p, ok := target.(**typed); ok {
		*p = &typed{name: "written"}
	}
	return false
}

func TestReason_ReadsNothingUnderADecidedNode(t *testing.T) {
	for name, tc := range map[string]struct {
		err  error
		want string
	}{
		"an errno":               {err: fmt.Errorf("op: %w", syscall.ENOENT), want: syscall.ENOENT.Error()},
		"under a decided node":   {err: decided{cause: syscall.ENOENT}},
		"none":                   {err: errOther},
		"a sibling of a decided": {err: errors.Join(decided{cause: syscall.EACCES}, syscall.ENOENT), want: syscall.ENOENT.Error()},
	} {
		if got := Reason(tc.err); got != tc.want {
			t.Errorf("%s: Reason = %q, want %q", name, got, tc.want)
		}
	}
}

func TestAsType_ReadsNothingUnderADecidedNode(t *testing.T) {
	want := &typed{name: "wanted"}
	for name, tc := range map[string]struct {
		err  error
		want *typed
	}{
		"bare":                           {err: want, want: want},
		"wrapped":                        {err: fmt.Errorf("op: %w", want), want: want},
		"under a decided node":           {err: decided{cause: want}},
		"a sibling of a decided one":     {err: errors.Join(decided{cause: &typed{name: "hidden"}}, want), want: want},
		"absent":                         {err: errOther},
		"a declined write":               {err: asWrites{}},
		"a match after a declined write": {err: errors.Join(asWrites{}, want), want: want},
	} {
		got, ok := AsType[*typed](tc.err)
		if got != tc.want || ok != (tc.want != nil) {
			t.Errorf("%s: AsType = %v, %v; want %v", name, got, ok, tc.want)
		}
	}
}
