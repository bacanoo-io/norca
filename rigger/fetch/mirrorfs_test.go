// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package fetch

import (
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/go-git/go-billy/v5"
	"github.com/go-git/go-billy/v5/osfs"
	git "github.com/go-git/go-git/v5"
	"github.com/go-git/go-git/v5/plumbing"
	"github.com/go-git/go-git/v5/plumbing/cache"
	"github.com/go-git/go-git/v5/plumbing/transport"
	"github.com/go-git/go-git/v5/storage/filesystem"
)

const (
	oldRef = "ref: refs/heads/old\n"
	newRef = "ref: refs/heads/new\n"
)

// content is what a reader of a file has, "" for a file that is not there.
func content(t *testing.T, name string) string {
	t.Helper()

	data, err := os.ReadFile(name)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		t.Fatal(err)
	}

	return string(data)
}

// The ways in which go-git writes a file of a repository. A reader has the
// old file until the new one is whole, also when the write is cut.
func TestMirrorFS_WholeFiles(t *testing.T) {
	t.Parallel()

	ways := map[string]func(fs billy.Filesystem, before string) (billy.File, error){
		"created": func(fs billy.Filesystem, _ string) (billy.File, error) { return fs.Create("HEAD") },
		"truncated when it is opened": func(fs billy.Filesystem, _ string) (billy.File, error) {
			return fs.OpenFile("HEAD", os.O_RDWR|os.O_CREATE|os.O_TRUNC, 0o666)
		},
		"truncated after it was read": readAndTruncate,
	}

	for name, open := range ways {
		for _, before := range []string{"", oldRef} {
			t.Run(name+", before: "+strings.TrimSpace(before), func(t *testing.T) {
				t.Parallel()

				dir := t.TempDir()
				if before != "" {
					write(t, filepath.Join(dir, "HEAD"), before)
				}

				checkWrite(t, dir, before, func() (billy.File, error) { return open(newMirrorFS(dir), before) })
			})
		}
	}
}

// readAndTruncate opens HEAD as go-git does to compare it before the write.
func readAndTruncate(fs billy.Filesystem, before string) (billy.File, error) {
	f, err := fs.OpenFile("HEAD", os.O_RDWR|os.O_CREATE, 0o666)
	if err != nil {
		return nil, err
	}

	if err := f.Lock(); err != nil {
		return nil, err
	}

	if data, err := io.ReadAll(f); err != nil || string(data) != before {
		return nil, fmt.Errorf("the writer reads %q, %w, want %q", data, err, before)
	}

	_, err = f.Seek(0, io.SeekStart)

	return f, errors.Join(err, f.Truncate(0))
}

// checkWrite writes newRef to HEAD in dir, and looks at it in between.
func checkWrite(t *testing.T, dir, before string, open func() (billy.File, error)) {
	t.Helper()

	head := filepath.Join(dir, "HEAD")

	f, err := open()
	if err != nil {
		t.Fatal(err)
	}

	if got := content(t, head); got != before {
		t.Errorf("a reader has %q when the writer has opened the file, want %q", got, before)
	}

	if _, err := f.Write([]byte(newRef)); err != nil {
		t.Fatal(err)
	}

	if got := content(t, head); got != before {
		t.Errorf("a reader has %q before the file is whole, want %q", got, before)
	}

	if err := f.Close(); err != nil {
		t.Fatal(err)
	}

	if got := content(t, head); got != newRef {
		t.Errorf("a reader has %q after the write, want %q", got, newRef)
	}

	checkEntries(t, dir, 1)
}

func checkEntries(t *testing.T, dir string, want int) {
	t.Helper()

	entries, err := os.ReadDir(dir)
	if err != nil || len(entries) != want {
		t.Errorf("the directory has %v, %v, want %d entries", entries, err, want)
	}
}

