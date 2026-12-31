// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package store

import (
	"os"

	"golang.org/x/sys/unix"
)

// isMount says if a directory is the top of a mount.
func isMount(dir *os.File) (bool, error) {
	fd := int(dir.Fd())
	var at unix.Statx_t
	err := unix.Statx(fd, "", unix.AT_EMPTY_PATH, unix.STATX_INO, &at)
	if err == nil && at.Attributes_mask&unix.STATX_ATTR_MOUNT_ROOT != 0 {
		return at.Attributes&unix.STATX_ATTR_MOUNT_ROOT != 0, nil
	}

	// A kernel before 5.8 does not say it. It is seen then by the other file system of
	// the directory above. A directory that is mounted at another place of the same file
	// system is not seen.
	var own, above unix.Stat_t
	if err := unix.Fstat(fd, &own); err != nil {
		return false, os.NewSyscallError("fstat", err)
	}
	if err := unix.Fstatat(fd, "..", &above, 0); err != nil {
		return false, os.NewSyscallError("fstatat", err)
	}
	return own.Dev != above.Dev || own.Ino == above.Ino, nil // "/" is above itself
}
