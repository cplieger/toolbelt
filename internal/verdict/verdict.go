// Package verdict lets the engine class a failure once while it keeps a cause
// it did not build, such as an app's forge reader error: the engine's own
// projections (the HTTP answer, a job's error code) read that class and never
// the cause again, while errors.Is and errors.As still reach the cause.
package verdict

// Decided is a failure the engine classed itself. Mark is that class: one of
// the engine's sentinels, or nil for none.
type Decided interface {
	error
	Mark() error
}

// Walk visits err's tree depth first, in the order errors.Is and errors.As
// visit it. visit's stop ends the walk, and Walk reports it; its skip leaves
// the node's children unread.
func Walk(err error, visit func(node error) (stop, skip bool)) bool {
	for err != nil {
		if stop, skip := visit(err); stop || skip {
			return stop
		}
		switch u := err.(type) {
		case interface{ Unwrap() error }:
			err = u.Unwrap()
		case interface{ Unwrap() []error }:
			for _, e := range u.Unwrap() {
				if Walk(e, visit) {
					return true
				}
			}
			return false
		default:
			return false
		}
	}
	return false
}

// Is reports whether err's tree holds target, a comparable sentinel, as
// errors.Is does, except that a Decided node answers by its Mark alone and
// nothing under it is read.
func Is(err, target error) bool {
	return Walk(err, func(node error) (stop, skip bool) {
		if d, ok := node.(Decided); ok {
			return d.Mark() == target, true
		}
		is, ok := node.(interface{ Is(error) bool })
		return node == target || ok && is.Is(target), false
	})
}

// AsType is errors.AsType[E](err), except that nothing under a Decided node
// is read.
func AsType[E error](err error) (E, bool) {
	var target E
	found := Walk(err, func(node error) (stop, skip bool) {
		if e, ok := node.(E); ok {
			target = e
			return true, false
		}
		if _, ok := node.(Decided); ok {
			return false, true
		}
		as, ok := node.(interface{ As(any) bool })
		return ok && as.As(&target), false
	})
	return target, found
}
