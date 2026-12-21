// Package verdict lets the engine class a failure once while it keeps a cause
// it did not build, such as an app's forge reader error: the engine's own
// reads of its errors (the HTTP answer, a job's error code, a log reason)
// take that class and never read the cause again, while errors.Is and
// errors.As still reach the cause.
package verdict

import (
	"reflect"
	"syscall"
)

// Class is the class the engine decided for a failure: one of its sentinels,
// or none.
type Class struct{ mark error }

// Mark is the Class mark names; nil names none.
func Mark(mark error) Class { return Class{mark} }

// Decided is a failure the engine classed itself. Only this module can
// implement it, since Class is internal to it.
type Decided interface {
	error
	Class() Class
}

// Walk visits err's tree depth first, in the order errors.Is and errors.As
// visit it, skipping nil children of a join. visit's stop ends the walk, and
// Walk reports it; its skip leaves the node's children unread.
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
				if e != nil && Walk(e, visit) {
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

// Is is errors.Is(err, target), except that a Decided node answers by its
// Class alone and nothing under it is read.
func Is(err, target error) bool {
	if err == nil || target == nil {
		return err == target
	}
	canEqual := reflect.TypeOf(target).Comparable()
	return Walk(err, func(node error) (stop, skip bool) {
		if d, ok := node.(Decided); ok {
			return canEqual && d.Class().mark == target, true
		}
		is, ok := node.(interface{ Is(error) bool })
		return canEqual && node == target || ok && is.Is(target), false
	})
}

// AsType is errors.AsType[E](err), except that nothing under a Decided node
// is read.
func AsType[E error](err error) (E, bool) {
	var got, slot E
	found := Walk(err, func(node error) (stop, skip bool) {
		if e, ok := node.(E); ok {
			got = e
			return true, false
		}
		if _, ok := node.(Decided); ok {
			return false, true
		}
		if as, ok := node.(interface{ As(any) bool }); ok && as.As(&slot) {
			got = slot
			return true, false
		}
		return false, false
	})
	return got, found
}

// Reason is the operating system's text for the first syscall.Errno on err's
// tree, as AsType finds it, or "": never err's own text, which can carry a
// path, a host or a credential.
func Reason(err error) string {
	if errno, ok := AsType[syscall.Errno](err); ok {
		return errno.Error()
	}
	return ""
}
