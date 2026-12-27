// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package client

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"

	"github.com/bacanoo-io/norca/norca/client/allocdir"
	"github.com/bacanoo-io/norca/norca/helper/taskfs"
	"github.com/bacanoo-io/norca/norca/helper/users/dynamic"
)

// restoreDynamicUsers finds out which allocation has which dynamic users. The record of an
// allocation tells it. Where there is none, as the state of the client was lost or a record does
// not read, the owners of the files do. It runs before a task starts.
func (c *Client) restoreDynamicUsers() error {
	records, err := c.stateDB.GetDynamicUsers()
	if err != nil {
		return fmt.Errorf("failed to read the dynamic users: %w", err)
	}
	conf := c.GetConfig()
	ids, runners := conf.DynamicIDs, c.getAllocRunners()
	ids.Load(records)
	ids.Sweep(func(allocID string) bool {
		return runners[allocID] != nil || c.hasAllocDir(allocID)
	})
	for _, allocID := range subdirs(conf.AllocDir, "") {
		if ids.Has(allocID) {
			continue
		}
		r := dynamicOwners(conf.AllocDir, allocID, ids.InRange)
		if r == nil {
			continue
		}
		c.logger.Info("the files of an allocation tell its dynamic users", "alloc_id", allocID, "tasks", r.Tasks, "others", r.Others)
		if err := ids.Learn(allocID, r); err != nil {
			c.logger.Warn("the dynamic users of an allocation are looked for again after the next start",
				"alloc_id", allocID, "error", err)
		}
	}
	return nil
}

// hasAllocDir returns whether the directory of the allocation is there, or may be.
func (c *Client) hasAllocDir(allocID string) bool {
	_, err := os.Lstat(filepath.Join(c.GetConfig().AllocDir, allocID))
	return !errors.Is(err, os.ErrNotExist)
}

var (
	// ownDirs are the directories of a task with files of its user.
	ownDirs = []string{allocdir.TaskSecrets, allocdir.TaskLocal, allocdir.TmpDirName}

	// sharedDirs are those of the allocation that all its tasks write into.
	sharedDirs = []string{allocdir.SharedDataDir, allocdir.TmpDirName, allocdir.LogDirName}
)

// dynamicOwners returns the dynamic users that files of the allocation belong to, or nil when
// there are none.
//
// The driver has given the pipe of the output of a task to its user. When there is none, the
// files in the directories of the task tell it. Tasks can put anything there, so it is not sure
// which task has which ID, but no ID is lost or given to two tasks. Not all files are looked at,
// as there may be very many: the first ones in the directories in which tasks write are enough.
func dynamicOwners(allocDir, allocID string, inRange func(int) bool) *dynamic.Record {
	r := &dynamic.Record{Tasks: make(map[string]dynamic.UGID)}
	taken := make(map[int]bool)
	give := func(task string, owners []int) {
		for _, id := range owners {
			if inRange(id) && !taken[id] && r.Tasks[task] == 0 {
				r.Tasks[task] = dynamic.UGID(id)
				taken[id] = true
			}
		}
	}

	tasks := slices.DeleteFunc(subdirs(allocDir, allocID), func(name string) bool { return name == allocdir.SharedAllocName })
	logs := filepath.Join(allocID, allocdir.SharedAllocName, allocdir.LogDirName)
	for _, task := range tasks {
		give(task, pipeOwner(allocDir, logs, "."+task+".stdout.fifo"))
	}
	var all []int
	for _, task := range tasks {
		for _, dir := range ownDirs {
			found := owners(allocDir, filepath.Join(allocID, task, dir))
			give(task, found)
			all = append(all, found...)
		}
	}
	for _, dir := range sharedDirs {
		all = append(all, owners(allocDir, filepath.Join(allocID, allocdir.SharedAllocName, dir))...)
	}
	for _, id := range all {
		if inRange(id) && !taken[id] {
			r.Others = append(r.Others, dynamic.UGID(id))
			taken[id] = true
		}
	}
	if len(taken) == 0 {
		return nil
	}
	return r
}

// pipeOwner returns the owner of a pipe in a directory below base, if it is there.
func pipeOwner(base, path, name string) []int {
	dir, err := taskfs.OpenDir(base, filepath.Join(base, path))
	if err != nil {
		return nil
	}
	defer func() { _ = dir.Close() }()
	fi, err := dir.Lstat(name)
	if err != nil || fi.Mode()&os.ModeNamedPipe == 0 {
		return nil
	}
	uid, _ := taskfs.Owner(fi)
	return []int{uid}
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
