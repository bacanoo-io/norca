// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package fetch

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sync"

	"github.com/go-git/go-billy/v5"
	"github.com/go-git/go-billy/v5/osfs"
	git "github.com/go-git/go-git/v5"
	"github.com/go-git/go-git/v5/plumbing/cache"
	"github.com/go-git/go-git/v5/storage/filesystem"
)

// ErrMirrorTooLarge is the error of a clone or a fetch of a mirror that
// writes more than Limits.MirrorBytes.
var ErrMirrorTooLarge = errors.New("the mirror of the repository is past a limit of the fetcher")

// mirrorBudget counts the bytes one clone or fetch writes into a mirror.
// The history of a repository is what a mirror holds, and a pack of it is
// written as it arrives: a repository that is made to fill a disk fills it
// before any tree is extracted.
type mirrorBudget struct {
	mu       sync.Mutex
	limit    int64
	setting  string
	written  int64
	exceeded bool
	// cancel stops the clone or the fetch when the bound is passed: the
	// transport would otherwise wait for a peer that waits for it to read.
	cancel context.CancelFunc
	// files are those opened; a clone or fetch past the bound
	// leaves some open (a pack half written), which closeFiles closes, so
	// that they can be removed (Windows removes no open file).
	files []billy.File
}

func (b *mirrorBudget) opened(f billy.File) {
	b.mu.Lock()
	defer b.mu.Unlock()

	b.files = append(b.files, f)
}

// closeFiles closes the files opened; one closed already
// answers an error, which is of no matter here.
func (b *mirrorBudget) closeFiles() {
	b.mu.Lock()
	defer b.mu.Unlock()

	for _, f := range b.files {
		_ = f.Close()
	}

	b.files = nil
}

func (b *mirrorBudget) write(n int) error {
	b.mu.Lock()
	defer b.mu.Unlock()

	b.written += int64(n)
	if b.written > b.limit {
		b.exceeded = true

		if b.cancel != nil {
			b.cancel()
		}

		return b.err()
	}

	return nil
}

func (b *mirrorBudget) err() error {
	return fmt.Errorf("%w: more than %d bytes in one clone or fetch%s", ErrMirrorTooLarge, b.limit, settingOf(b.setting))
}

func (b *mirrorBudget) wasExceeded() bool {
	b.mu.Lock()
	defer b.mu.Unlock()

	return b.exceeded
}

// boundedStorage is the storage of the bare repository in files, its writes
// counted against budget.
func boundedStorage(files billy.Filesystem, budget *mirrorBudget) *filesystem.Storage {
	return filesystem.NewStorage(&boundedFS{Filesystem: files, budget: budget}, cache.NewObjectLRUDefault())
}

// boundedRepo is openMirror with boundedStorage.
func boundedRepo(dir string, budget *mirrorBudget) (*git.Repository, error) {
	return git.Open(boundedStorage(newMirrorFS(dir), budget), nil)
}

// cloneMirror clones into the empty directory dir, as git.PlainCloneContext
// does for a bare repository, with the writes counted against budget. Nobody
// else knows dir, so the files are written in place.
func cloneMirror(ctx context.Context, dir string, budget *mirrorBudget, o *git.CloneOptions) error {
	_, err := git.CloneContext(ctx, boundedStorage(osfs.New(dir), budget), nil, o)

	return err
}

// removeTempPacks removes the packs a fetch that failed left in the
// mirror in dir, half written.
func removeTempPacks(dir string) {
	names, _ := filepath.Glob(filepath.Join(dir, "objects", "pack", "tmp_pack_*"))
	for _, n := range names {
		_ = os.Remove(n)
	}
}

// boundedFS is a file system whose files count what is written to them.
type boundedFS struct {
	billy.Filesystem

	budget *mirrorBudget
}

// Capabilities are those of the file system it wraps.
func (fs *boundedFS) Capabilities() billy.Capability {
	return billy.Capabilities(fs.Filesystem)
}

func (fs *boundedFS) Create(filename string) (billy.File, error) {
	return fs.wrap(fs.Filesystem.Create(filename))
}

// Open opens a file for reading; it is kept for closeFiles too, as the
// index of a pack is built from a handle of its own.
func (fs *boundedFS) Open(filename string) (billy.File, error) {
	return fs.wrap(fs.Filesystem.Open(filename))
}

func (fs *boundedFS) OpenFile(filename string, flag int, perm os.FileMode) (billy.File, error) {
	return fs.wrap(fs.Filesystem.OpenFile(filename, flag, perm))
}

func (fs *boundedFS) TempFile(dir, prefix string) (billy.File, error) {
	return fs.wrap(fs.Filesystem.TempFile(dir, prefix))
}

func (fs *boundedFS) Chroot(path string) (billy.Filesystem, error) {
	inner, err := fs.Filesystem.Chroot(path)
	if err != nil {
		return nil, err
	}

	return &boundedFS{Filesystem: inner, budget: fs.budget}, nil
}

func (fs *boundedFS) wrap(f billy.File, err error) (billy.File, error) {
	if err != nil {
		return nil, err
	}

	fs.budget.opened(f)

	return &boundedFile{File: f, budget: fs.budget}, nil
}

// boundedFile counts its writes; the write past the bound fails.
type boundedFile struct {
	billy.File

	budget *mirrorBudget
}

func (f *boundedFile) Write(p []byte) (int, error) {
	if err := f.budget.write(len(p)); err != nil {
		if whole, ok := f.File.(*wholeFile); ok {
			whole.discard()
		}

		return 0, err
	}

	return f.File.Write(p)
}
