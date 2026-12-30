// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

// Package taskfs opens, reads and writes files in the directories that a task
// can write as well: alloc/logs, <task>/secrets, <task>/local and the others
// below the directory of an allocation.
//
// The client, logmon, the executor and the docker logger work there as root
// and outside the container. A task can put a symbolic link, a hard link, a
// fifo or another directory at any name it can write, at any time. So nothing
// here follows a link in the part of a path that a task can write, not at the
// end and not in the middle, not even a link that stays in the allocation: it
// may lead to another task.
//
// A path is given with its base, which is the directory of the allocation:
// it belongs to the client, no driver gives it to a task, and neither its
// directories (alloc and one for each task) nor the way to it are for a task to
// change. Links on the way to the base are followed. A task that runs as
// root on the host without isolation (raw_exec) can change the base too;
// nothing protects against it.
//
// How it is done: the path is opened directory by directory with os.Root,
// each opened directory is compared with the entry of its name, and the last
// step works on the open directory. On Linux an existing file is opened
// without access first (O_PATH), its type is checked on that descriptor, and
// the same file is opened for use, so a link or a device is never opened and
// a wait for a fifo is only a wait for a fifo. On other systems the type is
// checked before and after the open: a file that is exchanged between the two
// is opened for a moment, but not read or written. A few operations go by path
// where the system has no other call; their comments say so.
package taskfs

import (
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"time"
)

// ErrWrongType is the error for a name that is not what it must be: a
// symbolic link, or another type of file, or a file with more than one name.
var ErrWrongType = errors.New("not the expected type of file")

type wrongTypeError struct {
	path        string
	found, want string
}

func (e *wrongTypeError) Error() string {
	return fmt.Sprintf("%s is %s, not %s: refusing to use it", e.path, e.found, e.want)
}

func (e *wrongTypeError) Is(target error) bool { return target == ErrWrongType }

const (
	wantDir     = "a directory"
	wantRegular = "a regular file"
	wantFifo    = "a fifo"
	wantSocket  = "a socket"
)

func typeName(mode os.FileMode) string {
	switch {
	case mode&os.ModeSymlink != 0:
		return "a symbolic link"
	case mode.IsDir():
		return wantDir
	case mode.IsRegular():
		return wantRegular
	case mode&os.ModeNamedPipe != 0:
		return wantFifo
	case mode&os.ModeSocket != 0:
		return wantSocket
	case mode&os.ModeDevice != 0:
		return "a device"
	default:
		return "a special file"
	}
}

// AllocDirOf returns the directory of the allocation, the base for the
// functions of this package, for one of the directories two levels below it:
// alloc/logs, alloc/tmp, <task>/secrets, <task>/local or <task>/private.
// Logmon and the drivers get only such a path.
func AllocDirOf(dir string) string {
	return filepath.Dir(filepath.Dir(dir))
}

// Dir is an open directory. It stays the same directory when its name is
// given to another one. Every name given to its methods is the name of an entry
// of the directory, not a path.
type Dir struct {
	root *os.Root
	path string // for messages
}

// OpenDir opens the directory path, which is base or below it.
func OpenDir(base, path string) (*Dir, error) {
	return walk(base, path, (*Dir).OpenDir)
}

// MkdirAll opens the directory path like OpenDir and makes the missing
// directories below base, with perm as os.MkdirAll uses it.
func MkdirAll(base, path string, perm os.FileMode) (*Dir, error) {
	return walk(base, path, func(d *Dir, name string) (*Dir, error) { return d.Mkdir(name, perm) })
}

func walk(base, path string, step func(*Dir, string) (*Dir, error)) (*Dir, error) {
	rel, err := filepath.Rel(base, path)
	if err != nil {
		return nil, err
	}
	if !filepath.IsLocal(rel) {
		return nil, fmt.Errorf("%s is not below %s", path, base)
	}
	root, err := os.OpenRoot(base)
	if err != nil {
		return nil, err
	}
	d := &Dir{root: root, path: base}
	if rel == "." {
		return d, nil
	}
	for name := range strings.SplitSeq(rel, string(filepath.Separator)) {
		next, err := step(d, name)
		_ = d.Close()
		if err != nil {
			return nil, err
		}
		d = next
	}
	return d, nil
}

// openParent opens the directory of path and returns it with the last element.
func openParent(base, path string) (*Dir, string, error) {
	d, err := OpenDir(base, filepath.Dir(path))
	return d, filepath.Base(path), err
}

// Close closes the directory.
func (d *Dir) Close() error { return d.root.Close() }

// Path returns the path of the entry name, or of the directory for "", as it
// was when the directory was opened.
func (d *Dir) Path(name string) string { return filepath.Join(d.path, name) }

