// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package taskfs

import (
	"net"
	"os"
	"sync"
)

// Listen listens on the new unix socket name of the directory. What had the
// name is removed first. Close removes the socket.
func (d *Dir) Listen(name string) (*Listener, error) {
	if err := checkName(name); err != nil {
		return nil, err
	}
	if err := d.root.RemoveAll(name); err != nil {
		return nil, err
	}
	// The listener keeps the directory to remove the socket.
	root, err := d.root.OpenRoot(".")
	if err != nil {
		return nil, err
	}
	dir := &Dir{root: root, path: d.path}
	ln, err := dir.listenUnix(name)
	if err != nil {
		_ = root.Close()
		return nil, err
	}
	// The path it was bound with is not for later use.
	ln.SetUnlinkOnClose(false)
	return &Listener{UnixListener: ln, dir: dir, name: name}, nil
}

// Listener is a listener on a unix socket in a directory of a task.
type Listener struct {
	*net.UnixListener
	dir  *Dir
	name string
	once sync.Once
}

// Addr returns the address with the path of the socket.
func (l *Listener) Addr() net.Addr {
	return &net.UnixAddr{Net: "unix", Name: l.dir.Path(l.name)}
}

// Chown changes the owner of the socket file.
func (l *Listener) Chown(uid, gid int) error { return l.dir.chown(l.name, uid, gid, isSocket) }

// Chmod changes the mode of the socket file.
func (l *Listener) Chmod(mode os.FileMode) error { return l.dir.chmod(l.name, mode, isSocket) }

// Close stops listening and removes the socket file.
func (l *Listener) Close() error {
	err := l.UnixListener.Close()
	l.once.Do(func() {
		if fi, statErr := l.dir.Lstat(l.name); statErr == nil && fi.Mode()&os.ModeSocket != 0 {
			_ = l.dir.Remove(l.name)
		}
		_ = l.dir.Close()
	})
	return err
}
