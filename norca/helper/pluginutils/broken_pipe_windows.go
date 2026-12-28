// Copyright (c) 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

//go:build windows

package pluginutils

// IgnoreBrokenPipe does nothing: Windows has no SIGPIPE.
func IgnoreBrokenPipe() {}
