// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package taskfs

import (
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"sync"
	"testing"

	"github.com/bacanoo-io/norca/norca/ci"
	"github.com/shoenig/test/must"
)

// makeTree makes the files below dir. A name with a slash at the end is a directory.
func makeTree(t *testing.T, dir string, files map[string]string) {
	t.Helper()
	must.NoError(t, os.MkdirAll(dir, 0o755))
	for name, content := range files {
		path := filepath.Join(dir, filepath.FromSlash(name))
		if name[len(name)-1] == '/' {
			must.NoError(t, os.MkdirAll(path, 0o755))
			continue
		}
		must.NoError(t, os.MkdirAll(filepath.Dir(path), 0o755))
		must.NoError(t, os.WriteFile(path, []byte(content), 0o644))
	}
}

// treeOf returns the files below dir with their content, and the links with "-> " and
// their target.
func treeOf(t *testing.T, dir string) map[string]string {
	t.Helper()
	files := map[string]string{}
	must.NoError(t, filepath.WalkDir(dir, func(path string, entry fs.DirEntry, err error) error {
		if err != nil || entry.IsDir() {
			return err
		}
		rel, err := filepath.Rel(dir, path)
		if err != nil {
			return err
		}
		if entry.Type()&os.ModeSymlink != 0 {
			target, err := os.Readlink(path)
			files[filepath.ToSlash(rel)] = "-> " + target
			return err
		}
		content, err := os.ReadFile(path)
		files[filepath.ToSlash(rel)] = string(content)
		return err
	}))
	return files
}

func TestMoveInside(t *testing.T) {
	ci.Parallel(t)

	for _, tc := range []struct {
		name   string
		from   map[string]string
		to     map[string]string // nil when it is missing
		expect map[string]string
	}{
		{
			name:   "new directory",
			from:   map[string]string{"a": "new", "bin/run": "new"},
			expect: map[string]string{"a": "new", "bin/run": "new"},
		},
		{
			name:   "beside what is there",
			from:   map[string]string{"a": "new", "bin/run": "new", "etc/new/conf": "new"},
			to:     map[string]string{"b": "old", "bin/stop": "old", "etc/conf": "old"},
			expect: map[string]string{"a": "new", "b": "old", "bin/run": "new", "bin/stop": "old", "etc/conf": "old", "etc/new/conf": "new"},
		},
		{
			name:   "file of the same name",
			from:   map[string]string{"bin/run": "new"},
			to:     map[string]string{"bin/run": "a longer old text"},
			expect: map[string]string{"bin/run": "new"},
		},
		{
			name:   "data of a repository",
			from:   map[string]string{"a": "new", ".git/HEAD": "new", "sub/.hg/store": "new"},
			to:     map[string]string{"b": "old", ".git/HEAD": "old", ".git/refs/old": "old", "sub/.hg/old": "old"},
			expect: map[string]string{"a": "new", "b": "old", ".git/HEAD": "new", "sub/.hg/store": "new"},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			from, to := filepath.Join(dir, "from"), filepath.Join(dir, "to")
			makeTree(t, from, tc.from)
			if tc.to != nil {
				makeTree(t, to, tc.to)
			}
			must.NoError(t, MoveInside(dir, from, to))
			must.Eq(t, tc.expect, treeOf(t, to))
			if tc.to != nil {
				must.MapEmpty(t, treeOf(t, from))
			} else {
				must.DirNotExists(t, from)
			}
		})
	}

	t.Run("single file", func(t *testing.T) {
		dir := t.TempDir()
		makeTree(t, dir, map[string]string{"from": "new", "to": "a longer old text"})
		must.NoError(t, MoveInside(dir, filepath.Join(dir, "from"), filepath.Join(dir, "to")))
		must.Eq(t, map[string]string{"to": "new"}, treeOf(t, dir))
	})

	t.Run("file in place of a directory", func(t *testing.T) {
		dir := t.TempDir()
		makeTree(t, dir, map[string]string{"from/a": "new", "to/a/b": "old"})
		must.Error(t, MoveInside(dir, filepath.Join(dir, "from"), filepath.Join(dir, "to")))
		must.Eq(t, "old", mustRead(t, filepath.Join(dir, "to", "a", "b")))
	})

	t.Run("directory in place of a file", func(t *testing.T) {
		dir := t.TempDir()
		makeTree(t, dir, map[string]string{"from/a/b": "new", "to/a": "old"})
		err := MoveInside(dir, filepath.Join(dir, "from"), filepath.Join(dir, "to"))
		must.ErrorIs(t, err, ErrWrongType)
		must.Eq(t, "old", mustRead(t, filepath.Join(dir, "to", "a")))
	})
}

