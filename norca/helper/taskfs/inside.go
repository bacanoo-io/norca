// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package taskfs

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

// OpenInside opens the regular file path below dir for reading. Unlike the
// rest of the package it follows links that stay below dir: it is for the files
// that the job brings, such as an artifact with links between its files. dir is
// the directory of a task or the shared one, which the client made in the
// directory of the allocation, so a link does not reach another task.
func OpenInside(dir, path string) (*os.File, error) {
	rel, err := filepath.Rel(dir, path)
	if err != nil {
		return nil, err
	}
	root, err := os.OpenRoot(dir)
	if err != nil {
		return nil, err
	}
	defer root.Close()
	f, err := root.OpenFile(rel, os.O_RDONLY|nonblock, 0)
	if err != nil {
		return nil, err
	}
	fi, err := f.Stat()
	if err == nil {
		err = isRegular(f, path, fi)
	}
	if err != nil {
		_ = f.Close()
		return nil, err
	}
	return f, nil
}

// MkdirAllInside opens the directory path below dir and makes the missing ones with
// perm. Like OpenInside it follows links that stay below dir.
func MkdirAllInside(dir, path string, perm os.FileMode) (*Dir, error) {
	rel, err := filepath.Rel(dir, path)
	if err != nil {
		return nil, err
	}
	root, err := os.OpenRoot(dir)
	if err != nil {
		return nil, err
	}
	if rel == "." {
		return &Dir{root: root, path: dir}, nil
	}
	defer root.Close()
	if err := root.MkdirAll(rel, perm); err != nil {
		return nil, err
	}
	sub, err := root.OpenRoot(rel)
	if err != nil {
		return nil, err
	}
	return &Dir{root: sub, path: path}, nil
}

// AddModeInside adds the permission bits add to the regular file path below dir,
// which OpenInside would open. A file with another name is refused: it could be a
// file elsewhere, which a hard link brought here.
func AddModeInside(dir, path string, add os.FileMode) error {
	f, err := OpenInside(dir, path)
	if err != nil {
		return err
	}
	defer f.Close()
	fi, err := f.Stat()
	if err != nil {
		return err
	}
	if err := isSingleRegular(f, path, fi); err != nil {
		return err
	}
	return f.Chmod(fi.Mode().Perm() | add)
}

// CheckAllocPath returns an error when path is in the directory of the
// allocation, and a link there leads to a place that is neither in the same
// directory of a task, nor in the shared one, nor in one of the dirs of others. A
// path outside of the allocation is not checked. The end of path may be missing.
//
// It is for a path that another program opens, such as the docker daemon: a link
// made after the check is not found.
func CheckAllocPath(allocDir, path string, others ...string) error {
	rel, err := filepath.Rel(allocDir, path)
	if err != nil || !filepath.IsLocal(rel) {
		return nil
	}
	resolved, err := resolveExisting(path)
	if err != nil {
		return err
	}
	return checkArea(allocDir, rel, resolved, others...)
}

// checkArea checks that resolved, where the path rel of the allocation leads, is in the
// same directory of a task, in the shared one or in one of the others.
func checkArea(allocDir, rel, resolved string, others ...string) error {
	area, _, _ := strings.Cut(rel, string(filepath.Separator))
	for _, dir := range append([]string{filepath.Join(allocDir, area), filepath.Join(allocDir, sharedDirName)}, others...) {
		dir, err := resolveExisting(dir)
		if err != nil {
			continue
		}
		if rel, err := filepath.Rel(dir, resolved); err == nil && filepath.IsLocal(rel) {
			return nil
		}
	}
	return fmt.Errorf("%s leads out of its directory, to %s", filepath.Join(allocDir, rel), resolved)
}

// sharedDirName is that of the directory that the tasks of an allocation share, as
// in allocdir, which imports this package.
const sharedDirName = "alloc"

// CheckMountSource is CheckAllocPath for a path of a job that is mounted into a
// container. It also refuses the directory of the allocation and a whole directory of
// a task, by any name and through any link: they hold the directories that the client
// mounts into the containers itself, and a task that can write there could put a link
// in the place of one. A name that is not there yet could become a task.
func CheckMountSource(allocDir, path string) error {
	rel, err := filepath.Rel(allocDir, path)
	if err != nil || !filepath.IsLocal(rel) {
		return nil
	}
	resolved, err := resolveExisting(path)
	if err != nil {
		return err
	}
	return checkResolvedSource(allocDir, rel, resolved)
}

func checkResolvedSource(allocDir, rel, resolved string) error {
	if err := checkArea(allocDir, rel, resolved); err != nil {
		return err
	}
	resolvedAlloc, err := resolveExisting(allocDir)
	if err != nil {
		return err
	}
	resolvedRel, err := filepath.Rel(resolvedAlloc, resolved)
	if err != nil {
		return err
	}
	for _, r := range []string{rel, resolvedRel} {
		if r != sharedDirName && filepath.Dir(r) == "." {
			return fmt.Errorf("%s is the directory of the allocation, or the whole one of a task: use a directory in it, such as local", filepath.Join(allocDir, rel))
		}
	}
	return nil
}

func resolveExisting(path string) (string, error) {
	resolved, err := filepath.EvalSymlinks(path)
	if !errors.Is(err, os.ErrNotExist) {
		return resolved, err
	}
	if fi, err := os.Lstat(path); err == nil {
		return "", fmt.Errorf("%s is %s to nothing", path, typeName(fi.Mode()))
	}
	parent := filepath.Dir(path)
	if parent == path {
		return "", err
	}
	if resolved, err = resolveExisting(parent); err != nil {
		return "", err
	}
	return filepath.Join(resolved, filepath.Base(path)), nil
}
