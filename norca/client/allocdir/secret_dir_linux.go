// Copyright (c) 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package allocdir

import (
	"os"
	"path/filepath"

	"golang.org/x/sys/unix"
)

// secretDirMounted reports whether the tmpfs of a secrets or private
// directory is mounted: its marker is on the tmpfs, so it is gone when the
// tmpfs is (a restart of the host). Without root no tmpfs is mounted, and
// the plain directory keeps what it holds.
func secretDirMounted(dir string) bool {
	if unix.Geteuid() != 0 {
		return true
	}
	_, err := os.Stat(filepath.Join(dir, secretMarker))
	return err == nil
}
