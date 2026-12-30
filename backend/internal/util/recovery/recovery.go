// Package recovery keeps a panic in background work from ending the process:
// outside a request nothing else catches one, and the process serves everyone.
package recovery

import (
	"errors"
	"fmt"
	"log/slog"
	"runtime"
	"runtime/debug"
)

// ErrPanicked is what Error returns for a panic.
var ErrPanicked = errors.New("stopped by a panic")

// Log is deferred by background work. A panic in it is logged with its stack
// and goes no further.
func Log(log *slog.Logger, task string) {
	if recovered := recover(); recovered != nil {
		report(log, task, recovered)
	}
}

// Error runs fn, and logs and returns a panic in it as an error, so a loop
// goes on with its next pass.
func Error(log *slog.Logger, task string, fn func() error) (err error) {
	defer func() {
		if recovered := recover(); recovered != nil {
			err = fmt.Errorf("%s %w: %s", task, ErrPanicked, report(log, task, recovered))
		}
	}()
	return fn()
}

// report names the panic: the runtime's own message, else only the type, as
// the value may hold someone's data.
func report(log *slog.Logger, task string, recovered any) string {
	cause := fmt.Sprintf("%T", recovered)
	if fault, ok := recovered.(runtime.Error); ok {
		cause = fault.Error()
	}
	log.Error("Background work panicked", "task", task, "panic", cause, "stack", string(debug.Stack()))
	return cause
}