// withPath gives an error of os.Root, which knows the name only, the whole path.
func (d *Dir) withPath(name string, err error) error {
	if err == nil {
		return nil
	}
	if pathErr, ok := errors.AsType[*os.PathError](err); ok {
		return &os.PathError{Op: pathErr.Op, Path: d.Path(name), Err: pathErr.Err}
	}
	if linkErr, ok := errors.AsType[*os.LinkError](err); ok {
		return &os.PathError{Op: linkErr.Op, Path: d.Path(name), Err: linkErr.Err}
	}
	return err
}

func checkName(name string) error {
	if name == "" || name == "." || !filepath.IsLocal(name) || filepath.Base(name) != name {
		return fmt.Errorf("%q is not the name of a directory entry", name)
	}
	return nil
}

// Lstat returns what the name is, without following a link.
func (d *Dir) Lstat(name string) (os.FileInfo, error) {
	if err := checkName(name); err != nil {
		return nil, err
	}
	fi, err := d.root.Lstat(name)
	return fi, d.withPath(name, err)
}

func (d *Dir) lstatDir(name string) (os.FileInfo, error) {
	fi, err := d.Lstat(name)
	if err != nil {
		return nil, err
	}
	if !fi.IsDir() {
		return nil, &wrongTypeError{path: d.Path(name), found: typeName(fi.Mode()), want: wantDir}
	}
	return fi, nil
}

// OpenDir opens the directory name.
func (d *Dir) OpenDir(name string) (*Dir, error) {
	if _, err := d.lstatDir(name); err != nil {
		return nil, err
	}
	root, err := d.root.OpenRoot(name + asDir)
	if err != nil {
		return nil, d.withPath(name, err)
	}
	opened, err := root.Stat(".")
	if err == nil {
		// os.Root follows a link that stays below it. The entry must be the
		// opened directory itself.
		var named os.FileInfo
		if named, err = d.lstatDir(name); err == nil && !os.SameFile(opened, named) {
			err = &wrongTypeError{path: d.Path(name), found: "exchanged meanwhile", want: "the same directory"}
		}
	}
	if err != nil {
		_ = root.Close()
		return nil, err
	}
	return &Dir{root: root, path: d.Path(name)}, nil
}

// Mkdir opens the directory name and makes it if it is missing, with the permission
// bits of perm: a sticky bit takes a Chmod.
func (d *Dir) Mkdir(name string, perm os.FileMode) (*Dir, error) {
	sub, err := d.OpenDir(name)
	if !errors.Is(err, os.ErrNotExist) {
		return sub, err
	}
	if err := d.root.Mkdir(name, perm.Perm()); err != nil && !errors.Is(err, os.ErrExist) {
		return nil, d.withPath(name, err)
	}
	return d.OpenDir(name)
}

// MkdirTemp makes a new directory with mode 0700 and a random name that starts
// with prefix.
func (d *Dir) MkdirTemp(prefix string) (*Dir, string, error) {
	for {
		name := prefix + randomSuffix()
		if err := checkName(name); err != nil {
			return nil, "", err
		}
		err := d.root.Mkdir(name, 0o700)
		if errors.Is(err, os.ErrExist) {
			continue
		}
		if err != nil {
			return nil, "", d.withPath(name, err)
		}
		sub, err := d.OpenDir(name)
		return sub, name, err
	}
}

func randomSuffix() string {
	b := make([]byte, 8)
	_, _ = rand.Read(b) // never fails
	return hex.EncodeToString(b)
}

// File opens the directory itself, for reading its entries.
func (d *Dir) File() (*os.File, error) {
	f, err := d.root.Open(".")
	return f, d.withPath("", err)
}

// Stat returns what the directory itself is.
func (d *Dir) Stat() (os.FileInfo, error) {
	fi, err := d.root.Stat(".")
	return fi, d.withPath("", err)
}

// Chmod changes the mode of the directory itself.
func (d *Dir) Chmod(mode os.FileMode) error {
	f, err := d.File()
	if err != nil {
		return err
	}
	defer f.Close()
	return f.Chmod(mode)
}

// Chown changes the owner of the directory itself.
func (d *Dir) Chown(uid, gid int) error {
	f, err := d.File()
	if err != nil {
		return err
	}
	defer f.Close()
	return f.Chown(uid, gid)
}

// ReadDir returns the entries of the directory, sorted by name.
func (d *Dir) ReadDir() ([]os.DirEntry, error) {
	f, err := d.File()
	if err != nil {
		return nil, err
	}
	defer f.Close()
	entries, err := f.ReadDir(-1)
	err = d.withPath("", err)
	slices.SortFunc(entries, func(a, b os.DirEntry) int { return strings.Compare(a.Name(), b.Name()) })
	return entries, err
}

