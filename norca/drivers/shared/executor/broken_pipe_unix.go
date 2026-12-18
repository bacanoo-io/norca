// Copyright (c) 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

//go:build !windows

package executor

import (
	"os/signal"
	"syscall"
)

// ignoreBrokenPipe keeps the executor process alive when the reader of its
// stdout or stderr is gone. The agent that started the executor reads them;
// after the agent restarts, nobody does, and a write to them would end the
// executor with SIGPIPE, and so leave its task without an executor. The
// write fails with EPIPE instead.
func ignoreBrokenPipe() {
	signal.Ignore(syscall.SIGPIPE)
}
