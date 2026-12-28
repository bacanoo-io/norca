// Copyright (c) 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

//go:build !windows

package pluginutils

import (
	"os/signal"
	"syscall"
)

// IgnoreBrokenPipe keeps a plugin process alive when the reader of its stdout or stderr
// is gone. Call it before the plugin is served, in a plugin that lives on without the
// agent that started it. That agent reads them. After it restarts nobody does, and the
// next line that the plugin logs would end it with SIGPIPE. The write fails with EPIPE
// instead.
func IgnoreBrokenPipe() {
	signal.Ignore(syscall.SIGPIPE)
}
