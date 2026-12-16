// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package fetch

import (
	"errors"
	"io/fs"
	"path"
	"slices"
	"testing"
	"testing/fstest"

	git "github.com/go-git/go-git/v5"
	"github.com/go-git/go-git/v5/plumbing"
	"github.com/go-git/go-git/v5/plumbing/filemode"
	"github.com/go-git/go-git/v5/plumbing/object"
)

// The files of a commit are a file system as io/fs has it: every file and
// directory of the commit, opened, listed and read.
func TestCommitFS(t *testing.T) {
	t.Parallel()

	repo := repoOnDisk(t, map[string]string{
		webMetadata:                   emptyModule,
		"modules/web/files/app.txt":   "a\n",
		"modules/lib/metadata.hcl":    emptyModule,
		"modules/lib/files/notes.txt": "lib\n",
		"README.md":                   "readme\n",
	}, webTag)

	r, err := git.PlainOpen(repo)
	if err != nil {
		t.Fatal(err)
	}

	files, err := newCommitFS(r, tagged(t, repo, webTag), DefaultLimits(), false)
	if err != nil {
		t.Fatal(err)
	}

	if err := fstest.TestFS(files, webMetadata, "modules/web/files/app.txt", "modules/lib/files/notes.txt", "README.md"); err != nil {
		t.Error(err)
	}

	if err := files.failure(); err != nil {
		t.Errorf("failure() = %v", err)
	}
}

// A directory an extract does not write is not among the files: one that
// holds only a link, as one that holds only a directory of links.
func TestCommitFS_AsAnExtract(t *testing.T) {
	t.Parallel()

	g := newObjectRepo(t)
	link := g.blob(path.Base(webMetadata))
	links := g.tree(object.TreeEntry{Name: "a.hcl", Mode: filemode.Symlink, Hash: link})
	web := g.tree(
		object.TreeEntry{Name: "deep", Mode: filemode.Dir, Hash: g.tree(object.TreeEntry{Name: "deeper", Mode: filemode.Dir, Hash: links})},
		object.TreeEntry{Name: "links", Mode: filemode.Dir, Hash: links},
		object.TreeEntry{Name: path.Base(webMetadata), Mode: filemode.Regular, Hash: g.blob(emptyModule)},
	)
	commit := g.commit(g.tree(object.TreeEntry{Name: "modules", Mode: filemode.Dir, Hash: g.tree(
		object.TreeEntry{Name: "web", Mode: filemode.Dir, Hash: web},
	)}))

	f := New(t.TempDir())

	tree, err := f.Checkout(t.Context(), g.dir, commit)
	if err != nil {
		t.Fatal(err)
	}

	want := treePaths(t, TreeFS(tree))

	ok, err := f.TaggedFiles(t.Context(), g.dir, webTag, commit, func(files fs.FS) error {
		if got := treePaths(t, files); !slices.Equal(got, want) {
			t.Errorf("TaggedFiles() has %v, the extract of the commit %v", got, want)
		}

		if _, err := fs.Stat(files, "modules/web/links"); !errors.Is(err, fs.ErrNotExist) {
			t.Errorf("Stat() of a directory of links = %v, want fs.ErrNotExist", err)
		}

		return nil
	})
	if !ok || err != nil {
		t.Fatalf("TaggedFiles() = %v, %v", ok, err)
	}
}

// A tree with two entries of one name can't be extracted: its files fail
// on it, as the extract does.
func TestCommitFS_SameName(t *testing.T) {
	t.Parallel()

	g := newObjectRepo(t)
	web := g.tree(
		object.TreeEntry{Name: path.Base(webMetadata), Mode: filemode.Regular, Hash: g.blob(emptyModule)},
		object.TreeEntry{Name: path.Base(webMetadata), Mode: filemode.Regular, Hash: g.blob("module \"other\" {}\n")},
	)
	commit := g.commit(g.tree(object.TreeEntry{Name: "modules", Mode: filemode.Dir, Hash: g.tree(
		object.TreeEntry{Name: "web", Mode: filemode.Dir, Hash: web},
	)}))

	f := New(t.TempDir())

	if _, err := f.Checkout(t.Context(), g.dir, commit); !errors.Is(err, errSameName) {
		t.Fatalf("Checkout() = %v, want errSameName", err)
	}

	ok, err := f.TaggedFiles(t.Context(), g.dir, webTag, commit, func(files fs.FS) error {
		_, err := fs.ReadDir(files, webPath)

		return err
	})
	if ok || !errors.Is(err, errSameName) {
		t.Errorf("TaggedFiles() = %v, %v; want errSameName", ok, err)
	}
}

// objectRepo is a bare repository whose objects a test writes one by one.
type objectRepo struct {
	t   *testing.T
	dir string
	r   *git.Repository
}

func newObjectRepo(t *testing.T) *objectRepo {
	t.Helper()

	dir := t.TempDir()

	r, err := git.PlainInit(dir, true)
	if err != nil {
		t.Fatal(err)
	}

	return &objectRepo{t: t, dir: dir, r: r}
}

// store writes an object of the kind.
func (g *objectRepo) store(kind plumbing.ObjectType, encode func(plumbing.EncodedObject) error) plumbing.Hash {
	g.t.Helper()

	obj := g.r.Storer.NewEncodedObject()
	obj.SetType(kind)

	if err := encode(obj); err != nil {
		g.t.Fatal(err)
	}

	h, err := g.r.Storer.SetEncodedObject(obj)
	if err != nil {
		g.t.Fatal(err)
	}

	return h
}

// blob writes a blob of data.
func (g *objectRepo) blob(data string) plumbing.Hash {
	return g.store(plumbing.BlobObject, blobOf(data))
}

// tree writes a tree of the entries, as they are given.
func (g *objectRepo) tree(entries ...object.TreeEntry) plumbing.Hash {
	return g.store(plumbing.TreeObject, (&object.Tree{Entries: entries}).Encode)
}

// commit writes a commit of the tree, tags it webTag and returns it.
func (g *objectRepo) commit(tree plumbing.Hash) string {
	g.t.Helper()

	c := &object.Commit{Author: *testAuthor(), Committer: *testAuthor(), Message: "objects", TreeHash: tree}
	h := g.store(plumbing.CommitObject, c.Encode)

	if err := g.r.Storer.SetReference(plumbing.NewHashReference(plumbing.NewTagReferenceName(webTag), h)); err != nil {
		g.t.Fatal(err)
	}

	return h.String()
}

// treePaths are the paths of the files and directories of fsys, those of
// the directories with a slash.
func treePaths(t *testing.T, fsys fs.FS) []string {
	t.Helper()

	var out []string

	err := fs.WalkDir(fsys, ".", func(name string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}

		if d.IsDir() {
			name += "/"
		}

		out = append(out, name)

		return nil
	})
	if err != nil {
		t.Fatal(err)
	}

	return out
}
