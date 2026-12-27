// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

// Package chroot turns the chroot_env of the client into the mounts of a task. What a
// task sees of the node are mounts in its own mount namespace: nothing of the node is
// linked or copied into the directory of the task, so no path there leads to a file of
// the node.
package chroot

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/bacanoo-io/norca/norca/client/allocdir"
	"github.com/bacanoo-io/norca/norca/plugins/drivers"
	securejoin "github.com/cyphar/filepath-securejoin"
	"github.com/moby/sys/mountinfo"
)

// Mounts returns the mounts of the entries, which map a file or directory of the node to
// its place in the root of a task: a directory before what is below it. A source that
// does not exist is left out. What the node has mounted below a source is there too, as
// a mount of its own. The directory of the allocations is hidden where a source has it,
// as it holds the files of other tasks, and so are the directories of agentConfig, the
// files and directories with the configuration of the agent, unless others share them.
func Mounts(entries map[string]string, allocDir string, agentConfig []string) ([]*drivers.MountConfig, error) {
	allocDir, err := filepath.EvalSymlinks(allocDir)
	if err != nil {
		return nil, fmt.Errorf("failed to resolve the directory of the allocations: %w", err)
	}
	files, dirs, err := hiddenPaths(agentConfig)
	if err != nil {
		return nil, fmt.Errorf("failed to resolve the configuration of the agent: %w", err)
	}
	dirs = append(dirs, allocDir)

	var mounts []*drivers.MountConfig
	add := func(source, target string) error {
		// The source is a path of the operator: a link there, as /bin often is, is followed.
		source, err := filepath.EvalSymlinks(source)
		if errors.Is(err, fs.ErrNotExist) {
			return nil
		}
		if err != nil {
			return err
		}
		info, err := os.Stat(source)
		if err != nil {
			return err
		}
		if slices.Contains(dirs, source) || slices.Contains(files, source) || !info.IsDir() && !info.Mode().IsRegular() {
			return nil
		}
		mounts = append(mounts, &drivers.MountConfig{TaskPath: target, HostPath: source, Readonly: true, Chroot: true})
		for _, dir := range dirs {
			// What is in another hidden directory is hidden with it, and has no place there.
			inOther := slices.ContainsFunc(dirs, func(other string) bool {
				return other != dir && isBelow(source, other) && isBelow(other, dir)
			})
			if isBelow(source, dir) && !inOther {
				path := filepath.Join(target, strings.TrimPrefix(dir, source))
				mounts = append(mounts, &drivers.MountConfig{TaskPath: path, Readonly: true, Chroot: true})
			}
		}
		return nil
	}

	for source, target := range entries {
		target = filepath.Join("/", target)
		if target != "/" {
			if err := add(source, target); err != nil {
				return nil, fmt.Errorf("failed to add %s to the chroot: %w", source, err)
			}
			continue
		}

		// A whole tree for the root. The root itself stays the directory of the task, and
		// so do the directories that a task has there.
		if dir, err := filepath.EvalSymlinks(source); err == nil && slices.Contains(dirs, dir) {
			continue
		}
		names, err := os.ReadDir(source)
		if errors.Is(err, fs.ErrNotExist) {
			continue
		}
		if err != nil {
			return nil, fmt.Errorf("failed to add %s to the chroot: %w", source, err)
		}
		for _, file := range names {
			if ofTask(file.Name()) {
				continue
			}
			// A link there, as bin to usr/bin, leads to a path of the tree.
			path, err := securejoin.SecureJoin(source, file.Name())
			if err == nil {
				err = add(path, "/"+file.Name())
			}
			if err != nil {
				return nil, fmt.Errorf("failed to add %s to the chroot: %w", filepath.Join(source, file.Name()), err)
			}
		}
	}

	below, err := mountsBelow(mounts, allocDir, dirs, os.Stat)
	if err != nil {
		return nil, fmt.Errorf("failed to read the mounts of the node: %w", err)
	}
	mounts = append(mounts, below...)

	slices.SortFunc(mounts, func(a, b *drivers.MountConfig) int { return strings.Compare(a.TaskPath, b.TaskPath) })
	for i := 1; i < len(mounts); i++ {
		if a, b := mounts[i-1], mounts[i]; a.TaskPath == b.TaskPath && a.HostPath != "" && b.HostPath != "" {
			return nil, fmt.Errorf("the chroot has both %s and %s at %s", a.HostPath, b.HostPath, a.TaskPath)
		}
	}
	return mounts, nil
}

// pseudo are the file systems that show the kernel or its devices, and not files. A task
// has its own of those that it needs.
var pseudo = []string{
	"autofs", "binfmt_misc", "bpf", "cgroup", "cgroup2", "configfs", "debugfs", "devpts", "devtmpfs", "efivarfs",
	"fusectl", "hugetlbfs", "mqueue", "nsfs", "proc", "pstore", "rpc_pipefs", "securityfs", "selinuxfs", "sysfs",
	"tracefs",
}

// mountsBelow returns the mounts for what the node has mounted below the sources: a mount
// of a directory does not have them. Those in a hidden directory below a source are not
// for the task.
func mountsBelow(mounts []*drivers.MountConfig, allocDir string, hidden []string, stat func(string) (os.FileInfo, error)) ([]*drivers.MountConfig, error) {
	infos, err := mountinfo.GetMounts(nil)
	if err != nil {
		return nil, err
	}
	var out []*drivers.MountConfig
	seen := map[string]bool{}
	for _, info := range infos {
		source := info.Mountpoint
		if isBelow(allocDir, source) || seen[source] || slices.Contains(pseudo, info.FSType) {
			continue
		}
		seen[source] = true
		var found []*drivers.MountConfig
		for _, m := range mounts {
			rel, err := filepath.Rel(m.HostPath, source)
			if m.HostPath == "" || err != nil || rel == "." || !filepath.IsLocal(rel) {
				continue
			}
			if slices.ContainsFunc(hidden, func(dir string) bool { return isBelow(m.HostPath, dir) && isBelow(dir, source) }) {
				continue
			}
			target := filepath.Join(m.TaskPath, rel)
			// Another entry of the operator at or above it counts more.
			if slices.ContainsFunc(mounts, func(o *drivers.MountConfig) bool {
				return o != m && isBelow(m.TaskPath, o.TaskPath) && isBelow(o.TaskPath, target)
			}) {
				continue
			}
			found = append(found, &drivers.MountConfig{TaskPath: target, HostPath: source, Readonly: true, Chroot: true})
		}
		if len(found) == 0 {
			continue // and not looked at: that can take forever when its server is away
		}
		// One that another mount of the node covers has no path.
		if info, err := stat(source); err != nil || !info.IsDir() && !info.Mode().IsRegular() {
			continue
		}
		out = append(out, found...)
	}
	return out, nil
}

// isBelow returns whether path is dir or below it.
func isBelow(dir, path string) bool {
	rel, err := filepath.Rel(dir, path)
	return err == nil && filepath.IsLocal(rel)
}

// ofTask returns whether name is a directory that each task has in its root.
func ofTask(name string) bool {
	_, ok := allocdir.TaskDirs[name]
	return ok || slices.Contains([]string{
		allocdir.SharedAllocName, allocdir.TaskLocal, allocdir.TaskSecrets, allocdir.TaskPrivate,
	}, name)
}
