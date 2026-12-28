// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package mtlsproxy

import (
	"errors"
	"fmt"
	"math/rand/v2"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"sync/atomic"

	"github.com/hashicorp/go-hclog"

	"github.com/bacanoo-io/norca/norca/helper/taskfs"
	"github.com/bacanoo-io/norca/norca/helper/users"
)

// File is a file of a set written by a FileSetWriter.
type File struct {
	// Name is the name of the file in the directory.
	Name string

	// Contents are the bytes of the file.
	Contents []byte
}

// fileSetLinks says whether file sets are written with symlinks. Windows
// clients replace the files one by one: creating a symlink needs a
// privilege there, and a symlink to a directory can't be renamed over
// another one.
var fileSetLinks = runtime.GOOS != "windows"

// FileSetWriter replaces the files of a directory that Envoy watches
// (watched_directory), such as a certificate and its key, so that each
// replacement is one move into the directory: Envoy reloads the files on
// every file moved into it, and a reload between the moves of two files
// that belong together reads a pair that doesn't match.
//
// A set named "link" with the files link-cert.pem and link-key.pem is laid
// out as the Kubernetes atomic writer does it:
//
//	link-cert.pem -> ..link/link-cert.pem
//	link-key.pem  -> ..link/link-key.pem
//	..link        -> ..link-123456789
//	..link-123456789/link-cert.pem
//	..link-123456789/link-key.pem
//
// A new version of the set is written into a new directory, then a new
// ..link is renamed over the old one: one move, after which every path reads
// the new files. The links are relative, so they resolve in a container or
// a chroot that mounts the directory elsewhere. The directory of the previous
// version stays until the next replacement, for a reader that is still
// reading it; older ones are removed.
//
// Files that are regular files from an older client are replaced without a
// mismatch: their current contents become a version of the set first, then
// each file is replaced by its link, one move each that keeps the contents,
// then the new version is swapped in.
//
// Where symlinks are not available (Windows, or creating one fails), the
// files are replaced one by one in their order, each atomically, which is
// logged once at debug level.
//
// The writer has no lock: its user serializes the writes of a directory.
type FileSetWriter struct {
	// Dir is the directory, for example the mtls directory of a task.
	Dir string

	// AllocDir is the directory of the allocation, above Dir. The task can
	// change everything below it, so no link there is followed (taskfs), but
	// for the links of a set, which are read and checked. Empty means that Dir
	// belongs to the client.
	AllocDir string

	// Logger logs the fallback to single files and failed clean-ups.
	Logger hclog.Logger

	// direct is set when sets are written as single files.
	direct     atomic.Bool
	directOnce sync.Once

	// symlink creates a symlink; nil means the one of the directory. Tests make it fail.
	symlink func(oldname, newname string) error

	// moved is called after each rename into Dir, with the name moved to.
	// Tests check what a reader sees at each move.
	moved func(name string)
}

// symlinkError is a failure to create a symlink: the writer falls back to
// single files.
type symlinkError struct {
	err error
}

func (e *symlinkError) Error() string { return e.err.Error() }
func (e *symlinkError) Unwrap() error { return e.err }

// Write replaces the files of the set name, owned by user like
// users.WriteFileFor makes them. files are in the order in which they are
// written one by one where symlinks are not available: a file whose reader
// expects another one to match it comes last (the key before the
// certificate).
func (w *FileSetWriter) Write(name, user string, files []File) error {
	if !fileSetLinks {
		w.fallBack("symlinks are not used on Windows", nil)
	}
	dir, err := openDir(w.AllocDir, w.Dir)
	if err != nil {
		return err
	}
	defer dir.Close()
	if !w.direct.Load() {
		err := w.writeLinked(dir, name, user, files)
		var linkErr *symlinkError
		if !errors.As(err, &linkErr) {
			return err
		}
		w.fallBack("creating a symlink failed", linkErr.err)
	}
	for _, f := range files {
		if err := w.writeFile(dir, f.Name, user, f.Contents); err != nil {
			return err
		}
	}
	return nil
}

// fallBack makes the writer replace sets file by file from now on, and logs
// it the first time.
func (w *FileSetWriter) fallBack(reason string, err error) {
	w.direct.Store(true)
	w.directOnce.Do(func() {
		args := []any{"dir", w.Dir, "reason", reason}
		if err != nil {
			args = append(args, "error", err)
		}
		w.logger().Debug("replacing the files of a set one by one, not with one move", args...)
	})
}