// checkFunc checks an opened file, or on Linux the file that is to be opened.
type checkFunc func(f *os.File, path string, fi os.FileInfo) error

func isRegular(_ *os.File, path string, fi os.FileInfo) error {
	if !fi.Mode().IsRegular() {
		return &wrongTypeError{path: path, found: typeName(fi.Mode()), want: wantRegular}
	}
	return nil
}

func isFifo(_ *os.File, path string, fi os.FileInfo) error {
	if fi.Mode()&os.ModeNamedPipe == 0 {
		return &wrongTypeError{path: path, found: typeName(fi.Mode()), want: wantFifo}
	}
	return nil
}

func isSocket(_ *os.File, path string, fi os.FileInfo) error {
	if fi.Mode()&os.ModeSocket == 0 {
		return &wrongTypeError{path: path, found: typeName(fi.Mode()), want: wantSocket}
	}
	return nil
}

// isSingleRegular checks a file that is to be changed: another name of it
// could be a file elsewhere, which a hard link of the task brought here.
func isSingleRegular(f *os.File, path string, fi os.FileInfo) error {
	if err := isRegular(f, path, fi); err != nil {
		return err
	}
	n, err := linkCount(f, fi)
	if err != nil {
		return err
	}
	if n > 1 {
		return &wrongTypeError{path: path, found: "a file with another name (hard link)", want: "a file of its own"}
	}
	return nil
}

// Open opens the regular file name for reading.
func (d *Dir) Open(name string) (*os.File, error) {
	if err := checkName(name); err != nil {
		return nil, err
	}
	return d.openNode(name, os.O_RDONLY, isRegular)
}

// ReadSingle opens the regular file name and calls read with it. The file must have
// no second name (hard link) while this lasts: it is for contents that go to another
// place, and the second name could be that of a file elsewhere, which the task cannot
// read itself. What read got counts only when ReadSingle returns nil. A file that
// changes is read again for a while, so read can be called more than once, each time
// with a new open file.
//
// On Linux this holds against a task that makes and removes links all the time; see
// readSingle there for what it needs. It cannot find a file of the host whose own name
// is gone, for example because a new version took its place, and that has only the name
// here now. Who may make such a link is a matter of fs.protected_hardlinks.
func (d *Dir) ReadSingle(name string, read func(f *os.File) error) error {
	for end := time.Now().Add(changesWait); ; time.Sleep(changesPause) {
		err := d.readSingle(name, read)
		if !errors.Is(err, errChanging) || time.Now().After(end) {
			return err
		}
	}
}

// A file that was written just now has to wait for the next step of the clock of its
// file system, which is at most a second.
const (
	changesWait  = 2 * time.Second
	changesPause = 5 * time.Millisecond
)

var errChanging = errors.New("the file changes all the time, or it has a time in the future")

// ReadFile returns the contents of the regular file name.
func (d *Dir) ReadFile(name string) ([]byte, error) {
	f, err := d.Open(name)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	return io.ReadAll(f)
}

// OpenAppend opens the regular file name for appending, and makes it with perm
// if it is missing. A file with a second name (hard link) is refused.
func (d *Dir) OpenAppend(name string, perm os.FileMode) (*os.File, error) {
	if err := checkName(name); err != nil {
		return nil, err
	}
	for {
		f, err := d.openNode(name, os.O_RDWR|os.O_APPEND, isSingleRegular)
		if !errors.Is(err, os.ErrNotExist) {
			return f, err
		}
		f, err = d.root.OpenFile(name, os.O_RDWR|os.O_APPEND|os.O_CREATE|os.O_EXCL, perm)
		if !errors.Is(err, os.ErrExist) {
			return f, d.withPath(name, err)
		}
	}
}

// NoOwner as the uid of WriteFile leaves the file to the user of the process.
const NoOwner = -1

// WriteFile gives the name a new file with these contents, with perm as
// os.WriteFile uses it for a new file and, unless uid is NoOwner, that owner.
// The file is written under a random name and renamed, so nothing that had the
// name is written to: a link or a hard link is replaced, and a reader that has
// the old file open keeps the old contents. After an error the name is as it was
// and no other file stays.
//
// On Windows a file that a program holds open can refuse the rename. Then the
// file itself is written, if it is a regular file with one name.
func (d *Dir) WriteFile(name string, contents []byte, perm os.FileMode, uid int) error {
	return d.replaceFile(name, contents, perm, func(f *os.File) error {
		if uid == NoOwner {
			return nil
		}
		return f.Chown(uid, -1)
	})
}

