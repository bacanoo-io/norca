// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

//go:build !linux

package taskfs

import (
	"net"
	"os"
)

// openNode opens the existing file name with flag. It is checked before the
// open and again on the open file, which must still be the entry of that name:
// os.Root follows a link that stays in the directory.
func (d *Dir) openNode(name string, flag int, check checkFunc) (*os.File, error) {
	before, err := d.Lstat(name)
	if err != nil {
		return nil, err
	}
	if before.Mode().IsRegular() {
		flag |= nonblock
	} else if err := check(nil, d.Path(name), before); err != nil {
		return nil, err
	}
	f, err := d.root.OpenFile(name, flag, 0)
	if err != nil {
		return nil, d.withPath(name, err)
	}
	opened, err := f.Stat()
	if err == nil {
		err = check(f, d.Path(name), opened)
	}
	if err == nil && !os.SameFile(before, opened) {
		err = &wrongTypeError{path: d.Path(name), found: "exchanged meanwhile", want: "the same file"}
	}
	if err != nil {
		_ = f.Close()
		return nil, err
	}
	return f, nil
}

// readSingle checks the entry before and after. A task that makes and removes a hard
// link at the right moments can get past this; only Linux has a check that holds.
func (d *Dir) readSingle(name string, read func(*os.File) error) error {
	f, err := d.Open(name)
	if err != nil {
		return err
	}
	defer f.Close()
	if err := d.checkSingleEntry(f, name); err != nil {
		return err
	}
	if err := read(f); err != nil {
		return err
	}
	return d.checkSingleEntry(f, name)
}

// checkSingleEntry checks that the open file has the name, and no other one.
func (d *Dir) checkSingleEntry(f *os.File, name string) error {
	opened, err := f.Stat()
	if err != nil {
		return err
	}
	named, err := d.Lstat(name)
	if err != nil {
		return err
	}
	if !os.SameFile(opened, named) {
		return &wrongTypeError{path: d.Path(name), found: "exchanged meanwhile", want: "the same file"}
	}
	return isSingleRegular(f, d.Path(name), named)
}

// chown and chmod check the name first. The system calls take a name again: a
// task that exchanges it in between can direct them to another entry of this
// directory, not out of it.
func (d *Dir) chown(name string, uid, gid int, check checkFunc) error {
	if err := d.checkEntry(name, check); err != nil {
		return err
	}
	return d.withPath(name, d.root.Lchown(name, uid, gid))
}

func (d *Dir) chmod(name string, mode os.FileMode, check checkFunc) error {
	if err := d.checkEntry(name, check); err != nil {
		return err
	}
	return d.withPath(name, d.root.Chmod(name, mode))
}

func (d *Dir) checkEntry(name string, check checkFunc) error {
	fi, err := d.Lstat(name)
	if err != nil {
		return err
	}
	return check(nil, d.Path(name), fi)
}

// WithPath calls f with the path of the directory. Only Linux has a path that
// stays with an open directory: here it can lead elsewhere by now.
func (d *Dir) WithPath(f func(path string) error) error { return f(d.path) }

// listenUnix binds by path, and checks then that the socket is in the open
// directory.
func (d *Dir) listenUnix(name string) (*net.UnixListener, error) {
	l, err := net.Listen("unix", d.Path(name))
	if err != nil {
		return nil, err
	}
	if err := d.checkEntry(name, isSocket); err != nil {
		_ = l.Close()
		return nil, err
	}
	return l.(*net.UnixListener), nil
}
