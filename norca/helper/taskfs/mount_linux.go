// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package taskfs

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"

	"golang.org/x/sys/unix"
)

// BindMountSource bind mounts what CheckMountSource allows a job to mount, path in the
// directory of the allocation, onto target. The check is made on the very file that
// gets mounted, so a task that changes a name on the way meanwhile changes nothing.
// With create a missing path is made as a directory.
//
// target is a new name in a directory that no task can reach. Without an error the
// caller unmounts and removes it.
func BindMountSource(allocDir, path, target string, create bool) error {
	rel, err := filepath.Rel(allocDir, path)
	if err != nil {
		return err
	}
	if !filepath.IsLocal(rel) {
		return fmt.Errorf("%s is not below %s", path, allocDir)
	}
	source, err := openAny(path)
	if create && errors.Is(err, os.ErrNotExist) {
		if err := mkdirSource(allocDir, path); err != nil {
			return err
		}
		source, err = openAny(path)
	}
	if err != nil {
		return err
	}
	defer source.Close()

	real, err := os.Readlink(fdPath(source))
	if err != nil {
		return err
	}
	if err := checkResolvedSource(allocDir, rel, real); err != nil {
		return err
	}
	fi, err := source.Stat()
	if err != nil {
		return err
	}
	if fi.IsDir() {
		err = os.Mkdir(target, 0o700)
	} else {
		err = os.WriteFile(target, nil, 0o600)
	}
	if err != nil {
		return err
	}
	if err := unix.Mount(fdPath(source), target, "", unix.MS_BIND, ""); err != nil {
		_ = os.Remove(target)
		return &os.PathError{Op: "mount", Path: path, Err: err}
	}
	return nil
}

// openAny opens path, whatever it is, without access to it.
func openAny(path string) (*os.File, error) {
	return os.OpenFile(path, unix.O_PATH, 0)
}

// mkdirSource makes the directory path, a missing source of a mount. A link on the way
// may lead to the shared directory.
func mkdirSource(allocDir, path string) error {
	rel, err := filepath.Rel(allocDir, path)
	if err != nil {
		return err
	}
	resolved, err := resolveExisting(path)
	if err != nil {
		return err
	}
	if err := checkResolvedSource(allocDir, rel, resolved); err != nil {
		return err
	}
	base, err := resolveExisting(allocDir)
	if err != nil {
		return err
	}
	dir, err := MkdirAllInside(base, resolved, 0o755)
	if err != nil {
		return err
	}
	return dir.Close()
}
