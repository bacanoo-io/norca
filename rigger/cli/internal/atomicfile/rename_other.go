// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

//go:build !windows

package atomicfile

import "os"

// rename renames oldpath over newpath: a file that another process has
// open is replaced, the process keeps reading the old one.
func rename(oldpath, newpath string) error { return os.Rename(oldpath, newpath) }
