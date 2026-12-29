// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

//go:build !windows

package backup

import "os"

// mkdirPrivate makes a directory that only the user can reach.
func mkdirPrivate(dir string) error {
	return os.Mkdir(dir, 0o700)
}