// writeLinked writes a version of the set and swaps it in, after turning
// regular files of the set into links. A *symlinkError says that symlinks
// can't be created.
func (w *FileSetWriter) writeLinked(dir *taskfs.Dir, name, user string, files []File) error {
	if !w.linked(dir, name, files) {
		current, ok := w.current(dir, files)
		if !ok {
			// The first write, or a set with a file missing: there is no
			// current set to keep.
			if err := w.publish(dir, name, user, files); err != nil {
				return err
			}
			return w.link(dir, name, files)
		}
		// Regular files of an older layout become links to a version with
		// their current contents, one move each that keeps what a reader
		// sees; then the new version is swapped in.
		if err := w.publish(dir, name, user, current); err != nil {
			return err
		}
		if err := w.link(dir, name, files); err != nil {
			return err
		}
	}
	return w.publish(dir, name, user, files)
}

// linked returns whether every file of the set is the link into the stable
// link of the set.
func (w *FileSetWriter) linked(dir *taskfs.Dir, name string, files []File) bool {
	for _, f := range files {
		target, err := dir.Readlink(f.Name)
		if err != nil || target != linkTarget(name, f.Name) {
			return false
		}
	}
	return true
}

// current returns the files of the set as they are now, and false if one of
// them can't be read.
func (w *FileSetWriter) current(dir *taskfs.Dir, files []File) ([]File, bool) {
	out := make([]File, 0, len(files))
	for _, f := range files {
		b, err := readFileSet(dir, f.Name)
		if err != nil {
			return nil, false
		}
		out = append(out, File{Name: f.Name, Contents: b[0]})
	}
	return out, true
}

// publish writes files into a new version directory of the set and renames
// a link to it over the stable link of the set. The version the stable link
// pointed to stays; older versions are removed.
func (w *FileSetWriter) publish(dir *taskfs.Dir, name, user string, files []File) error {
	vdir, version, err := dir.MkdirTemp(versionPrefix(name))
	if err != nil {
		return fmt.Errorf("failed to create a directory for %s: %w", name, err)
	}
	defer vdir.Close()
	if err := w.fill(dir, vdir, user, files); err != nil {
		_ = dir.RemoveAll(version)
		return err
	}
	prev, _ := dir.Readlink(stableName(name))
	if err := w.replaceLink(dir, name, version, stableName(name)); err != nil {
		_ = dir.RemoveAll(version)
		return err
	}
	w.prune(dir, name, version, prev)
	return nil
}

// fill writes the files of a version into its directory vdir, which gets
// the permissions of Dir: the version directory doesn't widen the access to
// a file, whose owner and mode are those of users.WriteFileFor.
func (w *FileSetWriter) fill(dir, vdir *taskfs.Dir, user string, files []File) error {
	info, err := dir.Stat()
	if err != nil {
		return err
	}
	if err := vdir.Chmod(info.Mode().Perm()); err != nil {
		return err
	}
	for _, f := range files {
		if err := users.WriteFileFor(w.logger(), vdir, f.Name, f.Contents, user); err != nil {
			return fmt.Errorf("failed to write %s: %w", f.Name, err)
		}
	}
	return nil
}

// link makes each file of the set the link into the stable link of the
// set, in the order of files. Each one is one move; a file that is already
// the link stays.
func (w *FileSetWriter) link(dir *taskfs.Dir, name string, files []File) error {
	for _, f := range files {
		target := linkTarget(name, f.Name)
		if cur, err := dir.Readlink(f.Name); err == nil && cur == target {
			continue
		}
		if err := w.replaceLink(dir, name, target, f.Name); err != nil {
			return err
		}
	}
	return nil
}

// replaceLink creates a symlink to target next to entry and renames it over
// entry.
func (w *FileSetWriter) replaceLink(dir *taskfs.Dir, name, target, entry string) error {
	tmp := fmt.Sprintf("%s%d", tmpPrefix(name), rand.Uint32())
	symlink := w.symlink
	if symlink == nil {
		symlink = dir.Symlink
	}
	if err := symlink(target, tmp); err != nil {
		return &symlinkError{err: err}
	}
	if err := dir.Rename(tmp, entry); err != nil {
		_ = dir.Remove(tmp)
		return fmt.Errorf("failed to replace %s: %w", entry, err)
	}
	w.afterMove(entry)
	return nil
}

// prune removes the version directories of the set but keep, and the
// temporary links a crash left behind. A failure is logged: the new version
// is in place.
func (w *FileSetWriter) prune(dir *taskfs.Dir, name string, keep ...string) {
	entries, err := dir.ReadDir()
	if err != nil {
		w.logger().Warn("failed to list the old versions of a set of files", "dir", w.Dir, "set", name, "error", err)
		return
	}
	for _, e := range entries {
		n := e.Name()
		if !isSetEntry(name, n) || n == stableName(name) || slices.Contains(keep, n) {
			continue
		}
		if err := dir.RemoveAll(n); err != nil {
			w.logger().Warn("failed to remove an old version of a set of files", "dir", w.Dir, "entry", n, "error", err)
		}
	}
}

