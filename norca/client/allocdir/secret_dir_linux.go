// Copyright (c) 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package allocdir

import (
	"path/filepath"
	"syscall"

	"github.com/bacanoo-io/norca/norca/helper/taskfs"
	"golang.org/x/sys/unix"
)

// secretDirMounted reports whether the tmpfs of a secrets or private
// directory is mounted; a restart of the host takes it. Without root no tmpfs
// is mounted, and the plain directory keeps what it holds.
func secretDirMounted(dir string) bool {
	if unix.Geteuid() != 0 {
		return true
	}
	mounted, err := onOwnFileSystem(taskfs.AllocDirOf(dir), dir)
	return err == nil && mounted
}

// onOwnFileSystem returns whether something else than the file system of its parent is
// mounted on dir, a directory below base. The kernel is asked, since a task can write
// everything that is in the directory.
func onOwnFileSystem(base, dir string) (bool, error) {
	parent, err := taskfs.OpenDir(base, filepath.Dir(dir))
	if err != nil {
		return false, err
	}
	defer parent.Close()
	opened, err := parent.OpenDir(filepath.Base(dir))
	if err != nil {
		return false, err
	}
	defer opened.Close()

	parentInfo, err := parent.Stat()
	if err != nil {
		return false, err
	}
	info, err := opened.Stat()
	if err != nil {
		return false, err
	}
	return info.Sys().(*syscall.Stat_t).Dev != parentInfo.Sys().(*syscall.Stat_t).Dev, nil
}
