// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package fetch

import (
	"bytes"
	"cmp"
	"errors"
	"io"
	"io/fs"
	"path"
	"slices"
	"sync"
	"time"

	git "github.com/go-git/go-git/v5"
	"github.com/go-git/go-git/v5/plumbing"
	"github.com/go-git/go-git/v5/plumbing/filemode"
	"github.com/go-git/go-git/v5/plumbing/object"
	"github.com/go-git/go-git/v5/plumbing/storer"
)

// opOpen is the operation of a path error of opening a file.
const opOpen = "open"

// commitFS is the files of the tree of a commit as an extract of it has
// them (writeTree), read of the objects of git when they are opened rather
// than written first: regular files and the directories that hold one, no
// links nor submodules. A file counts against the limits of the fetcher
// when it is first read; past them, on an object that can't be read, and
// on two entries of one name, nothing more is read and failure holds the
// error. On Windows names (windows) a name this machine can't hold can't
// be opened, nor the directory that holds one (as skippedFS).
//
// It reads the objects of a repository that is not to change while it is
// used: close it before the repository is given back.
type commitFS struct {
	mu      sync.Mutex
	objects storer.EncodedObjectStorer
	windows bool
	budget  treeBudget
	// dirs are the trees of the directories found, "." the root.
	dirs map[string]*object.Tree
	// held are what the trees looked into hold, by their hash.
	held map[plumbing.Hash]heldFiles
	// data are the files read, each counted once.
	data map[string][]byte
	// err is the failure that stops the reading (fail).
	err error
	// closed is set when the lock of the repository is given back.
	closed bool
}

// newCommitFS returns the files of the tree of the commit of r.
func newCommitFS(r *git.Repository, commit string, limits Limits, windows bool) (*commitFS, error) {
	h, err := commitHash(commit)
	if err != nil {
		return nil, err
	}

	c, err := r.CommitObject(h)
	if err != nil {
		return nil, err
	}

	root, err := c.Tree()
	if err != nil {
		return nil, err
	}

	return &commitFS{
		objects: r.Storer,
		windows: windows,
		budget:  treeBudget{limits: limits},
		dirs:    map[string]*object.Tree{".": root},
		held:    map[plumbing.Hash]heldFiles{},
		data:    map[string][]byte{},
	}, nil
}

// close ends the use of the files: nothing is read of them after.
func (c *commitFS) close() {
	c.mu.Lock()
	defer c.mu.Unlock()

	c.closed = true
}

// failure is the error that stopped the reading of the files: past a limit
// of the fetcher, of an object of git, or two entries of one name; nil
// when none did.
func (c *commitFS) failure() error {
	c.mu.Lock()
	defer c.mu.Unlock()

	return c.err
}

// fail records err as the failure of the files when it is the first; c.mu
// is held.
func (c *commitFS) fail(err error) error {
	if c.err == nil {
		c.err = err
	}

	return err
}

// Open opens a file or a directory of the tree.
func (c *commitFS) Open(name string) (fs.File, error) {
	if !fs.ValidPath(name) {
		return nil, &fs.PathError{Op: opOpen, Path: name, Err: fs.ErrInvalid}
	}

	c.mu.Lock()
	defer c.mu.Unlock()

	switch {
	case c.closed:
		return nil, &fs.PathError{Op: opOpen, Path: name, Err: fs.ErrClosed}
	case c.err != nil:
		return nil, &fs.PathError{Op: opOpen, Path: name, Err: c.err}
	case name != "." && !holdable(name, c.windows):
		return nil, &fs.PathError{Op: opOpen, Path: notHeld(name), Err: ErrNameNotHeld}
	}

	if name == "." {
		return c.openDir(name)
	}

	parent, err := c.dir(path.Dir(name))
	if err != nil || parent == nil {
		return nil, c.notThere(name, err)
	}

	e, err := parent.FindEntry(path.Base(name))
	if err != nil {
		return nil, c.notThere(name, err)
	}

	switch {
	case e.Mode == filemode.Dir:
		return c.openDir(name)
	case isFile(e.Mode):
		return &commitBlob{fsys: c, name: name, hash: e.Hash}, nil
	default:
		return nil, &fs.PathError{Op: opOpen, Path: name, Err: fs.ErrNotExist}
	}
}

// notThere is the error of a name the tree does not have, or of an object
// that could not be read while looking for it.
func (c *commitFS) notThere(name string, err error) error {
	if err == nil || errors.Is(err, object.ErrEntryNotFound) {
		return &fs.PathError{Op: opOpen, Path: name, Err: fs.ErrNotExist}
	}

	return &fs.PathError{Op: opOpen, Path: name, Err: c.fail(err)}
}