// Remove removes the files of the set name, its stable link and its version
// directories.
func (w *FileSetWriter) Remove(name string, files ...string) error {
	dir, err := openDir(w.AllocDir, w.Dir)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	defer dir.Close()
	var errs []error
	for _, f := range append(slices.Clone(files), stableName(name)) {
		if err := dir.Remove(f); err != nil && !errors.Is(err, os.ErrNotExist) {
			errs = append(errs, err)
		}
	}
	entries, err := dir.ReadDir()
	errs = append(errs, err)
	for _, e := range entries {
		if isSetEntry(name, e.Name()) {
			errs = append(errs, dir.RemoveAll(e.Name()))
		}
	}
	return errors.Join(errs...)
}

// WriteFile atomically replaces the single file name of Dir, owned by user
// like users.WriteFileFor makes it, with one move.
func (w *FileSetWriter) WriteFile(name, user string, contents []byte) error {
	dir, err := openDir(w.AllocDir, w.Dir)
	if err != nil {
		return err
	}
	defer dir.Close()
	return w.writeFile(dir, name, user, contents)
}

func (w *FileSetWriter) writeFile(dir *taskfs.Dir, name, user string, contents []byte) error {
	if err := users.WriteFileFor(w.logger(), dir, name, contents, user); err != nil {
		return fmt.Errorf("failed to write %s: %w", name, err)
	}
	w.afterMove(name)
	return nil
}

func (w *FileSetWriter) afterMove(name string) {
	if w.moved != nil {
		w.moved(name)
	}
}

func (w *FileSetWriter) logger() hclog.Logger {
	return loggerOrNull(w.Logger)
}

func loggerOrNull(l hclog.Logger) hclog.Logger {
	if l == nil {
		return hclog.NewNullLogger()
	}
	return l
}

// ReadFileSet reads files of dir that a FileSetWriter wrote as a set, all of
// the same version: they are read from the directory the first one leads to, so a
// swap in the meantime doesn't mix two versions. Files written one by one (without
// symlinks) are read from dir. allocDir is that of FileSetWriter.
func ReadFileSet(allocDir, dir string, names ...string) ([][]byte, error) {
	if len(names) == 0 {
		return nil, nil
	}
	d, err := openDir(allocDir, dir)
	if err != nil {
		return nil, err
	}
	defer d.Close()
	return readFileSet(d, names...)
}

// readFileSet doesn't follow the links of the set, which the task can replace: it
// opens the version directory that they name, in dir itself.
func readFileSet(dir *taskfs.Dir, names ...string) ([][]byte, error) {
	from := dir
	fi, err := dir.Lstat(names[0])
	if err != nil {
		return nil, err
	}
	if fi.Mode()&os.ModeSymlink != 0 {
		target, err := dir.Readlink(names[0])
		if err != nil {
			return nil, err
		}
		stable, file := filepath.Split(target)
		stable = filepath.Clean(stable)
		set, ok := strings.CutPrefix(stable, "..")
		if !ok || set == "" || file != names[0] {
			return nil, fmt.Errorf("%s is no link of a set of files", dir.Path(names[0]))
		}
		version, err := dir.Readlink(stable)
		if err != nil {
			return nil, err
		}
		if !strings.HasPrefix(version, versionPrefix(set)) {
			return nil, fmt.Errorf("%s is no link of a set of files", dir.Path(stable))
		}
		if from, err = dir.OpenDir(version); err != nil {
			return nil, err
		}
		defer from.Close()
	}
	out := make([][]byte, 0, len(names))
	for _, name := range names {
		b, err := from.ReadFile(name)
		if err != nil {
			return nil, err
		}
		out = append(out, b)
	}
	return out, nil
}

// The names of a set in its directory, all starting with "..": hidden from
// the globs of a shell, and none ends in a file extension.

// stableName is the link to the current version of the set.
func stableName(set string) string { return ".." + set }

// versionPrefix starts the names of the version directories of the set.
func versionPrefix(set string) string { return ".." + set + "-" }

// tmpPrefix starts the names of the temporary links of the set.
func tmpPrefix(set string) string { return ".." + set + ".tmp-" }

// linkTarget is the target of the link of file in the directory.
func linkTarget(set, file string) string { return filepath.Join(stableName(set), file) }

// isSetEntry returns whether entry is a version directory or a temporary
// link of the set.
func isSetEntry(set, entry string) bool {
	return strings.HasPrefix(entry, versionPrefix(set)) || strings.HasPrefix(entry, tmpPrefix(set))
}
