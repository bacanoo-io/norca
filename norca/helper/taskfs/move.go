// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package taskfs

import (
	"errors"
	"io"
	"os"
	"path/filepath"
	"syscall"
)

// MoveInside gives the file or directory from the path to; both are below dir. When
// there is a directory at to already, the entries of from are moved into it, and so on
// below: what is there stays, and a file or link of the same name is replaced. It is
// an error when one of the two is a directory and the other one is not.
//
// The data of a repository (.git, .hg) is not mixed with that of another one: it
// replaces the whole directory of that name.
//
// Like OpenInside it follows links that stay below dir on the way to both paths and to
// the directories below to. A link that is moved is not followed. The parent of to must
// exist. What goes to another mount is copied, and stays below from as well.
func MoveInside(dir, from, to string) error {
	relFrom, err := filepath.Rel(dir, from)
	if err != nil {
		return err
	}
	relTo, err := filepath.Rel(dir, to)
	if err != nil {
		return err
	}
	root, err := os.OpenRoot(dir)
	if err != nil {
		return err
	}
	defer root.Close()
	return move(root, relFrom, relTo)
}

func move(root *os.Root, from, to string) error {
	src, err := root.Lstat(from)
	if err != nil {
		return err
	}
	if !src.IsDir() {
		return moveFile(root, from, to, src)
	}
	if name := filepath.Base(from); name == ".git" || name == ".hg" {
		if err := root.RemoveAll(to); err != nil {
			return err
		}
	}

	dst, err := root.Stat(to)
	if errors.Is(err, os.ErrNotExist) {
		renameErr := renameDir(root, from, to, src.Mode())
		if renameErr == nil {
			return nil
		}
		if errors.Is(renameErr, syscall.EXDEV) {
			if err := root.Mkdir(to, 0o700); err != nil && !errors.Is(err, os.ErrExist) {
				return err
			}
			if err := moveEntries(root, from, to); err != nil {
				return err
			}
			return root.Chmod(to, src.Mode())
		}
		// Another move into the same directory may have made it meanwhile.
		if dst, err = root.Stat(to); err != nil {
			return renameErr
		}
	}
	if err != nil {
		return err
	}
	if !dst.IsDir() {
		return &wrongTypeError{path: filepath.Join(root.Name(), to), found: typeName(dst.Mode()), want: wantDir}
	}
	return moveEntries(root, from, to)
}

func moveEntries(root *os.Root, from, to string) error {
	f, err := root.Open(from)
	if err != nil {
		return err
	}
	names, err := f.Readdirnames(-1)
	_ = f.Close()
	if err != nil {
		return err
	}
	for _, name := range names {
		if err := move(root, filepath.Join(from, name), filepath.Join(to, name)); err != nil {
			return err
		}
	}
	return nil
}

// renameDir renames a directory to a path that is free. Without the rights of root the
// system refuses that for a directory that its owner may not write, as an archive can
// have it.
func renameDir(root *os.Root, from, to string, mode os.FileMode) error {
	const ownerWrite = 0o200
	if mode&ownerWrite != 0 {
		return root.Rename(from, to)
	}
	if err := root.Chmod(from, mode|ownerWrite); err != nil {
		return err
	}
	if err := root.Rename(from, to); err != nil {
		return err
	}
	return root.Chmod(to, mode)
}

// moveFile moves what is no directory.
func moveFile(root *os.Root, from, to string, fi os.FileInfo) error {
	err := root.Rename(from, to)
	if !errors.Is(err, syscall.EXDEV) {
		return err
	}
	tmp := filepath.Join(filepath.Dir(to), ".norca-tmp-"+randomSuffix())
	if err = copyFile(root, from, tmp, fi); err == nil {
		err = root.Rename(tmp, to)
	}
	if err != nil {
		_ = root.Remove(tmp)
	}
	return err
}

// copyFile copies a regular file or a link to a path that is free.
func copyFile(root *os.Root, from, to string, fi os.FileInfo) error {
	if fi.Mode()&os.ModeSymlink != 0 {
		target, err := root.Readlink(from)
		if err != nil {
			return err
		}
		return root.Symlink(target, to)
	}
	if !fi.Mode().IsRegular() {
		return &wrongTypeError{path: filepath.Join(root.Name(), from), found: typeName(fi.Mode()), want: wantRegular}
	}
	src, err := root.Open(from)
	if err != nil {
		return err
	}
	defer src.Close()
	dst, err := root.OpenFile(to, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return err
	}
	_, err = io.Copy(dst, src)
	if err := errors.Join(err, dst.Close()); err != nil {
		return err
	}
	if err := root.Chmod(to, fi.Mode()); err != nil {
		return err
	}
	return root.Chtimes(to, fi.ModTime(), fi.ModTime())
}
