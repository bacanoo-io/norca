// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package store

import (
	"os"

	"golang.org/x/sys/unix"
)

// spaceOf returns the space of the file system that has this directory. What the
// file system keeps for root does not count, because the user of the VMs is not
// root.
func spaceOf(dir string) (fileSystem, error) {
	var at unix.Stat_t
	if err := unix.Stat(dir, &at); err != nil {
		return fileSystem{}, os.NewSyscallError("stat", err)
	}
	var space unix.Statfs_t
	if err := unix.Statfs(dir, &space); err != nil {
		return fileSystem{}, os.NewSyscallError("statfs", err)
	}
	block := int64(space.Frsize) //nolint:unconvert // smaller on other platforms
	if block == 0 {
		block = int64(space.Bsize) //nolint:unconvert // smaller on other platforms
	}
	return fileSystem{
		id:    uint64(at.Dev), //nolint:unconvert // smaller on other platforms
		total: int64(space.Blocks-space.Bfree+space.Bavail) * block,
		free:  int64(space.Bavail) * block,
	}, nil
}