// dir returns the tree of the directory p, nil when the tree of the commit
// has no such directory.
func (c *commitFS) dir(p string) (*object.Tree, error) {
	if t, ok := c.dirs[p]; ok {
		return t, nil
	}

	parent, err := c.dir(path.Dir(p))
	if err != nil || parent == nil {
		return nil, err
	}

	e, err := parent.FindEntry(path.Base(p))

	switch {
	case errors.Is(err, object.ErrEntryNotFound):
		return nil, nil
	case err != nil:
		return nil, err
	case e.Mode != filemode.Dir:
		return nil, nil
	}

	// An extract has a directory only when it wrote a file into it.
	if held, err := c.filesOf(e.Hash); err != nil || !held.held {
		return nil, err
	}

	t, err := object.GetTree(c.objects, e.Hash)
	if err != nil {
		return nil, err
	}

	c.dirs[p] = t

	return t, nil
}

// openDir opens the directory name, which the tree has. One that holds a
// name this machine can't hold fails on the first.
func (c *commitFS) openDir(name string) (fs.File, error) {
	t, err := c.dir(name)
	if err != nil || t == nil {
		return nil, c.notThere(name, err)
	}

	d := &commitTree{info: commitInfo{name: path.Base(name), mode: fs.ModeDir | 0o755}}

	var notHeldNames []string

	seen := map[string]bool{}

	for _, e := range t.Entries {
		mode, listed, err := c.entryMode(e)

		switch {
		case err != nil:
			return nil, c.notThere(name, err)
		case mode == 0:
			continue
		case seen[e.Name]:
			return nil, &fs.PathError{Op: opOpen, Path: path.Join(name, e.Name), Err: c.fail(errSameName)}
		}

		seen[e.Name] = true

		switch {
		case !holdable(e.Name, c.windows):
			notHeldNames = append(notHeldNames, e.Name)
		case listed:
			d.entries = append(d.entries, &commitEntry{fsys: c, info: commitInfo{name: e.Name, mode: mode}, hash: e.Hash})
		}
	}

	if len(notHeldNames) > 0 {
		return nil, &fs.PathError{Op: opOpen, Path: path.Join(name, slices.Min(notHeldNames)), Err: ErrNameNotHeld}
	}

	slices.SortFunc(d.entries, func(a, b fs.DirEntry) int { return cmp.Compare(a.Name(), b.Name()) })

	return d, nil
}

// entryMode is the mode of an entry of a tree as an extract has it, 0 for
// an entry it does not write: a link, a submodule, a directory that holds
// no regular file. listed is false also for a directory whose files all
// have names this machine can't hold: the extract records their names
// (skippedNames) and does not write the directory.
func (c *commitFS) entryMode(e object.TreeEntry) (mode fs.FileMode, listed bool, err error) {
	switch {
	case isFile(e.Mode):
		return 0o644, true, nil
	case e.Mode == filemode.Dir:
		held, err := c.filesOf(e.Hash)
		if err != nil || !held.any {
			return 0, false, err
		}

		return fs.ModeDir | 0o755, held.held, nil
	default:
		return 0, false, nil
	}
}

// isFile reports whether an entry of a tree of the mode m is a file an
// extract writes (writeTree): a regular file, executable or not.
func isFile(m filemode.FileMode) bool {
	return m == filemode.Regular || m == filemode.Executable
}

// heldFiles says what files a tree holds, at any depth: any regular file,
// and one whose name this machine can hold.
type heldFiles struct{ any, held bool }

// filesOf is what files the tree h holds.
func (c *commitFS) filesOf(h plumbing.Hash) (heldFiles, error) {
	if out, ok := c.held[h]; ok {
		return out, nil
	}

	t, err := object.GetTree(c.objects, h)
	if err != nil {
		return heldFiles{}, err
	}

	var out heldFiles

	for _, e := range t.Entries {
		switch {
		case isFile(e.Mode):
			out.any = true
			out.held = out.held || holdable(e.Name, c.windows)
		case e.Mode == filemode.Dir:
			sub, err := c.filesOf(e.Hash)
			if err != nil {
				return heldFiles{}, err
			}

			out.any = out.any || sub.any
			out.held = out.held || sub.held && holdable(e.Name, c.windows)
		}

		if out.held {
			break
		}
	}

	c.held[h] = out

	return out, nil
}