// ReplaceFile gives the name a new file with these contents like WriteFile, for a
// caller that sets the mode and the owner itself: finish gets the written file, which
// has the mode 0600 and the owner of the process, before it has the name. The file is
// synced.
func (d *Dir) ReplaceFile(name string, contents []byte, finish func(*os.File) error) error {
	return d.replaceFile(name, contents, 0o600, func(f *os.File) error {
		if err := finish(f); err != nil {
			return err
		}
		return f.Sync()
	})
}

func (d *Dir) replaceFile(name string, contents []byte, perm os.FileMode, finish func(*os.File) error) error {
	if err := checkName(name); err != nil {
		return err
	}
	tmp, err := d.writeTemp(contents, perm, finish)
	if err != nil {
		return err
	}
	err = d.root.Rename(tmp, name)
	if err == nil {
		return nil
	}
	_ = d.root.Remove(tmp)
	if runtime.GOOS == "windows" && d.writeInPlace(name, contents) == nil {
		return nil
	}
	return d.withPath(name, err)
}

func (d *Dir) writeTemp(contents []byte, perm os.FileMode, finish func(*os.File) error) (name string, err error) {
	var f *os.File
	for {
		name = ".norca-tmp-" + randomSuffix()
		f, err = d.root.OpenFile(name, os.O_WRONLY|os.O_CREATE|os.O_EXCL, perm)
		if err == nil {
			break
		}
		if !errors.Is(err, os.ErrExist) {
			return "", d.withPath(name, err)
		}
	}
	_, err = f.Write(contents)
	if err == nil {
		err = finish(f)
	}
	if closeErr := f.Close(); err == nil {
		err = closeErr
	}
	if err != nil {
		_ = d.root.Remove(name)
		return "", err
	}
	return name, nil
}

func (d *Dir) writeInPlace(name string, contents []byte) error {
	f, err := d.openNode(name, os.O_WRONLY, isSingleRegular)
	if err != nil {
		return err
	}
	err = f.Truncate(0)
	if err == nil {
		_, err = f.Write(contents)
	}
	return errors.Join(err, f.Close())
}

// Remove removes the name: a file, a link itself, or an empty directory.
func (d *Dir) Remove(name string) error {
	if err := checkName(name); err != nil {
		return err
	}
	return d.withPath(name, d.root.Remove(name))
}

// RemoveAll removes the name with everything below it. Links are removed, not
// followed. A missing name is no error.
func (d *Dir) RemoveAll(name string) error {
	if err := checkName(name); err != nil {
		return err
	}
	return d.withPath(name, d.root.RemoveAll(name))
}

// Rename gives the entry from the name to.
func (d *Dir) Rename(from, to string) error {
	if err := errors.Join(checkName(from), checkName(to)); err != nil {
		return err
	}
	return d.withPath(to, d.root.Rename(from, to))
}

// Symlink makes the symbolic link name to target. The target is not checked.
func (d *Dir) Symlink(target, name string) error {
	if err := checkName(name); err != nil {
		return err
	}
	return d.withPath(name, d.root.Symlink(target, name))
}

// Readlink returns the target of the symbolic link name.
func (d *Dir) Readlink(name string) (string, error) {
	if err := checkName(name); err != nil {
		return "", err
	}
	target, err := d.root.Readlink(name)
	return target, d.withPath(name, err)
}

// WriteFile is Dir.WriteFile without an owner for a path below base.
func WriteFile(base, path string, contents []byte, perm os.FileMode) error {
	d, name, err := openParent(base, path)
	if err != nil {
		return err
	}
	defer d.Close()
	return d.WriteFile(name, contents, perm, NoOwner)
}

// ReadFile is Dir.ReadFile for a path below base.
func ReadFile(base, path string) ([]byte, error) {
	f, err := Open(base, path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	return io.ReadAll(f)
}

// Open is Dir.Open for a path below base.
func Open(base, path string) (*os.File, error) {
	d, name, err := openParent(base, path)
	if err != nil {
		return nil, err
	}
	defer d.Close()
	return d.Open(name)
}

// OpenAppend is Dir.OpenAppend for a path below base.
func OpenAppend(base, path string, perm os.FileMode) (*os.File, error) {
	d, name, err := openParent(base, path)
	if err != nil {
		return nil, err
	}
	defer d.Close()
	return d.OpenAppend(name, perm)
}

// RemoveAll is Dir.RemoveAll for a path below base. It is no error when a
// directory on the way is missing.
func RemoveAll(base, path string) error {
	d, name, err := openParent(base, path)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	defer d.Close()
	return d.RemoveAll(name)
}
