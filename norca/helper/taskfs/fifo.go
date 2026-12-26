// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

//go:build unix

package taskfs

import "os"

// Mkfifo makes the fifo name. Nothing may have the name.
func (d *Dir) Mkfifo(name string, perm os.FileMode) error {
	if err := checkName(name); err != nil {
		return err
	}
	if err := d.mkfifo(name, perm); err != nil {
		return &os.PathError{Op: "mkfifo", Path: d.Path(name), Err: err}
	}
	return nil
}

// OpenFifo opens the fifo name with flag. Like any open of a fifo it waits for
// the other end, unless flag has O_NONBLOCK.
func (d *Dir) OpenFifo(name string, flag int) (*os.File, error) {
	if err := checkName(name); err != nil {
		return nil, err
	}
	return d.openNode(name, flag, isFifo)
}

// ChownFifo changes the owner of the fifo name.
func (d *Dir) ChownFifo(name string, uid, gid int) error {
	if err := checkName(name); err != nil {
		return err
	}
	return d.chown(name, uid, gid, isFifo)
}
