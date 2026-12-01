// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package fetch

import (
	"errors"
	"io/fs"
	"maps"
	"path"
	"slices"
	"strings"
	"testing"

	git "github.com/go-git/go-git/v5"
	"github.com/go-git/go-git/v5/plumbing"
	"github.com/go-git/go-git/v5/plumbing/filemode"
	"github.com/go-git/go-git/v5/plumbing/object"

	"github.com/bacanoo-io/norca/rigger/source"
)

func TestHoldable(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name    string
		windows bool
	}{
		{name: "modules/web/metadata.hcl", windows: true},
		{name: "files/a.b.c", windows: true},
		{name: "auxiliary/x", windows: true},
		{name: "console/x", windows: true},
		{name: "con.d/x"},
		{name: "aux"},
		{name: "files/AUX.txt"},
		{name: "files/com1"},
		{name: "files/lpt9.log"},
		{name: "files/nul"},
		{name: "a:b"},
		{name: "q?"},
		{name: "files/a*b"},
		{name: "x/<y>"},
		{name: `a"b`},
		{name: "a|b"},
		{name: "a\\b"},
		{name: "trail."},
		{name: "space /x"},
		{name: "tab\tname"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			if got := holdable(tt.name, true); got != tt.windows {
				t.Errorf("holdable(%q, windows) = %v, want %v", tt.name, got, tt.windows)
			}

			if !holdable(tt.name, false) {
				t.Errorf("holdable(%q) elsewhere = false, want true", tt.name)
			}
		})
	}
}

// repoOnDisk is a bare repository in a directory with one commit of the
// files, tagged with tag. Its objects are written as they are, so a name
// no file system of this machine holds is in it as in any repository.
func repoOnDisk(t *testing.T, files map[string]string, tag string) string {
	t.Helper()

	dir := t.TempDir()

	r, err := git.PlainInit(dir, true)
	if err != nil {
		t.Fatal(err)
	}

	store := func(kind plumbing.ObjectType, encode func(plumbing.EncodedObject) error) plumbing.Hash {
		obj := r.Storer.NewEncodedObject()
		obj.SetType(kind)

		if err := encode(obj); err != nil {
			t.Fatal(err)
		}

		h, err := r.Storer.SetEncodedObject(obj)
		if err != nil {
			t.Fatal(err)
		}

		return h
	}

	var treeOf func(prefix string) plumbing.Hash

	treeOf = func(prefix string) plumbing.Hash {
		children := map[string]bool{}
		tree := &object.Tree{}

		for _, name := range slices.Sorted(maps.Keys(files)) {
			rest, ok := strings.CutPrefix(name, prefix)
			if !ok {
				continue
			}

			first, _, isDir := strings.Cut(rest, "/")
			if children[first] {
				continue
			}

			children[first] = true

			if isDir {
				tree.Entries = append(tree.Entries, object.TreeEntry{Name: first, Mode: filemode.Dir, Hash: treeOf(prefix + first + "/")})

				continue
			}

			blob := store(plumbing.BlobObject, func(obj plumbing.EncodedObject) error {
				w, err := obj.Writer()
				if err != nil {
					return err
				}

				if _, err := w.Write([]byte(files[name])); err != nil {
					return err
				}

				return w.Close()
			})

			tree.Entries = append(tree.Entries, object.TreeEntry{Name: first, Mode: filemode.Regular, Hash: blob})
		}

		slices.SortFunc(tree.Entries, func(a, b object.TreeEntry) int {
			// git sorts a directory as its name with a slash.
			ka, kb := a.Name, b.Name
			if a.Mode == filemode.Dir {
				ka += "/"
			}

			if b.Mode == filemode.Dir {
				kb += "/"
			}

			return strings.Compare(ka, kb)
		})

		return store(plumbing.TreeObject, tree.Encode)
	}

	commit := &object.Commit{Author: *testAuthor(), Committer: *testAuthor(), Message: "files", TreeHash: treeOf("")}
	h := store(plumbing.CommitObject, commit.Encode)

	for _, name := range []plumbing.ReferenceName{plumbing.NewTagReferenceName(tag), plumbing.Master} {
		if err := r.Storer.SetReference(plumbing.NewHashReference(name, h)); err != nil {
			t.Fatal(err)
		}
	}

	return dir
}

// One name Windows can't hold, anywhere in a repository, made each of its
// modules unfetchable there, and a name that ends in a dot was written
// without it. The tree is written without such names, and a directory that
// holds one can't be read: a module that has one fails, naming it; the
// others of the repository are fetched.
func TestFetcher_NamesWindowsCannotHold(t *testing.T) {
	t.Parallel()

	repo := repoOnDisk(t, map[string]string{
		"modules/web/metadata.hcl":  "module {}\n",
		"modules/web/files/app.cfg": "a\n",
		"modules/db/metadata.hcl":   "module {}\n",
		"modules/db/files/aux":      "device\n",
		"other/q?":                  "x\n",
		"trail./x":                  "x\n",
	}, "web/v1.0.0")

	f := New(t.TempDir())
	f.windowsNames = true

	fetched, err := f.Fetch(t.Context(), source.Request{Kind: source.KindGit, Repository: repo, Path: "modules/web", Ref: "web/v1.0.0"})
	if err != nil {
		t.Fatalf("Fetch() of a module without such names = %v", err)
	}

	if _, err := fs.ReadDir(fetched.FS, "modules/web/files"); err != nil {
		t.Errorf("ReadDir() of the module = %v", err)
	}

	for dir, name := range map[string]string{"modules/db/files": "modules/db/files/aux", "other": "other/q?", ".": "trail."} {
		_, err := fs.ReadDir(fetched.FS, dir)
		if !errors.Is(err, ErrNameNotHeld) || !strings.Contains(err.Error(), name) {
			t.Errorf("ReadDir(%s) = %v, want ErrNameNotHeld naming %s", dir, err, name)
		}

		if _, err := fs.Stat(fetched.FS, name); !errors.Is(err, ErrNameNotHeld) {
			t.Errorf("Stat(%s) = %v, want ErrNameNotHeld", name, err)
		}
	}

	// From the cache, as in the next run.
	again, err := New(f.cache).Fetch(t.Context(), source.Request{Kind: source.KindGit, Repository: repo, Path: "modules/web", Ref: "web/v1.0.0"})
	if err != nil {
		t.Fatal(err)
	}

	if _, err := fs.ReadDir(again.FS, path.Dir("modules/db/files/aux")); !errors.Is(err, ErrNameNotHeld) {
		t.Errorf("ReadDir() of the cached tree = %v, want ErrNameNotHeld", err)
	}
}
