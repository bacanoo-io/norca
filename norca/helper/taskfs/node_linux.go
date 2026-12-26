// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package taskfs

import (
	"net"
	"os"
	"strconv"
	"syscall"

	"golang.org/x/sys/unix"
)

// nonblock keeps the open of a fifo that took the place of a regular file from
// waiting for the other end.
const nonblock = unix.O_NONBLOCK

// asDir after a name opens it as a directory only: a fifo there would block the
// open.
const asDir = "/."

// fdPath is a path that leads to the file of the descriptor, whatever its name
// is by now.
func fdPath(f *os.File) string {
	return "/proc/self/fd/" + strconv.Itoa(int(f.Fd()))
}

// openPath opens the name without access to what it is, and without following a
// link, and checks it.
func (d *Dir) openPath(name string, check checkFunc) (*os.File, error) {
	node, err := d.root.OpenFile(name, unix.O_PATH, 0)
	if err != nil {
		return nil, d.withPath(name, err)
	}
	fi, err := node.Stat()
	if err == nil {
		err = check(node, d.Path(name), fi)
	}
	if err != nil {
		_ = node.Close()
		return nil, err
	}
	return node, nil
}

// openNode opens the existing file name with flag, once check has accepted it.
func (d *Dir) openNode(name string, flag int, check checkFunc) (*os.File, error) {
	node, err := d.openPath(name, check)
	if err != nil {
		return nil, err
	}
	defer node.Close()
	fi, err := node.Stat()
	if err != nil {
		return nil, err
	}
	if !fi.Mode().IsRegular() {
		// A fifo needs the setup of os.OpenFile, so that Close ends a Read.
		return os.OpenFile(fdPath(node), flag, 0)
	}
	for {
		fd, err := unix.Open(fdPath(node), flag|unix.O_CLOEXEC, 0)
		if err == unix.EINTR {
			continue
		}
		if err != nil {
			return nil, &os.PathError{Op: "open", Path: d.Path(name), Err: err}
		}
		return os.NewFile(uintptr(fd), d.Path(name)), nil
	}
}

// chown changes the owner of what the name is; check says what it must be.
func (d *Dir) chown(name string, uid, gid int, check checkFunc) error {
	node, err := d.openPath(name, check)
	if err != nil {
		return err
	}
	defer node.Close()
	return os.Chown(fdPath(node), uid, gid)
}

func (d *Dir) chmod(name string, mode os.FileMode, check checkFunc) error {
	node, err := d.openPath(name, check)
	if err != nil {
		return err
	}
	defer node.Close()
	return os.Chmod(fdPath(node), mode)
}

// WithPath calls f with a path that leads to this very directory, for system
// calls that take only a path, such as mount. The path is valid during the call.
func (d *Dir) WithPath(f func(path string) error) error {
	self, err := d.File()
	if err != nil {
		return err
	}
	defer self.Close()
	return f(fdPath(self))
}

func (d *Dir) mkfifo(name string, perm os.FileMode) error {
	self, err := d.File()
	if err != nil {
		return err
	}
	defer self.Close()
	return unix.Mkfifoat(int(self.Fd()), name, uint32(perm.Perm()))
}

// listenUnix binds the socket in the open directory.
func (d *Dir) listenUnix(name string) (*net.UnixListener, error) {
	var l net.Listener
	err := d.WithPath(func(path string) (err error) {
		l, err = net.Listen("unix", path+"/"+name)
		return err
	})
	if err != nil {
		return nil, err
	}
	return l.(*net.UnixListener), nil
}

func linkCount(_ *os.File, fi os.FileInfo) (uint64, error) {
	return uint64(fi.Sys().(*syscall.Stat_t).Nlink), nil //nolint:unconvert // smaller on other platforms
}
