// Copyright (c) HashiCorp, Inc.
// Modifications Copyright (c) 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package allocdir

import (
	"fmt"
	"os"
	"path/filepath"
	"syscall"

	"github.com/bacanoo-io/norca/norca/helper/taskfs"
	"golang.org/x/sys/unix"
)

const (
	// secretDirTmpfsSize is the size of the tmpfs per task in MBs
	secretDirTmpfsSize = 1

	// secretMarker is the filename of the marker created so Nomad doesn't
	// try to mount the secrets tmpfs more than once
	secretMarker = ".nomad-mount"
)

// linkDir bind mounts src to dst as Linux doesn't support hardlinking
// directories.
func linkDir(src, dst string) error {
	// dst is in the directory of a task: no link is followed there, and the mount
	// is on the opened directory (Norca).
	base := taskfs.AllocDirOf(dst)
	from, err := taskfs.OpenDir(base, src)
	if err != nil {
		return err
	}
	defer from.Close()
	to, err := taskfs.MkdirAll(base, dst, 0777)
	if err != nil {
		return err
	}
	defer to.Close()

	return from.WithPath(func(src string) error {
		return to.WithPath(func(dst string) error {
			return syscall.Mount(src, dst, "", syscall.MS_BIND, "")
		})
	})
}

// unlinkDir unmounts a bind mounted directory as Linux doesn't support
// hardlinking directories. If the dir is already unmounted no error is
// returned. A link in place of dir counts as unmounted: it may lead to a mount of
// the host (Norca).
func unlinkDir(dir string) error {
	if err := unix.Unmount(dir, unix.UMOUNT_NOFOLLOW); err != nil {
		if err != syscall.EINVAL {
			return err
		}
	}
	return nil
}

// createSecretDir creates the secrets dir folder at the given path using a
// tmpfs
func createSecretDir(dir string) error {
	base := taskfs.AllocDirOf(dir)
	opened, err := taskfs.MkdirAll(base, dir, 0777)
	if err != nil {
		return err
	}
	defer opened.Close()

	// Only mount the tmpfs if we are root
	if unix.Geteuid() != 0 {
		return nil
	}

	// Check for marker file and skip mounting if it exists
	if _, err := opened.Lstat(secretMarker); err == nil {
		return nil
	}

	flags := uintptr(syscall.MS_NOEXEC)
	options := fmt.Sprintf("size=%dm", secretDirTmpfsSize)
	err = opened.WithPath(func(path string) error {
		return syscall.Mount("tmpfs", path, "tmpfs", flags, options)
	})
	if err != nil {
		return os.NewSyscallError("mount", err)
	}

	// Create the marker file so we don't try to mount more than once. The
	// directory opened above is the one below the tmpfs.
	f, err := taskfs.OpenAppend(base, filepath.Join(dir, secretMarker), 0666)
	if err != nil {
		// Hard fail since if this fails something is really wrong
		return err
	}
	return f.Close()
}

// removeSecretDir removes the secrets dir folder
func removeSecretDir(dir string) error {
	if unix.Geteuid() == 0 {
		if err := unlinkDir(dir); err != nil {
			// Ignore invalid path errors
			if err != syscall.ENOENT {
				return os.NewSyscallError("unmount", err)
			}
		}

	}
	return os.RemoveAll(dir)
}
