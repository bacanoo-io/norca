// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package taskfs

import (
	"io"
	"net"
	"os"
	"strconv"
	"syscall"
	"time"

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

// readSingle reads the file once, and returns errChanging when it cannot say that the
// file had one name all the time.
//
// To count the names is not enough, not even together with the name: the kernel finds
// the file by its name first and reads the count later. When the task removes its hard
// link between the two, the answer is the file of the host with one name. But each
// change of the names sets the change time of the file, and no program can set that
// time itself. So:
//
//   - The clock is read first. It is the one that the kernel takes for these times.
//   - Then the function waits until each change in the directory that is under way has
//     ended. The kernel takes the time first and removes the name from the directory
//     last, so the open could find a name whose removal has a time before the clock.
//   - Then the file is opened by its name. If somebody takes this name away from it now,
//     this begins after the clock was read, and the file gets that time or a later one.
//   - After the read the file must have one name, and once more when the changes under
//     way have ended, and a change time before that of the clock. So nobody took the
//     name away, and it is the one that is counted.
//
// This needs a file system that takes its times from the clock of this kernel, as all
// local ones do, and one of a server does not. It also needs a clock that nobody sets
// back in this moment, which takes the rights of root.
func (d *Dir) readSingle(name string, read func(*os.File) error) error {
	var ts unix.Timespec
	if err := unix.ClockGettime(unix.CLOCK_REALTIME_COARSE, &ts); err != nil {
		return os.NewSyscallError("clock_gettime", err)
	}
	start := time.Unix(ts.Unix())
	if err := d.waitForChanges(); err != nil {
		return err
	}
	f, err := d.openNode(name, os.O_RDONLY, isSingleRegular)
	if err != nil {
		return err
	}
	defer f.Close()
	path := d.Path(name)
	if err := checkUnchanged(f, path, start); err != nil {
		return err
	}
	if err := read(f); err != nil {
		return err
	}
	if err := checkUnchanged(f, path, start); err != nil {
		return err
	}
	if err := d.waitForChanges(); err != nil {
		return err
	}
	return checkUnchanged(f, path, start)
}

// waitForChanges returns when all changes of names in the directory have ended that
// began before the call. The kernel holds the lock of a directory from before it takes
// the time of a change until the name is gone, and takes the same lock to list the
// directory.
func (d *Dir) waitForChanges() error {
	self, err := d.File()
	if err != nil {
		return err
	}
	defer self.Close()
	if _, err := self.Readdirnames(1); err != nil && err != io.EOF {
		return d.withPath("", err)
	}
	return nil
}

// checkUnchanged checks that the open file has one name, and that its names did not
// change since start.
func checkUnchanged(f *os.File, path string, start time.Time) error {
	fi, err := f.Stat()
	if err != nil {
		return err
	}
	if err := isSingleRegular(f, path, fi); err != nil {
		return err
	}
	changed := time.Unix(fi.Sys().(*syscall.Stat_t).Ctim.Unix())
	if !changedBefore(changed, start) {
		return &os.PathError{Op: "read", Path: path, Err: errChanging}
	}
	return nil
}

// changedBefore says that a file with this change time did not change after start. A
// file system cuts the time to its own step: a nanosecond, a second or a power of ten
// between them. The step is not known, but the time is a multiple of it. So start is
// cut to the largest step that fits to the time.
func changedBefore(changed, start time.Time) bool {
	step := time.Nanosecond
	for step < time.Second && changed.Nanosecond()%int(10*step) == 0 {
		step *= 10
	}
	return changed.Before(start.Truncate(step))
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
