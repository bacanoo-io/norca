// Copyright (c) 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

//go:build !linux

package allocdir

// secretDirMounted reports whether the secrets or private directory is
// mounted. Outside Linux they are plain directories that keep what they hold.
func secretDirMounted(string) bool { return true }
