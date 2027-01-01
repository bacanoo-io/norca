// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package fetch

import (
	"crypto/rand"
	"errors"
	"io"
	"io/fs"
	"os"
	"path/filepath"

	"github.com/go-git/go-billy/v5"
	"github.com/go-git/go-billy/v5/osfs"
	git "github.com/go-git/go-git/v5"
	"github.com/go-git/go-git/v5/plumbing/cache"
	"github.com/go-git/go-git/v5/storage/filesystem"
)

// mirrorFS is the file system of a mirror in the cache. Other runs of the
// program read a mirror while one fetches it, and go-git writes HEAD, the
// references, packed-refs and the index of a pack in place: a reader of an
// empty HEAD says that there is no repository, and a run that is killed in that
// moment leaves it so. Here a file that is opened to be written is another one,
// which takes the place of the first when it is closed.
type mirrorFS struct {
	billy.Filesystem

	dir string
}

func newMirrorFS(dir string) *mirrorFS {
	return &mirrorFS{Filesystem: osfs.New(dir), dir: dir}
}

// openMirror opens the mirror in dir for reading.
func openMirror(dir string) (*git.Repository, error) {
	return git.Open(filesystem.NewStorage(newMirrorFS(dir), cache.NewObjectLRUDefault()), nil)
}

// path is the path of a file of the mirror, never one outside of it.
func (m *mirrorFS) path(name string) string {
	return filepath.Join(m.dir, filepath.Join(string(filepath.Separator), name))
}

func (m *mirrorFS) Create(name string) (billy.File, error) {
	return m.OpenFile(name, os.O_RDWR|os.O_CREATE|os.O_TRUNC, 0o666)
}

func (m *mirrorFS) Open(name string) (billy.File, error) {
	return m.OpenFile(name, os.O_RDONLY, 0)
}

// OpenFile opens a file for reading, and makes a wholeFile of one to be written.
func (m *mirrorFS) OpenFile(name string, flag int, perm os.FileMode) (billy.File, error) {
	if flag&(os.O_WRONLY|os.O_RDWR) == 0 {
		f, err := m.open(name)
		if err != nil {
			return nil, err
		}

		return &mirrorFile{plainFile: f, name: name}, nil
	}

	removeEmpty(m.path(name))

	old, err := m.open(name)

	switch {
	case err == nil:
		defer old.Close() //nolint:errcheck // read only
	case !errors.Is(err, fs.ErrNotExist) || flag&os.O_CREATE == 0:
		return nil, err
	}

	// In the directory of the mirror, as a file in refs is a reference. Without
	// the name of the file, which can be as long as a name can be.
	tmp, err := os.OpenFile(filepath.Join(m.dir, "file.tmp-"+rand.Text()), os.O_RDWR|os.O_CREATE|os.O_EXCL, perm)
	if err != nil {
		return nil, err
	}

	f := &wholeFile{plainFile: tmp, name: name, tmp: tmp.Name(), path: m.path(name)}

	if old != nil && flag&os.O_TRUNC == 0 {
		if _, err = io.Copy(tmp, old); err == nil {
			_, err = tmp.Seek(0, io.SeekStart)
		}
	}

	if err != nil {
		_ = f.Close()

		return nil, err
	}

	return f, nil
}

// removeEmpty removes the directory at path if it has no file, also in its
// directories. go-git leaves the directory of a branch a/b that is gone, and a
// branch a has no place then.
func removeEmpty(path string) {
	entries, err := os.ReadDir(path)
	if err != nil {
		return // no directory, as nearly always
	}

	for _, e := range entries {
		if e.IsDir() {
			removeEmpty(filepath.Join(path, e.Name()))
		}
	}

	_ = os.Remove(path) // only when it is empty now
}

// open opens a file for reading so that it can be replaced meanwhile.
func (m *mirrorFS) open(name string) (f *os.File, err error) {
	err = whileBusy(func() error {
		f, err = openShared(m.path(name))

		return err
	})

	return f, err
}

// Remove removes a file, also while another run reads it.
func (m *mirrorFS) Remove(name string) error {
	return whileBusy(func() error { return m.Filesystem.Remove(name) })
}

// plainFile are the methods of os.File that a billy.File has. The others, such
// as ReadFrom, which io.Copy prefers, would go past the Write of a wholeFile.
type plainFile interface {
	io.ReadWriteSeeker
	io.ReaderAt
	io.Closer
	Truncate(size int64) error
}

// mirrorFile is an open file with the name that go-git gave it.
type mirrorFile struct {
	plainFile

	name string
}

func (f *mirrorFile) Name() string { return f.name }

// Lock does nothing: go-git locks a file to write it in place, and the file
// behind this handle is of nobody else.
func (f *mirrorFile) Lock() error { return nil }

// Unlock is that of Lock.
func (f *mirrorFile) Unlock() error { return nil }

// wholeFile is a new file for the place of another one. It takes the place
// when it is closed, if something was written and no write failed.
type wholeFile struct {
	mirrorFile

	tmp     string
	path    string
	written bool
	cut     bool
}

func (f *wholeFile) Write(p []byte) (int, error) {
	n, err := f.plainFile.Write(p)
	f.written = true
	f.cut = f.cut || err != nil

	return n, err
}

// discard says that what is written is not whole.
func (f *wholeFile) discard() { f.cut = true }

func (f *wholeFile) Close() error {
	err := f.plainFile.Close()
	if err == nil && f.written && !f.cut {
		if err = os.MkdirAll(filepath.Dir(f.path), 0o750); err == nil {
			err = whileBusy(func() error { return renameReplace(f.tmp, f.path) })
		}

		if err == nil {
			return nil
		}
	}

	_ = os.Remove(f.tmp)

	return err
}
