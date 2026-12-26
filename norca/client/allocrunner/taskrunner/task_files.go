// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package taskrunner

import (
	"os"
	"path/filepath"

	"github.com/bacanoo-io/norca/norca/helper/taskfs"
)

// The hooks read and write files in directories that the task can write too, and
// that it could write before a restart: they do it with these functions, which
// follow no link there. A path is that of a file in <task>/secrets, <task>/private
// or alloc/logs.

// withTaskFile calls f with the open directory of path and the name in it.
func withTaskFile(path string, f func(dir *taskfs.Dir, name string) error) error {
	parent := filepath.Dir(path)
	dir, err := taskfs.OpenDir(taskfs.AllocDirOf(parent), parent)
	if err != nil {
		return err
	}
	defer dir.Close()
	return f(dir, filepath.Base(path))
}

func writeTaskFile(path string, contents []byte, perm os.FileMode) error {
	return withTaskFile(path, func(dir *taskfs.Dir, name string) error {
		return dir.WriteFile(name, contents, perm, taskfs.NoOwner)
	})
}

func readTaskFile(path string) (contents []byte, err error) {
	err = withTaskFile(path, func(dir *taskfs.Dir, name string) error {
		contents, err = dir.ReadFile(name)
		return err
	})
	return contents, err
}
