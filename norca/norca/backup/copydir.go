// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package backup

import (
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"syscall"
	"time"
)

// copyDir is the directory that gets a copy. It is held open: whatever its path leads to later, as
// after a mount or when a link changes, the files are written, read and removed in the directory
// that was checked. It replaces nothing, and it knows what it has made, so that after an error it
// removes only that. The methods of a destination that use the path are not for a copy.
type copyDir struct {
	*dirDestination

	held *os.Root // nil as long as the directory is not made
	own  bool     // this copy has made the directory itself
	made []*madeFile
}

// madeFile is a file or a directory that a copy has made.
type madeFile struct {
	name string // below the directory of the copy, with slashes
	dir  bool

	// info is the one that a file had when this copy closed it.
	info fs.FileInfo

	// others is set when it is, or has, something that this copy did not write.
	others bool
}

// openCopyDir opens an empty directory that others can't change. One that is not there yet is made
// later, in a directory that exists.
func openCopyDir(ctx context.Context, dir string) (*copyDir, error) {
	dest, err := newDirDestination(&DestinationConfig{Name: "copy", Path: dir, Prefix: "/"}, "")
	if err != nil {
		return nil, err
	}
	d := &copyDir{dirDestination: dest}
	if err := d.open(ctx); err != nil {
		d.close()
		return nil, err
	}
	return d, nil
}

func (d *copyDir) open(ctx context.Context) error {
	return d.do(ctx, func() error {
		dir := d.root
		info, err := os.Stat(dir)
		isNew := errors.Is(err, fs.ErrNotExist)
		if isNew {
			dir = filepath.Dir(dir)
			info, err = os.Stat(dir)
		}
		if err != nil {
			return err
		}
		if !info.IsDir() {
			return fmt.Errorf("%s is not a directory", dir)
		}
		if isNew {
			return nil
		}
		if d.held, err = os.OpenRoot(dir); err != nil {
			return err
		}
		if info, err = d.held.Stat("."); err != nil {
			return err
		}
		err = checkOnlyOurs(dir, info, os.Geteuid(), func() (bool, error) { return hasACL(d.held) })
		if err != nil {
			return err
		}
		return d.checkNothingBut("")
	})
}

// close closes the directory, but not while a call that was given up can still use it.
func (d *copyDir) close() {
	_ = d.do(context.Background(), func() error {
		if d.held != nil {
			return d.held.Close()
		}
		return nil
	})
}

// checkNothingBut returns an error if there is something in the directory besides one name.
func (d *copyDir) checkNothingBut(name string) error {
	entries, err := fs.ReadDir(d.held.FS(), ".")
	for _, e := range entries {
		if e.Name() != name {
			return fmt.Errorf("it must be new or empty, but it has %q", e.Name())
		}
	}
	return err
}

// checkPath returns an error if the path of the directory leads to another one by now.
func (d *copyDir) checkPath() error {
	held, err := d.held.Stat(".")
	if err != nil {
		return err
	}
	info, err := os.Stat(d.root)
	if err != nil {
		return err
	}
	if !os.SameFile(held, info) {
		return errors.New("it leads to another directory now, as after a mount")
	}
	return nil
}

// makeFolder makes the folder of a backup, and before it the directory itself if that is new. All
// are private. Of two runs with the same directory one ends here, before it writes a file: the one
// that can't make the directory or the one of the year, or that finds another year beside its own.
func (d *copyDir) makeFolder(ctx context.Context, folder string) error {
	return d.do(ctx, func() error {
		if d.held == nil {
			// If it is there by now, somebody else has made it, and nobody has looked at its rights.
			err := mkdirPrivate(d.root)
			if err != nil {
				return err
			}
			d.own = true
			if d.held, err = os.OpenRoot(d.root); err != nil {
				return err
			}
		}
		name := ""
		for part := range strings.SplitSeq(folder, "/") {
			name = path.Join(name, part)
			if err := mkdirPrivateAt(d.held, name); err != nil {
				return err
			}
			d.made = append(d.made, &madeFile{name: name, dir: true})
		}
		return d.checkNothingBut(d.made[0].name)
	})
}

// Put writes an object under its own name from the start. A rename from a temporary name could
// replace a file of somebody else, and half a file does no harm: without the manifest, which is the
// last one, there is no backup.
func (d *copyDir) Put(ctx context.Context, key string, r io.Reader, size int64, _ string) error {
	return d.do(ctx, func() error {
		if err := d.write(ctx, key, r, size); err != nil {
			return fmt.Errorf("failed to write %s: %w", d.Location(key), err)
		}
		return nil
	})
}