// TestMoveInside_links checks that no link leads the move out of the directory, neither
// one that is moved nor one that a task left in its place.
func TestMoveInside_links(t *testing.T) {
	ci.Parallel(t)

	newDir := func(t *testing.T) (dir, from, to, host string) {
		l := newAllocLayout(t)
		dir = filepath.Join(l.base, "web")
		return dir, filepath.Join(dir, "from"), filepath.Join(dir, "local"), l.host
	}

	t.Run("moved as they are", func(t *testing.T) {
		dir, from, to, host := newDir(t)
		makeTree(t, from, map[string]string{"a": "new"})
		makeTree(t, to, map[string]string{"b": "old"})
		symlink(t, host, filepath.Join(from, "out"))
		symlink(t, "a", filepath.Join(from, "in"))
		must.NoError(t, MoveInside(dir, from, to))
		must.Eq(t, map[string]string{"a": "new", "b": "old", "out": "-> " + host, "in": "-> a"}, treeOf(t, to))
		must.Eq(t, map[string]string{"file": "host"}, treeOf(t, host))
	})

	t.Run("file over a link out", func(t *testing.T) {
		dir, from, to, host := newDir(t)
		makeTree(t, from, map[string]string{"file": "new"})
		makeTree(t, to, nil)
		symlink(t, filepath.Join(host, "file"), filepath.Join(to, "file"))
		must.NoError(t, MoveInside(dir, from, to))
		must.Eq(t, map[string]string{"file": "new"}, treeOf(t, to))
		must.Eq(t, map[string]string{"file": "host"}, treeOf(t, host))
	})

	t.Run("directory over a link out", func(t *testing.T) {
		dir, from, to, host := newDir(t)
		makeTree(t, from, map[string]string{"sub/file": "new"})
		makeTree(t, to, nil)
		symlink(t, host, filepath.Join(to, "sub"))
		must.Error(t, MoveInside(dir, from, to))
		must.Eq(t, map[string]string{"file": "host"}, treeOf(t, host))
	})

	t.Run("directory over a link that stays inside", func(t *testing.T) {
		dir, from, to, _ := newDir(t)
		makeTree(t, from, map[string]string{"sub/file": "new"})
		makeTree(t, to, map[string]string{"real/other": "old"})
		symlink(t, "real", filepath.Join(to, "sub"))
		must.NoError(t, MoveInside(dir, from, to))
		must.Eq(t, map[string]string{"real/file": "new", "real/other": "old", "sub": "-> real"}, treeOf(t, to))
	})

	t.Run("data of a repository over a link out", func(t *testing.T) {
		dir, from, to, host := newDir(t)
		makeTree(t, from, map[string]string{".git/HEAD": "new"})
		makeTree(t, to, nil)
		symlink(t, host, filepath.Join(to, ".git"))
		must.NoError(t, MoveInside(dir, from, to))
		must.Eq(t, map[string]string{".git/HEAD": "new"}, treeOf(t, to))
		must.Eq(t, map[string]string{"file": "host"}, treeOf(t, host))
	})

	t.Run("destination behind a link out", func(t *testing.T) {
		dir, from, to, host := newDir(t)
		makeTree(t, from, map[string]string{"file": "new"})
		symlink(t, host, to)
		must.Error(t, MoveInside(dir, from, to))
		must.Eq(t, map[string]string{"file": "host"}, treeOf(t, host))
	})
}

// TestMoveInside_parallel moves trees that share many directories into one directory at
// the same time, as the artifacts of a task are.
func TestMoveInside_parallel(t *testing.T) {
	ci.Parallel(t)

	dir := t.TempDir()
	to := filepath.Join(dir, "to")
	must.NoError(t, os.Mkdir(to, 0o755))
	expect := map[string]string{}
	errs := make([]error, 4)
	for i := range errs {
		tree := map[string]string{}
		for j := range 300 {
			name := fmt.Sprintf("dir%d/file%d", j, i)
			tree[name], expect[name] = "new", "new"
		}
		makeTree(t, filepath.Join(dir, fmt.Sprint(i)), tree)
	}

	var wg sync.WaitGroup
	start := make(chan struct{})
	for i := range errs {
		wg.Go(func() {
			<-start
			errs[i] = MoveInside(dir, filepath.Join(dir, fmt.Sprint(i)), to)
		})
	}
	close(start)
	wg.Wait()
	for _, err := range errs {
		must.NoError(t, err)
	}
	must.Eq(t, expect, treeOf(t, to))
}
