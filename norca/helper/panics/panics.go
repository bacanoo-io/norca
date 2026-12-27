// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

// Package panics turns a panic into an error where one broken piece of work must not
// end the server: a request, or a pass of a background loop of the leader. The process
// still ends where the state itself may be wrong: when an entry of the Raft log or a plan
// is applied.
package panics

import (
	"errors"
	"fmt"
	"runtime"
	"runtime/debug"

	"github.com/hashicorp/go-hclog"
	metrics "github.com/hashicorp/go-metrics"
)

// ErrPass is the error of a pass that panicked.
var ErrPass = errors.New("internal error: the pass panicked, see the log of the server")

// Pass runs one pass of a background loop of the leader and returns its error, ErrPass
// when it panicked. Without it the panic ends the server, and then each new leader, which
// makes the same pass over the same state.
//
// It fits a pass that reads the state and writes through Raft, so that the next one can
// start over. What the pass holds must be released by defer, and what it remembers must be
// whole or be dropped. A panic in a goroutine that the pass starts is not caught. The
// caller waits before the next pass, as after an error.
func Pass(logger hclog.Logger, loop string, pass func() error) (err error) {
	defer func() {
		if r := recover(); r != nil {
			Log(logger, "recovered a panic of a pass of a leader loop", r, "loop", loop)
			metrics.IncrCounterWithLabels([]string{"server", "leader", "pass_panics"}, 1,
				[]metrics.Label{{Name: "loop", Value: loop}})
			err = ErrPass
		}
	}()
	return pass()
}

// Log logs a recovered panic with its stack, and args as the other fields. It is called in
// the deferred function that recovered. The value of the panic is logged only when it is an
// error of the Go runtime, such as a nil pointer: another one may hold a sensitive value.
func Log(logger hclog.Logger, msg string, value any, args ...any) {
	what := fmt.Sprintf("panic of type %T", value)
	if err, ok := value.(error); ok {
		var runtimeErr runtime.Error
		if errors.As(err, &runtimeErr) {
			what = runtimeErr.Error()
		}
	}
	logger.Error(msg, append(args, "error", what, "stack_trace", string(debug.Stack()))...)
}
