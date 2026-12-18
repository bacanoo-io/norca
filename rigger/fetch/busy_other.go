// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

//go:build !windows

package fetch

import (
	"os"
	"path/filepath"
)

// whileBusy runs op once: a rename over a file another process has open
// replaces it, and the reader keeps the old one.
func whileBusy(op func() error) error { return op() }

// openShared opens name for reading. Outside Windows an open file never
// stops a rename over it.
func openShared(name string) (*os.File, error) { return os.Open(filepath.Clean(name)) }

// renameReplace renames the file from to the name to: outside Windows a
// rename replaces the file there even while a reader holds it, and the
// reader keeps the old file.
func renameReplace(from, to string) error { return os.Rename(from, to) }
