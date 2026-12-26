// Copyright (c) 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package allocdir

import (
	"github.com/bacanoo-io/norca/norca/helper/taskfs"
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
	opened, err := taskfs.OpenDir(taskfs.AllocDirOf(dir), dir)
	if err != nil {
		return false
	}
	defer opened.Close()
	_, err = opened.Lstat(secretMarker)
	return err == nil
}
