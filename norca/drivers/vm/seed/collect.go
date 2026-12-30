// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package seed

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path"
	"slices"
	"strings"

	"github.com/bacanoo-io/norca/norca/helper/taskfs"
)

// Limits of what one task can bring. The number of files and the length of a path
// have one too, because the client holds all of it in memory. A longer path does
// not fit into a guest with the directory in front of it.
const (
	MaxFiles   = 16 << 20
	maxEntries = 10000
	maxPath    = 1024
)

var (
	errTooMuch = fmt.Errorf("the files of the task have more than %d MiB together, the limit of the seed disk", MaxFiles>>20)
	errTooMany = fmt.Errorf("too many files and directories: the seed disk takes %d", maxEntries)
	errTooLong = fmt.Errorf("the path is longer than %d bytes", maxPath)
)

// Collect reads the files of a task that go to its VM: all below local/ and
// secrets/ of taskDir. A path in skip, such as "secrets/api.sock", is left out
// with all that is below it. The client puts its own socket there for each task,
// so a caller has to name it.
//
// A task, and an artifact that it loads, can put anything into these directories,
// and the client reads them as root. So nothing but directories and files with one
// name is opened, and anything else is an error. An error has the path in the
// directory of the task, and never what is in a file.
func Collect(taskDir string, skip ...string) ([]File, error) {
	c := collector{entries: maxEntries, skip: map[string]bool{}}
	for _, p := range skip {
		c.skip[path.Clean(p)] = true
	}
	if err := c.collect(taskDir); err != nil {
		return nil, err
	}
	return c.files, nil
}

type collector struct {
	skip    map[string]bool
	entries int // that may still come

	files []File
	bytes int64 // of all files
}

func (c *collector) collect(taskDir string) error {
	top, err := taskfs.OpenDir(taskDir, taskDir)
	if err != nil {
		return withoutHostPath(".", err)
	}
	defer top.Close()
	for _, name := range []string{localDir, secretsDir} {
		if c.skip[name] {
			continue
		}
		err := c.directory(top, name, name)
		if errors.Is(err, errMissing) {
			continue
		}
		if err != nil {
			return err
		}
	}
	return nil
}

// errMissing says that a directory is not there. A name that goes away later is
// another error: then something changes the files while they are read.
var errMissing = errors.New("missing")

// directory reads the directory name of parent, which is rel below the directory
// of the task.
func (c *collector) directory(parent *taskfs.Dir, name, rel string) error {
	fi, err := parent.Lstat(name)
	if errors.Is(err, fs.ErrNotExist) {
		return errMissing
	}
	if err != nil {
		return withoutHostPath(rel, err)
	}
	if !fi.IsDir() {
		return fmt.Errorf("%q is %s, not a directory", rel, typeName(fi.Mode()))
	}
	dir, err := parent.OpenDir(name)
	if err != nil {
		return withoutHostPath(rel, err)
	}
	defer dir.Close()

	names, err := c.names(dir, rel)
	if err != nil {
		return err
	}
	if len(names) == 0 && rel != localDir && rel != secretsDir {
		c.files = append(c.files, File{Path: rel, Mode: fs.ModeDir | fi.Mode().Perm()})
	}
	for _, name := range names {
		if err := c.entry(dir, name, rel+"/"+name); err != nil {
			return err
		}
	}
	return nil
}

// names returns the sorted names in the directory. It stops when there are too
// many, before it has all of them in memory.
func (c *collector) names(dir *taskfs.Dir, rel string) ([]string, error) {
	f, err := dir.File()
	if err != nil {
		return nil, withoutHostPath(rel, err)
	}
	defer f.Close()
	var names []string
	for {
		some, err := f.Readdirnames(256)
		for _, name := range some {
			if c.skip[rel+"/"+name] {
				continue
			}
			if c.entries--; c.entries < 0 {
				return nil, fmt.Errorf("%q: %w", rel, errTooMany)
			}
			names = append(names, name)
		}
		if err == io.EOF {
			slices.Sort(names)
			return names, nil
		}
		if err != nil {
			return nil, withoutHostPath(rel, err)
		}
	}
}

func (c *collector) entry(dir *taskfs.Dir, name, rel string) error {
	if len(rel) > maxPath {
		return fmt.Errorf("%q: %w", rel, errTooLong)
	}
	fi, err := dir.Lstat(name)
	if err != nil {
		return withoutHostPath(rel, err)
	}
	switch {
	case fi.IsDir():
		if err := c.directory(dir, name, rel); err != nil {
			if errors.Is(err, errMissing) {
				return withoutHostPath(rel, fs.ErrNotExist)
			}
			return err
		}
		return nil
	case fi.Mode().IsRegular():
		return c.file(dir, name, rel)
	default:
		return fmt.Errorf("%q is %s: the seed disk takes only files and directories", rel, typeName(fi.Mode()))
	}
}

func (c *collector) file(dir *taskfs.Dir, name, rel string) error {
	f, err := dir.OpenSingle(name)
	if err != nil {
		return withoutHostPath(rel, err)
	}
	defer f.Close()
	fi, err := f.Stat()
	if err != nil {
		return withoutHostPath(rel, err)
	}
	data, err := readUpTo(f, fi.Size(), MaxFiles-c.bytes)
	if err != nil {
		return withoutHostPath(rel, err)
	}
	c.bytes += int64(len(data))
	c.files = append(c.files, File{Path: rel, Mode: fi.Mode().Perm(), Data: data})
	return nil
}

// readUpTo reads a file that had this size a moment ago. When it has more than
// left, then or now, it is an error.
func readUpTo(r io.Reader, size, left int64) ([]byte, error) {
	if size > left {
		return nil, errTooMuch
	}
	var buf bytes.Buffer
	buf.Grow(int(max(size, 0)) + bytes.MinRead) // so a file that stays is read without a copy
	if _, err := buf.ReadFrom(io.LimitReader(r, left+1)); err != nil {
		return nil, err
	}
	if int64(buf.Len()) > left {
		return nil, errTooMuch
	}
	return buf.Bytes(), nil
}

// withoutHostPath returns the error with the path rel in the directory of the
// task. The errors of the system have the path on the host, which is not for the
// user of a job.
func withoutHostPath(rel string, err error) error {
	if errors.Is(err, taskfs.ErrWrongType) {
		return fmt.Errorf("%q has more than one name (hard link), or it was exchanged while it was read", rel)
	}
	if pathErr, ok := errors.AsType[*os.PathError](err); ok {
		err = pathErr.Err
	}
	return fmt.Errorf("%q: %w", rel, err)
}

func typeName(mode fs.FileMode) string {
	switch {
	case mode&fs.ModeSymlink != 0:
		return "a symbolic link"
	case mode.IsRegular():
		return "a file"
	case mode&fs.ModeNamedPipe != 0:
		return "a pipe"
	case mode&fs.ModeSocket != 0:
		return "a socket"
	case mode&fs.ModeDevice != 0:
		return "a device"
	default:
		return "a special file"
	}
}

// checkPath checks the path of a file in a guest, below local/ or secrets/.
func checkPath(p string) error {
	if len(p) > maxPath {
		return fmt.Errorf("%q: %w", p, errTooLong)
	}
	top, below, _ := strings.Cut(p, "/")
	if top != localDir && top != secretsDir {
		return fmt.Errorf("%q is not a path below %s/ or %s/", p, localDir, secretsDir)
	}
	for part := range strings.SplitSeq(below, "/") {
		if part == "" || part == "." || part == ".." {
			return fmt.Errorf("%q is not a clean path below %s/ or %s/", p, localDir, secretsDir)
		}
	}
	return nil
}
