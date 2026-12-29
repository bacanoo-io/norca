// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

//go:build !windows

package command

import "testing"

// unreachable checks that there is no name for the file that was made in a directory.
func unreachable(t *testing.T, dir string) {
	t.Helper()
	noFiles(t, dir)
}
