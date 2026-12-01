// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

//go:build !windows

package fetch

// whileBusy runs op once: a rename over a file another process has open
// replaces it, and the reader keeps the old one.
func whileBusy(op func() error) error { return op() }