func (d *copyDir) write(ctx context.Context, key string, r io.Reader, size int64) error {
	f, err := d.held.OpenFile(key, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if errors.Is(err, fs.ErrExist) {
		return errors.New("it is there already, and not from this run")
	}
	if err != nil {
		return err
	}
	file := &madeFile{name: key}
	d.made = append(d.made, file)
	if file.info, err = f.Stat(); err != nil {
		f.Close()
		return err
	}
	werr := writeObject(ctx, f, r, size)
	// Only now, and also after an error: a network disk can change the time at the close.
	info, err := d.look(key)
	if err == nil && os.SameFile(file.info, info) {
		// A time that no later write gives, also where the clock goes in steps of two seconds, as on
		// a USB disk. Some network disks refuse it, and then the time of the write has to do.
		at := time.Now().Add(-2 * time.Second).Truncate(time.Second)
		if d.held.Chtimes(key, time.Time{}, at) == nil {
			info, err = d.look(key)
		}
	}
	if err == nil && !os.SameFile(file.info, info) {
		err = errors.New("another program has put its own file there")
	}
	if err == nil {
		file.info = info
	}
	if werr != nil {
		return werr
	}
	if err != nil {
		return err
	}
	return syncDir(d.held.Open, path.Dir(key))
}

// look returns what is at a name now. It opens a file for that: the client of a network disk can go on
// for a while with a time of its own for a file that it wrote, but at an open it asks the server.
func (d *copyDir) look(name string) (fs.FileInfo, error) {
	info, err := d.held.Lstat(name)
	if err != nil || !info.Mode().IsRegular() {
		return info, err
	}
	f, err := d.held.Open(name)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	return f.Stat()
}

// Get opens an object of the copy.
func (d *copyDir) Get(ctx context.Context, key string) (io.ReadCloser, error) {
	return d.get(ctx, key, d.held.Open, key)
}

// removeTime is how long the removal of a copy is tried on Windows.
const removeTime = 3 * time.Second

// leftover is what is still there after the removal of a copy.
type leftover struct {
	own     []string // could not be removed; a directory has nothing of others in it
	changed []string // files that are not as the copy left them
	err     error    // the first one of the removal
	path    error    // says why the path does not lead to the directory any more
	empty   bool     // the directory itself, which this copy made and does not find by its path
}

// undo removes what this copy has made, and nothing else. It returns the error that ended the
// copy, with what is left if something is.
func (d *copyDir) undo(ctx context.Context, err error) error {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), cleanupTimeout)
	defer cancel()
	d.settle(ctx)
	left, uerr := value(ctx, d.dirDestination, func() (*leftover, error) { return d.removeMade(), nil })
	if uerr != nil {
		return fmt.Errorf("%w; files of this run can still be in %s: %w", err, quoted(d.root), uerr)
	}

	where := func(names []string) string {
		var paths []string
		for _, name := range names {
			if name = filepath.FromSlash(name); left.path == nil {
				name = filepath.Join(d.root, name)
			}
			paths = append(paths, quoted(name))
		}
		if left.path == nil {
			return strings.Join(paths, " and ")
		}
		// Nobody must look for them, and delete something, where the path leads to now.
		return fmt.Sprintf("%s in the directory that was at %s when this run began", strings.Join(paths, " and "), quoted(d.root))
	}
	if len(left.own) > 0 {
		err = fmt.Errorf("%w; before the next run delete %s, which this run could not remove: %w", err, where(left.own), left.err)
	}
	if len(left.changed) > 0 {
		err = fmt.Errorf("%w; not removed, because another program may have changed it: %s", err, where(left.changed))
	}
	if left.empty {
		err = fmt.Errorf("%w; an empty directory can be left, the one that was at %s when this run made it", err, quoted(d.root))
	}
	return err
}

// removeMade removes what this copy has made, the last one first.
func (d *copyDir) removeMade() *leftover {
	left := &leftover{}
	start := time.Now()
	try := func(name string, remove func() error) {
		err := remove()
		// Windows refuses it while another program reads a file, as a virus scanner does with
		// new ones.
		for err != nil && runtime.GOOS == "windows" && time.Since(start) < removeTime {
			time.Sleep(50 * time.Millisecond)
			err = remove()
		}
		if err == nil {
			return
		}
		if left.err == nil {
			left.err = err
		}
		// A directory stands for all that is left in it.
		left.own = slices.DeleteFunc(left.own, func(n string) bool { return strings.HasPrefix(n, name+"/") })
		left.own = append(left.own, name)
	}

	for _, file := range slices.Backward(d.made) {
		try(file.name, func() error { return d.remove(file) })
		if file.others && !file.dir {
			left.changed = append(left.changed, file.name)
		}
	}
	if d.held != nil {
		left.path = d.checkPath()
	}
	if d.own && left.path != nil {
		entries, err := fs.ReadDir(d.held.FS(), ".") // Linux gives an error for one that is removed
		left.empty = err == nil && len(entries) == 0
	}
	if d.own && left.path == nil {
		d.close() // or Windows does not remove it
		try(".", func() error {
			err := syscall.Rmdir(d.root) // os.Remove would remove a file too
			if entries, _ := os.ReadDir(d.root); len(entries) > 0 {
				return nil // it is in use, or what is left in it is told already
			}
			return err
		})
	}
	return left
}

// remove removes a file if it is still the one that this copy wrote, and a directory if nobody
// else has something in it.
func (d *copyDir) remove(file *madeFile) error {
	info, err := d.look(file.name)
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	if info.IsDir() != file.dir || !file.dir && !unchanged(file.info, info) {
		file.others = true
		return nil
	}
	err = d.held.Remove(file.name)
	if err != nil && file.dir && d.hasOthers(file.name) {
		file.others = true
		return nil
	}
	return err
}

// unchanged reports whether a file is the same one, with the same content as far as its size and
// its time tell. The time is needed: a program that writes over a file, as cp does, leaves the same
// one, and two files with the name latest.json often have the same size.
func unchanged(before, now fs.FileInfo) bool {
	return os.SameFile(before, now) && before.Size() == now.Size() && before.ModTime().Equal(now.ModTime())
}

// hasOthers reports whether something in a directory is not from this copy.
func (d *copyDir) hasOthers(dir string) bool {
	entries, _ := fs.ReadDir(d.held.FS(), dir)
	return slices.ContainsFunc(entries, func(e fs.DirEntry) bool {
		return !slices.ContainsFunc(d.made, func(file *madeFile) bool {
			return !file.others && file.name == path.Join(dir, e.Name())
		})
	})
}
