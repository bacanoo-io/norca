// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

//go:build !unix && !windows

package filelock

import "os"

// lockFile is no lock where the platform has none the program uses: the
// lock of the process (the callers have one) is all there is.
func lockFile(*os.File) error { return nil }

func unlockFile(*os.File) error { return nil }
