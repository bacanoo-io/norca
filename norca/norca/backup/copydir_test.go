// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package backup

import (
	"context"
	"errors"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/shoenig/test/must"

	"github.com/bacanoo-io/norca/norca/ci"
)

// Another program can also write over a file that the copy has written, or put its own in the place.
// Then it is a file of that program, and it stays.
func TestCopyDir_ChangedByOthers(t *testing.T) {
	ci.Parallel(t)
	const folder = "2026/12/29/a"
	write := func(t *testing.T, file, content string, at time.Time) {
		must.NoError(t, os.WriteFile(file, []byte(content), 0o600))
		must.NoError(t, os.Chtimes(file, at, at))
	}
	for name, tc := range map[string]struct {
		file   string // that others change
		change func(t *testing.T, file string, written time.Time)
		told   bool
	}{
		"another file": {LatestKey, func(t *testing.T, file string, written time.Time) {
			write(t, file+".new", "content", written)
			must.NoError(t, os.Rename(file+".new", file))
		}, true},
		"written again": {LatestKey, func(t *testing.T, file string, written time.Time) {
			write(t, file, "CONTENT", written.Add(time.Minute))
		}, true},
		"longer": {LatestKey, func(t *testing.T, file string, written time.Time) {
			write(t, file, "content and more", written)
		}, true},
		"a directory in its place": {LatestKey, func(t *testing.T, file string, _ time.Time) {
			must.NoError(t, os.Remove(file))
			must.NoError(t, os.Mkdir(file, 0o700))
		}, true},
		"a file in the place of the folder": {folder, func(t *testing.T, file string, _ time.Time) {
			must.NoError(t, os.RemoveAll(file))
			must.NoError(t, os.WriteFile(file, nil, 0o600))
		}, false},
	} {
		t.Run(name, func(t *testing.T) {
			dir := filepath.Join(t.TempDir(), "copy")
			d, err := openCopyDir(dir)
			must.NoError(t, err)
			defer d.close()
			must.NoError(t, d.makeFolder(folder))
			must.NoError(t, d.Put(t.Context(), LatestKey, strings.NewReader("content"), 7, ""))

			file := filepath.Join(dir, filepath.FromSlash(tc.file))
			info, err := os.Stat(file)
			must.NoError(t, err)
			tc.change(t, file, info.ModTime())
			before, err := os.Stat(file)
			must.NoError(t, err)

			expected := "no copy"
			if tc.told {
				expected += "; not removed, because it is not as this run wrote it any more: " + quoted(file)
			}
			must.EqError(t, d.undo(t.Context(), errors.New("no copy")), expected)
			after, err := os.Stat(file)
			must.NoError(t, err)
			must.True(t, os.SameFile(before, after))

			// All else is gone.
			for p := file; p != dir; p = filepath.Dir(p) {
				must.NoError(t, os.Remove(p))
			}
			must.NoError(t, os.Remove(dir))
		})
	}
}

// What somebody else has removed already is not left.
func TestCopyDir_RemovedByOthers(t *testing.T) {
	ci.Parallel(t)
	dir := filepath.Join(t.TempDir(), "copy")
	d, err := openCopyDir(dir)
	must.NoError(t, err)
	defer d.close()
	must.NoError(t, d.makeFolder("2026/12/29/a"))
	for _, key := range []string{"2026/12/29/a/" + StateKey, LatestKey} {
		must.NoError(t, d.Put(t.Context(), key, strings.NewReader("content"), 7, ""))
	}
	must.NoError(t, os.RemoveAll(filepath.Join(dir, "2026")))
	must.NoError(t, os.Remove(filepath.Join(dir, LatestKey)))
	must.EqError(t, d.undo(t.Context(), errors.New("no copy")), "no copy")
	_, err = os.Stat(dir)
	must.ErrorIs(t, err, fs.ErrNotExist)
}

// An interrupt while the last bytes are written ends the write: nobody waits for the file any more.
func TestDirectory_InterruptAtTheEndOfAFile(t *testing.T) {
	ci.Parallel(t)
	d, err := openCopyDir(t.TempDir())
	must.NoError(t, err)
	defer d.close()
	server, _ := testDirDestination(t)
	for name, dest := range map[string]Destination{"a copy": d, "a server": server} {
		t.Run(name, func(t *testing.T) {
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			err := dest.Put(ctx, LatestKey, readerFunc(func([]byte) (int, error) {
				cancel()
				return 0, io.EOF
			}), 0, "")
			must.ErrorIs(t, err, context.Canceled)
			_, err = dest.Get(t.Context(), LatestKey)
			must.ErrorIs(t, err, ErrNotFound)
		})
	}
}

// A file of others is not replaced, not even one that has come while this one was written.
func TestCopyDir_ReplacesNothing(t *testing.T) {
	ci.Parallel(t)
	dir := t.TempDir()
	d, err := openCopyDir(dir)
	must.NoError(t, err)
	defer d.close()
	must.NoError(t, d.makeFolder("2026/12/29/a"))
	file := filepath.Join(dir, LatestKey)
	content := strings.NewReader("content")
	err = d.Put(t.Context(), LatestKey, readerFunc(func(p []byte) (int, error) {
		must.NoError(t, os.WriteFile(file, []byte("of others"), 0o600))
		return content.Read(p)
	}), 7, "")
	must.ErrorContains(t, err, LatestKey+": it is there already, and not from this run")
	must.EqError(t, d.undo(t.Context(), err), err.Error())
	must.Eq(t, map[string]string{LatestKey: "of others"}, contents(t, dir))
	_, err = os.Stat(filepath.Join(dir, "2026"))
	must.ErrorIs(t, err, fs.ErrNotExist)
}

// A directory that the copy has made is removed only where it made it.
func TestCopyDir_NewAndElsewhere(t *testing.T) {
	ci.Parallel(t)
	base := t.TempDir()
	before, after, parent := filepath.Join(base, "before"), filepath.Join(base, "after"), filepath.Join(base, "parent")
	must.NoError(t, os.Mkdir(before, 0o700))
	must.NoError(t, os.MkdirAll(filepath.Join(after, "copy"), 0o700))
	link(t, before, parent)

	d, err := openCopyDir(filepath.Join(parent, "copy"))
	must.NoError(t, err)
	defer d.close()
	must.NoError(t, d.makeFolder("2026/12/29/a"))
	must.NoError(t, os.Remove(parent))
	link(t, after, parent)
	must.EqError(t, d.undo(t.Context(), errors.New("no copy")), "no copy")
	_, err = os.Stat(filepath.Join(after, "copy"))
	must.NoError(t, err, must.Sprint("the directory of somebody else was removed"))
	entries, err := os.ReadDir(filepath.Join(before, "copy"))
	must.NoError(t, err)
	must.SliceEmpty(t, entries)
}
