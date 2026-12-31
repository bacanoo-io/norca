// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

//go:build !linux

package store

import "os"

// isMount: VMs run on Linux only. The tests say themselves what a mount is.
func isMount(*os.File) (bool, error) { return false, nil }
