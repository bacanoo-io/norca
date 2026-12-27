// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

//go:build linux

package process

import (
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strconv"

	"github.com/bacanoo-io/norca/norca/helper/taskfs"
)

// The exit status of a task is in a file, for a client that restarts while the task runs: it is
// no parent of the task then. The file is made anew for each start and belongs to the user of the
// client; the shim gets it open. So it tells nothing of an earlier run, and the task cannot write
// it.

// CreateStatus makes the file for the exit status of a run, empty, and opens it for the shim.
func CreateStatus(path string) (*os.File, error) {
	dir, err := taskfs.OpenDir(taskfs.AllocDirOf(filepath.Dir(path)), filepath.Dir(path))
	if err != nil {
		return nil, err
	}
	defer func() { _ = dir.Close() }()
	name := filepath.Base(path)
	if err := dir.RemoveAll(name); err != nil {
		return nil, err
	}
	return dir.OpenAppend(name, 0o600)
}

// readStatus returns the exit status in the file.
func readStatus(path string) (int, error) {
	f, err := taskfs.Open(taskfs.AllocDirOf(filepath.Dir(path)), path)
	if err != nil {
		return 0, err
	}
	defer func() { _ = f.Close() }()
	fi, err := f.Stat()
	if err != nil {
		return 0, err
	}
	if uid, _ := taskfs.Owner(fi); uid != os.Geteuid() {
		return 0, fmt.Errorf("%s belongs to the user %d", path, uid)
	}
	const maxLen = 16
	b, err := io.ReadAll(io.LimitReader(f, maxLen+1))
	switch {
	case err != nil:
		return 0, err
	case len(b) == 0:
		return 0, errors.New("the task has left no exit status")
	case len(b) > maxLen:
		return 0, fmt.Errorf("%s is too long for an exit status", path)
	}
	return strconv.Atoi(string(b))
}
