// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package client

import (
	"path/filepath"

	"github.com/bacanoo-io/norca/norca/client/allocdir"
	"github.com/bacanoo-io/norca/norca/helper/taskfs"
	"github.com/bacanoo-io/norca/norca/helper/users/dynamic"
)

// taskFileDirs are the directories, in that of a task and in the shared one, that tasks and the
// client put files of the task user into.
var taskFileDirs = []string{
	allocdir.TaskLocal, allocdir.TaskSecrets, allocdir.TmpDirName, allocdir.SharedDataDir, allocdir.LogDirName,
}

// avoidOldDynamicUsers tells the pool of dynamic users about the allocations on the disk that
// the client could not restore. The saved state of the others names their users; for these only
// the owners of their files do. It must run before a task starts.
//
// Not all files are looked at, as there may be very many: the first ones in the directories in
// which tasks write are enough to find the user of a task.
func (c *Client) avoidOldDynamicUsers() {
	conf := c.GetConfig()
	if conf.DynamicUserPool == nil {
		return
	}
	runners := c.getAllocRunners()
	for _, allocID := range subdirs(conf.AllocDir, "") {
		if _, restored := runners[allocID]; restored {
			continue
		}
		for _, name := range subdirs(conf.AllocDir, allocID) {
			for _, dir := range taskFileDirs {
				for _, id := range owners(conf.AllocDir, filepath.Join(allocID, name, dir)) {
					conf.DynamicUserPool.Avoid(dynamic.UGID(id))
				}
			}
		}
	}
}

// maxOwnedFiles is how many entries of a directory owners looks at.
const maxOwnedFiles = 100

// owners returns the owners of the first files in a directory below base. It returns none for
// something else than a directory.
func owners(base, path string) []int {
	dir, err := taskfs.OpenDir(base, filepath.Join(base, path))
	if err != nil {
		return nil
	}
	defer func() { _ = dir.Close() }()
	f, err := dir.File()
	if err != nil {
		return nil
	}
	defer func() { _ = f.Close() }()
	names, _ := f.Readdirnames(maxOwnedFiles)
	var ids []int
	for _, name := range names {
		if fi, err := dir.Lstat(name); err == nil {
			uid, _ := taskfs.Owner(fi)
			ids = append(ids, uid)
		}
	}
	return ids
}

// subdirs returns the names of the directories in a directory below base.
func subdirs(base, path string) []string {
	dir, err := taskfs.OpenDir(base, filepath.Join(base, path))
	if err != nil {
		return nil
	}
	defer func() { _ = dir.Close() }()
	entries, err := dir.ReadDir()
	if err != nil {
		return nil
	}
	var names []string
	for _, entry := range entries {
		if entry.IsDir() {
			names = append(names, entry.Name())
		}
	}
	return names
}