// A file that was opened to be written and was not, or not whole, is as it was.
func TestMirrorFS_NothingWritten(t *testing.T) {
	t.Parallel()

	budget := &mirrorBudget{limit: 5}

	for name, fs := range map[string]func(dir string) billy.Filesystem{
		"no write": func(dir string) billy.Filesystem { return newMirrorFS(dir) },
		"a write past the budget": func(dir string) billy.Filesystem {
			return &boundedFS{Filesystem: newMirrorFS(dir), budget: budget}
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			dir := t.TempDir()
			write(t, filepath.Join(dir, "HEAD"), oldRef)

			f, err := fs(dir).Create("HEAD")
			if err != nil {
				t.Fatal(err)
			}

			if name != "no write" {
				if _, err := f.Write([]byte("ref: ")); err != nil {
					t.Fatal(err)
				}

				if _, err := f.Write([]byte("refs/heads/new")); !errors.Is(err, ErrMirrorTooLarge) {
					t.Fatalf("Write() past the budget = %v", err)
				}
			}

			if err := f.Close(); err != nil {
				t.Fatal(err)
			}

			if got := content(t, filepath.Join(dir, "HEAD")); got != oldRef {
				t.Errorf("the file is %q, want it as it was", got)
			}

			checkEntries(t, dir, 1)
		})
	}
}

// A file that is not there is not made by an open that does not ask for it, and
// one beside the mirror is not there.
func TestMirrorFS_NotThere(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	fs := newMirrorFS(filepath.Join(dir, "mirror"))

	write(t, filepath.Join(dir, "beside"), "a file")
	write(t, filepath.Join(dir, "mirror", "HEAD"), oldRef)

	for _, name := range []string{"packed-refs", "../beside"} {
		for _, flag := range []int{os.O_RDONLY, os.O_RDWR} {
			if _, err := fs.OpenFile(name, flag, 0o600); !os.IsNotExist(err) {
				t.Errorf("OpenFile(%q, %d) = %v, want that it is not there", name, flag, err)
			}
		}
	}

	checkEntries(t, fs.dir, 1)
}

// A reader that has the file open reads the old one to its end, and does not
// hold up the writer: no wait for it on Windows.
func TestMirrorFS_Reader(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	fs := newMirrorFS(dir)
	write(t, filepath.Join(dir, "HEAD"), oldRef)

	reader, err := fs.Open("HEAD")
	if err != nil {
		t.Fatal(err)
	}
	defer reader.Close() //nolint:errcheck // read only

	w, err := fs.Create("HEAD")
	if err != nil {
		t.Fatal(err)
	}

	if _, err := w.Write([]byte(newRef)); err != nil {
		t.Fatal(err)
	}

	if err := w.Close(); err != nil {
		t.Errorf("the write while a reader has the file open = %v", err)
	}

	if data, err := io.ReadAll(reader); err != nil || string(data) != oldRef {
		t.Errorf("the reader has %q, %v, want the old file", data, err)
	}

	if err := fs.Remove("HEAD"); err != nil {
		t.Errorf("Remove() while a reader has the file open = %v", err)
	}
}

// The git program may have packed the references of a mirror. go-git writes
// packed-refs by a rename, and on Windows by a copy into the open file.
func TestMirror_PackedRefs(t *testing.T) {
	t.Parallel()

	src, _, second := testRepo(t)
	f := New(t.TempDir())
	dir := f.mirrorDir(src)

	r, err := f.updateMirror(t.Context(), src, dir, nil)
	if err != nil {
		t.Fatal(err)
	}

	var packed strings.Builder

	for _, name := range []plumbing.ReferenceName{plumbing.Master, plumbing.NewTagReferenceName(webTag), "refs/tags/web/v1.1.0"} {
		ref, err := r.Storer.Reference(name)
		if err != nil {
			t.Fatal(err)
		}

		packed.WriteString(ref.Hash().String() + " " + name.String() + "\n")

		if err := os.Remove(filepath.Join(dir, filepath.FromSlash(name.String()))); err != nil {
			t.Fatal(err)
		}
	}

	write(t, filepath.Join(dir, "packed-refs"), packed.String())

	if err := r.Storer.RemoveReference(plumbing.NewTagReferenceName(webTag)); err != nil {
		t.Fatal(err)
	}

	if tags, err := tagCommits(r, ""); err != nil || len(tags) != 1 {
		t.Errorf("the tags after one was removed = %v, %v, want one", tags, err)
	}

	if head, err := headCommit(r); err != nil || head != second {
		t.Errorf("the head of packed refs = %s, %v, want %s", head, err, second)
	}

	if left, _ := filepath.Glob(filepath.Join(dir, "*tmp*")); len(left) != 0 {
		t.Errorf("the write left %v", left)
	}
}

