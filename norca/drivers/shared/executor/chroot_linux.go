// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package executor

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"

	"github.com/bacanoo-io/norca/norca/plugins/drivers"
	securejoin "github.com/cyphar/filepath-securejoin"
	lconfigs "github.com/opencontainers/runc/libcontainer/configs"
	"golang.org/x/sys/unix"
)

// chrootMounts returns the mounts that give the task the files of the host.
//
// They are read only, so that not even root in the task changes a file of the host. A
// program there gets no rights of its own from its file: sudo of the host would
// otherwise make root of a task that must not be root. Devices cannot be opened. A
// mount does not have what the host has mounted below its source, which could be
// written: the client gives a mount for that.
func chrootMounts(mounts []*drivers.MountConfig) []*lconfigs.Mount {
	var out []*lconfigs.Mount
	for _, m := range mounts {
		if !m.Chroot {
			continue
		}
		mount := &lconfigs.Mount{
			Source:           m.HostPath,
			Destination:      m.TaskPath,
			Device:           "bind",
			Flags:            unix.MS_BIND | unix.MS_RDONLY | unix.MS_NOSUID | unix.MS_NODEV,
			PropagationFlags: []int{unix.MS_PRIVATE | unix.MS_REC},
		}
		if m.HostPath == "" { // hides what is there
			mount.Source, mount.Device, mount.Data = "tmpfs", "tmpfs", "mode=555,size=4k"
			mount.Flags = unix.MS_RDONLY | unix.MS_NOSUID | unix.MS_NODEV | unix.MS_NOEXEC
		}
		out = append(out, mount)
	}
	return out
}

// chrootOf returns the last mount of the chroot, and so the deepest, that has the path of
// the task, and the path below its source. It returns nil when none has it.
func chrootOf(mounts []*drivers.MountConfig, path string) (*drivers.MountConfig, string) {
	var found *drivers.MountConfig
	var below string
	for _, m := range mounts {
		if rel, err := filepath.Rel(m.TaskPath, path); m.Chroot && err == nil && filepath.IsLocal(rel) {
			found, below = m, rel
		}
	}
	return found, below
}

// chrootFile returns the path on the host of a file that the task has at path. Links are
// resolved as the task sees them, so none leads out of its root.
func chrootFile(command *ExecCommand, path string) (string, error) {
	root := command.TaskDir
	if m, rel := chrootOf(command.Mounts, path); m != nil && m.HostPath != "" {
		if rel == "." {
			return m.HostPath, nil
		}
		root, path = m.HostPath, rel
	}
	return securejoin.SecureJoin(root, path)
}

// checkChroot refuses what the read-only mounts of the chroot do not allow, before the
// task starts: a file that was put into the directory of the task where a mount will
// hide it, as by a template, and a mount at a path that the host does not have.
func checkChroot(command *ExecCommand) error {
	taskDir, err := os.OpenRoot(command.TaskDir)
	if err != nil {
		return err
	}
	defer taskDir.Close()

	for _, m := range command.Mounts {
		if m.Chroot {
			hidden, err := hiddenFile(taskDir, m.TaskPath)
			if err != nil {
				return fmt.Errorf("failed to look into the directory of the task at %s: %w", m.TaskPath, err)
			}
			if hidden != "" {
				return fmt.Errorf("the task would not see its file %s: %s is a read-only mount of the node (chroot_env of the client); "+
					"use a destination outside of it, as local/", hidden, m.TaskPath)
			}
			continue
		}
		path := filepath.Join("/", m.TaskPath)
		root, rel := chrootOf(command.Mounts, path)
		if root == nil || rel == "." {
			continue
		}
		if _, err := os.Lstat(filepath.Join(root.HostPath, rel)); errors.Is(err, fs.ErrNotExist) {
			return fmt.Errorf("nothing can be mounted at %s: %s is a read-only mount of the node (chroot_env of the client), "+
				"and the node has no such path; use another destination", path, root.TaskPath)
		}
	}
	return nil
}

// hiddenFile returns a file of the task at or below path, or "" when there is none. The
// mount of a single file leaves an empty file in its place, which is none.
func hiddenFile(taskDir *os.Root, path string) (string, error) {
	rel, err := filepath.Rel("/", path)
	if err != nil {
		return "", err
	}
	info, err := taskDir.Lstat(rel)
	switch {
	case errors.Is(err, fs.ErrNotExist):
		return "", nil
	case err != nil:
		return "", err
	case info.Mode().IsRegular() && info.Size() == 0:
		return "", nil
	case !info.IsDir():
		return path, nil
	}

	found := ""
	err = fs.WalkDir(taskDir.FS(), rel, func(p string, entry fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if !entry.IsDir() {
			found = filepath.Join("/", p)
			return fs.SkipAll
		}
		return nil
	})
	return found, err
}