// size is the size of the blob h, as the file of it has.
func (c *commitFS) size(h plumbing.Hash) (int64, error) {
	c.mu.Lock()
	defer c.mu.Unlock()

	if c.closed {
		return 0, fs.ErrClosed
	}

	size, err := c.objects.EncodedObjectSize(h)
	if err != nil {
		return 0, c.fail(err)
	}

	return size, nil
}

// content returns the content of the file name, the blob h, read once
// within the limits of the fetcher.
func (c *commitFS) content(name string, h plumbing.Hash) ([]byte, error) {
	c.mu.Lock()
	defer c.mu.Unlock()

	if data, ok := c.data[name]; ok {
		return data, nil
	}

	switch {
	case c.closed:
		return nil, fs.ErrClosed
	case c.err != nil:
		return nil, c.err
	}

	blob, err := object.GetBlob(c.objects, h)
	if err != nil {
		return nil, c.fail(err)
	}

	if err := c.budget.file(name, blob.Size); err != nil {
		return nil, c.fail(err)
	}

	rd, err := blob.Reader()
	if err != nil {
		return nil, c.fail(err)
	}

	data, err := io.ReadAll(c.budget.reader(name, rd))
	closeErr := rd.Close()

	if err := cmp.Or(err, closeErr); err != nil {
		return nil, c.fail(err)
	}

	c.data[name] = data

	return data, nil
}

// commitInfo is the fs.FileInfo of a file or directory of a commitFS.
type commitInfo struct {
	name string
	size int64
	mode fs.FileMode
}

func (i commitInfo) Name() string       { return i.name }
func (i commitInfo) Size() int64        { return i.size }
func (i commitInfo) Mode() fs.FileMode  { return i.mode }
func (i commitInfo) ModTime() time.Time { return time.Time{} }
func (i commitInfo) IsDir() bool        { return i.mode.IsDir() }
func (i commitInfo) Sys() any           { return nil }

// commitEntry is an entry of a directory of a commitFS.
type commitEntry struct {
	fsys *commitFS
	info commitInfo
	hash plumbing.Hash
}

func (e *commitEntry) Name() string      { return e.info.name }
func (e *commitEntry) IsDir() bool       { return e.info.IsDir() }
func (e *commitEntry) Type() fs.FileMode { return e.info.mode.Type() }

// Info is the info of the entry; the size of a file is that of its blob.
func (e *commitEntry) Info() (fs.FileInfo, error) {
	info := e.info
	if info.IsDir() {
		return info, nil
	}

	size, err := e.fsys.size(e.hash)
	if err != nil {
		return nil, &fs.PathError{Op: "stat", Path: info.name, Err: err}
	}

	info.size = size

	return info, nil
}

// commitTree is a directory of a commitFS, opened.
type commitTree struct {
	info    commitInfo
	entries []fs.DirEntry
	off     int
}

func (d *commitTree) Stat() (fs.FileInfo, error) { return d.info, nil }
func (d *commitTree) Close() error               { return nil }

func (d *commitTree) Read([]byte) (int, error) {
	return 0, &fs.PathError{Op: "read", Path: d.info.name, Err: errors.New("is a directory")}
}

// ReadDir reads the entries of the directory, by name, as
// fs.ReadDirFile does.
func (d *commitTree) ReadDir(n int) ([]fs.DirEntry, error) {
	rest := d.entries[d.off:]

	if n <= 0 {
		d.off = len(d.entries)

		return slices.Clone(rest), nil
	}

	if len(rest) == 0 {
		return nil, io.EOF
	}

	n = min(n, len(rest))
	d.off += n

	return slices.Clone(rest[:n]), nil
}

// commitBlob is a file of a commitFS, opened: its content is read on its
// first read.
type commitBlob struct {
	fsys *commitFS
	name string
	hash plumbing.Hash
	r    *bytes.Reader
}

// Stat is the info of the file; its size is that of its blob.
func (f *commitBlob) Stat() (fs.FileInfo, error) {
	size, err := f.fsys.size(f.hash)
	if err != nil {
		return nil, &fs.PathError{Op: "stat", Path: f.name, Err: err}
	}

	return commitInfo{name: path.Base(f.name), size: size, mode: 0o644}, nil
}

// Read reads the content of the file.
func (f *commitBlob) Read(p []byte) (int, error) {
	if f.r == nil {
		data, err := f.fsys.content(f.name, f.hash)
		if err != nil {
			return 0, &fs.PathError{Op: "read", Path: f.name, Err: err}
		}

		f.r = bytes.NewReader(data)
	}

	return f.r.Read(p)
}

func (f *commitBlob) Close() error { return nil }