// A part of the name of a branch can be as long as the name of a file, and the
// file that is written beside it needs a name too.
func TestMirrorFS_LongName(t *testing.T) {
	t.Parallel()

	fs := newMirrorFS(t.TempDir())
	name := "refs/heads/" + strings.Repeat("n", 250)

	f, err := fs.Create(name)
	if err != nil {
		t.Fatal(err)
	}

	_, err = f.Write([]byte(newRef))
	if err := errors.Join(err, f.Close()); err != nil {
		t.Fatal(err)
	}

	r, err := fs.Open(name)
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close() //nolint:errcheck // read only

	if data, err := io.ReadAll(r); err != nil || string(data) != newRef {
		t.Errorf("the branch = %q, %v, want %q", data, err, newRef)
	}
}

// A branch takes the name that was the directory of others: git removes the
// empty directory, and go-git leaves it.
func TestUpdateMirror_BranchForADirectory(t *testing.T) {
	t.Parallel()

	src, first, _ := testRepo(t)
	f := New(t.TempDir())
	dir := f.mirrorDir(src)
	heads := filepath.Join(src, ".git", "refs", "heads")

	setRefs(t, src, []plumbing.ReferenceName{"refs/heads/a/b/c", "refs/heads/a/d"}, first)

	if _, err := f.updateMirror(t.Context(), src, dir, nil); err != nil {
		t.Fatal(err)
	}

	if err := os.RemoveAll(filepath.Join(heads, "a")); err != nil {
		t.Fatal(err)
	}

	setRefs(t, src, []plumbing.ReferenceName{"refs/heads/a"}, first)

	r, err := f.updateMirror(t.Context(), src, dir, nil)
	if err != nil {
		t.Fatal(err)
	}

	if ref, err := r.Storer.Reference("refs/heads/a"); err != nil || ref.Hash().String() != first {
		t.Errorf("the branch = %v, %v, want %s", ref, err, first)
	}
}

// A directory with a file in it stays: that file is a reference.
func TestMirrorFS_DirectoryInUse(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	branch := filepath.Join(dir, "refs", "heads", "a", "b")

	write(t, branch, oldRef)

	if f, err := newMirrorFS(dir).Create("refs/heads/a"); err == nil {
		_, err = f.Write([]byte(newRef))

		if err = errors.Join(err, f.Close()); err == nil {
			t.Error("a file took the place of a directory with a reference")
		}
	}

	if got := content(t, branch); got != oldRef {
		t.Errorf("the reference in the directory = %q, want it as it was", got)
	}
}

// A mirror that can't be opened, as after a power cut that left HEAD empty, is
// only a copy: the next run clones it again.
func TestUpdateMirror_Broken(t *testing.T) {
	t.Parallel()

	src, _, second := testRepo(t)
	f := New(t.TempDir())
	dir := f.mirrorDir(src)

	if _, err := f.updateMirror(t.Context(), src, dir, nil); err != nil {
		t.Fatal(err)
	}

	write(t, filepath.Join(dir, "HEAD"), "")

	if _, err := openMirror(dir); err == nil {
		t.Fatal("a mirror with an empty HEAD can be opened")
	}

	r, err := f.updateMirror(t.Context(), src, dir, nil)
	if err != nil {
		t.Fatal(err)
	}

	if head, err := headCommit(r); err != nil || head != second {
		t.Errorf("the head of the repaired mirror = %s, %v, want %s", head, err, second)
	}

	checkEntries(t, filepath.Dir(dir), 1)
}

// Who opens a mirror while another run fetches it has a whole repository each
// time. Another run is another fetcher: they share no lock.
func TestUpdateMirror_BesideAReader(t *testing.T) {
	t.Parallel()

	src, _, _ := testRepo(t)
	cacheDir := t.TempDir()
	dir := New(cacheDir).mirrorDir(src)

	if _, err := New(cacheDir).updateMirror(t.Context(), src, dir, nil); err != nil {
		t.Fatal(err)
	}

	done := make(chan error, 1)

	go func() {
		var failed error

		for i := range 10 {
			if i%2 == 0 {
				moveHead(t, src, i%4 == 0)
			}

			if _, err := New(cacheDir).updateMirror(t.Context(), src, dir, nil); err != nil {
				failed = errors.Join(failed, err)
			}
		}

		done <- failed
	}()

	for opened := 0; ; opened++ {
		select {
		case err := <-done:
			if err != nil {
				t.Errorf("a fetch beside a reader = %v", err)
			}

			if opened == 0 {
				t.Error("the mirror was never opened beside a fetch")
			}

			return
		default:
		}

		r, err := openMirror(dir)
		if err != nil {
			t.Fatalf("the mirror beside a fetch = %v", err)
		}

		if _, err := headCommit(r); err != nil {
			t.Fatalf("the head beside a fetch = %v", err)
		}

		if tags, err := tagCommits(r, ""); err != nil || len(tags) != 2 {
			t.Fatalf("the tags beside a fetch = %v, %v, want two", tags, err)
		}
	}
}

