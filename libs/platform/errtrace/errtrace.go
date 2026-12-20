// Package errtrace attaches a call stack to an error at the point where it
// is first wrapped, so unexpected failures can be logged with a traceback.
package errtrace

import (
	"errors"
	"fmt"
	"runtime"
	"strings"
)

type traced struct {
	err   error
	stack []uintptr
}

func (t *traced) Error() string { return t.err.Error() }
func (t *traced) Unwrap() error { return t.err }

// Wrap records the caller's stack. Wrapping an already traced error keeps
// the original (deepest) stack.
func Wrap(err error) error {
	if err == nil {
		return nil
	}
	var t *traced
	if errors.As(err, &t) {
		return err
	}
	pcs := make([]uintptr, 48)
	n := runtime.Callers(2, pcs)
	return &traced{err: err, stack: pcs[:n]}
}

// Errorf is fmt.Errorf followed by Wrap.
func Errorf(format string, args ...any) error {
	err := fmt.Errorf(format, args...)
	var t *traced
	if errors.As(err, &t) {
		return err
	}
	pcs := make([]uintptr, 48)
	n := runtime.Callers(2, pcs)
	return &traced{err: err, stack: pcs[:n]}
}

// Stack renders the recorded stack in the same layout as a Go panic trace.
// If the error carries no stack, fallback is returned.
func Stack(err error, fallback string) string {
	var t *traced
	if !errors.As(err, &t) {
		return fallback
	}
	var b strings.Builder
	b.WriteString("error: ")
	b.WriteString(err.Error())
	b.WriteString("\n\n")
	frames := runtime.CallersFrames(t.stack)
	for {
		f, more := frames.Next()
		fmt.Fprintf(&b, "%s()\n\t%s:%d\n", f.Function, f.File, f.Line)
		if !more {
			break
		}
	}
	return b.String()
}

// TypeName returns the concrete type of the innermost wrapped error, which
// plays the role of an exception class name in logs.
func TypeName(err error) string {
	for {
		next := errors.Unwrap(err)
		if next == nil {
			break
		}
		err = next
	}
	return fmt.Sprintf("%T", err)
}