// moveHead points HEAD of a repository to another branch, which it makes.
func moveHead(t *testing.T, src string, there bool) {
	t.Helper()

	r, err := git.PlainOpen(src)
	if err != nil {
		t.Error(err)

		return
	}

	head, err := r.Head()
	if err != nil {
		t.Error(err)

		return
	}

	other := plumbing.NewBranchReferenceName("other")
	target := plumbing.Master

	if there {
		target = other
	}

	for _, ref := range []*plumbing.Reference{
		plumbing.NewHashReference(other, head.Hash()),
		plumbing.NewSymbolicReference(plumbing.HEAD, target),
	} {
		if err := r.Storer.SetReference(ref); err != nil {
			t.Error(err)
		}
	}
}

// HEAD that the origin did not move is not written again.
func TestFollowHead_Unchanged(t *testing.T) {
	t.Parallel()

	src, _, _ := testRepo(t)
	f := New(t.TempDir())
	dir := f.mirrorDir(src)

	if _, err := f.updateMirror(t.Context(), src, dir, nil); err != nil {
		t.Fatal(err)
	}

	writes := &countedFS{Filesystem: osfs.New(dir)}

	r, err := git.Open(filesystem.NewStorage(writes, cache.NewObjectLRUDefault()), nil)
	if err != nil {
		t.Fatal(err)
	}

	if err := followHead(t.Context(), r, nil, transport.ProxyOptions{}); err != nil || writes.n != 0 {
		t.Errorf("followHead() = %v with %d writes, want none", err, writes.n)
	}

	moveHead(t, src, true)

	if err := followHead(t.Context(), r, nil, transport.ProxyOptions{}); err != nil || writes.n != 1 {
		t.Errorf("followHead() of a moved HEAD = %v with %d writes, want one", err, writes.n)
	}
}

// countedFS counts the files that are opened to be written.
type countedFS struct {
	billy.Filesystem

	n int
}

func (fs *countedFS) OpenFile(name string, flag int, perm os.FileMode) (billy.File, error) {
	if flag&(os.O_WRONLY|os.O_RDWR) != 0 {
		fs.n++
	}

	return fs.Filesystem.OpenFile(name, flag, perm)
}

// cutWrite writes a part of a file of the mirror in dir, as a run that is killed.
func cutWrite(t *testing.T, dir, name string) {
	t.Helper()

	w, err := newMirrorFS(dir).Create(name)
	if err != nil {
		t.Fatal(err)
	}

	if _, err := w.Write([]byte("ref")); err != nil {
		t.Fatal(err)
	}

	// The end of a process closes its files, and does nothing else.
	if err := w.(*wholeFile).plainFile.Close(); err != nil { //nolint:errcheck,forcetypeassert // the type of the file system
		t.Fatal(err)
	}
}

// What a run that was killed had not finished is no part of the mirror, and is
// removed once it is old.
func TestUpdateMirror_AfterAKill(t *testing.T) {
	t.Parallel()

	src, _, second := testRepo(t)
	f := New(t.TempDir())
	dir := f.mirrorDir(src)

	if _, err := f.updateMirror(t.Context(), src, dir, nil); err != nil {
		t.Fatal(err)
	}

	cutWrite(t, dir, "HEAD")
	cutWrite(t, dir, "refs/heads/master")

	left, err := filepath.Glob(filepath.Join(dir, "*.tmp-*"))
	if err != nil || len(left) != 2 {
		t.Fatalf("the killed run left %v, %v, want two files", left, err)
	}

	old := time.Now().Add(-2 * staleAge)
	if err := os.Chtimes(left[0], old, old); err != nil {
		t.Fatal(err)
	}

	r, err := f.updateMirror(t.Context(), src, dir, nil)
	if err != nil {
		t.Fatal(err)
	}

	if head, err := headCommit(r); err != nil || head != second {
		t.Errorf("the head after a killed run = %s, %v, want %s", head, err, second)
	}

	if again, _ := filepath.Glob(filepath.Join(dir, "*.tmp-*")); len(again) != 1 || again[0] != left[1] {
		t.Errorf("after the next fetch there are %v, want only the young %s", again, left[1])
	}
}
