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
	"strconv"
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
			d, err := openCopyDir(t.Context(), dir)
			must.NoError(t, err)
			defer d.close()
			must.NoError(t, d.makeFolder(t.Context(), folder))
			must.NoError(t, d.Put(t.Context(), LatestKey, strings.NewReader("content"), 7, ""))

			file := filepath.Join(dir, filepath.FromSlash(tc.file))
			info, err := os.Stat(file)
			must.NoError(t, err)
			tc.change(t, file, info.ModTime())
			before, err := os.Stat(file)
			must.NoError(t, err)

			expected := "no copy"
			if tc.told {
				expected += "; not removed, because another program may have changed it: " + quoted(file)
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

// The clock of a file system goes in steps: two programs that write one after the other can give a
// file the same time.
func TestCopyDir_WrittenOverAtOnce(t *testing.T) {
	ci.Parallel(t)
	dir := t.TempDir()
	d, err := openCopyDir(t.Context(), dir)
	must.NoError(t, err)
	defer d.close()
	expected := make(map[string]string)
	for i := range 50 {
		name := strconv.Itoa(i)
		must.NoError(t, d.Put(t.Context(), name, strings.NewReader("content"), 7, ""))
		must.NoError(t, os.WriteFile(filepath.Join(dir, name), []byte("CONTENT"), 0o600))
		expected[name] = "CONTENT"
	}
	must.ErrorContains(t, d.undo(t.Context(), errors.New("no copy")), "another program may have changed it")
	must.Eq(t, expected, contents(t, dir))
}

// If the system did not say which file this run made, the one that is there can be of others.
func TestCopyDir_FileNotKnown(t *testing.T) {
	ci.Parallel(t)
	dir := t.TempDir()
	d, err := openCopyDir(t.Context(), dir)
	must.NoError(t, err)
	defer d.close()
	d.made = []*madeFile{{name: LatestKey}}
	file := filepath.Join(dir, LatestKey)
	must.NoError(t, os.WriteFile(file, nil, 0o600))
	must.EqError(t, d.undo(t.Context(), errors.New("no copy")),
		"no copy; not removed, because another program may have changed it: "+quoted(file))
	must.Eq(t, []string{LatestKey}, files(t, dir))
}

// A disk that does not answer any more is given up after an interrupt, also while the directory is
// opened or made: as with a write, nobody waits for a call that hangs, and nobody uses what it uses.
func TestCopyDir_DiskHangs(t *testing.T) {
	ci.Parallel(t)
	parent := t.TempDir()
	d, err := openCopyDir(t.Context(), filepath.Join(parent, "copy"))
	must.NoError(t, err)
	d.hanging = make(chan struct{})
	refused := fileURL(d.root) + " does not answer"
	must.EqError(t, d.open(t.Context()), refused)
	must.EqError(t, d.makeFolder(t.Context(), "2026/12/29/a"), refused)
	entries, err := os.ReadDir(parent)
	must.NoError(t, err)
	must.SliceEmpty(t, entries)

	d, err = openCopyDir(t.Context(), parent)
	must.NoError(t, err)
	d.hanging = make(chan struct{})
	d.close()
	_, err = d.held.Stat(".")
	must.NoError(t, err)
	d.hanging = nil
	d.close()
	_, err = d.held.Stat(".")
	must.Error(t, err)
}

// What somebody else has removed already is not left.
func TestCopyDir_RemovedByOthers(t *testing.T) {
	ci.Parallel(t)
	dir := filepath.Join(t.TempDir(), "copy")
	d, err := openCopyDir(t.Context(), dir)
	must.NoError(t, err)
	defer d.close()
	must.NoError(t, d.makeFolder(t.Context(), "2026/12/29/a"))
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
	d, err := openCopyDir(t.Context(), t.TempDir())
	must.NoError(t, err)
	defer d.close()
	server, _ := testDirDestination(t)
	for name, tc := range map[string]struct {
		dest Destination
		undo func(error) error
	}{
		"a copy":   {d, func(err error) error { return d.undo(t.Context(), err) }},
		"a server": {server, func(err error) error { return err }},
	} {
		t.Run(name, func(t *testing.T) {
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			err := tc.dest.Put(ctx, LatestKey, readerFunc(func([]byte) (int, error) {
				cancel()
				return 0, io.EOF
			}), 0, "")
			must.ErrorIs(t, err, context.Canceled)
			must.EqError(t, tc.undo(err), err.Error())
			_, err = tc.dest.Get(t.Context(), LatestKey)
			must.ErrorIs(t, err, ErrNotFound)
		})
	}
}

// A file of others is not replaced and not removed, whenever it comes.
func TestCopyDir_ReplacesNothing(t *testing.T) {
	ci.Parallel(t)
	theirs := time.Date(2026, 1, 2, 3, 4, 6, 0, time.UTC)
	putByOthers := func(t *testing.T, file string) {
		f, err := os.OpenFile(file, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
		must.NoError(t, err)
		_, err = f.WriteString("of others")
		must.NoError(t, err)
		must.NoError(t, f.Close())
		must.NoError(t, os.Chtimes(file, theirs, theirs))
	}
	for name, tc := range map[string]struct {
		before func(t *testing.T, file string)
		during func(t *testing.T, file string)
		err    string // empty when the copy gets its file
		told   bool
	}{
		"there before": {before: putByOthers, err: "it is there already, and not from this run"},
		// So a program that replaces nothing either can't lose its file.
		"the name is taken from the start": {during: func(t *testing.T, file string) {
			_, err := os.OpenFile(file, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
			must.ErrorIs(t, err, fs.ErrExist)
		}},
		"put in the place while it is written": {during: func(t *testing.T, file string) {
			must.NoError(t, os.Remove(file))
			putByOthers(t, file)
		}, err: "another program has put its own file there", told: true},
	} {
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			d, err := openCopyDir(t.Context(), dir)
			must.NoError(t, err)
			defer d.close()
			must.NoError(t, d.makeFolder(t.Context(), "2026/12/29/a"))
			file := filepath.Join(dir, LatestKey)
			if tc.before != nil {
				tc.before(t, file)
			}
			content := strings.NewReader("content")
			err = d.Put(t.Context(), LatestKey, readerFunc(func(p []byte) (int, error) {
				if tc.during != nil && content.Len() == 7 {
					tc.during(t, file)
				}
				return content.Read(p)
			}), 7, "")
			if tc.err == "" {
				must.NoError(t, err)
				must.Eq(t, map[string]string{LatestKey: "content"}, contents(t, dir))
				must.EqError(t, d.undo(t.Context(), errors.New("no copy")), "no copy")
				must.MapEmpty(t, contents(t, dir))
				return
			}
			must.ErrorContains(t, err, LatestKey+": "+tc.err)
			expected := err.Error()
			if tc.told {
				expected += "; not removed, because another program may have changed it: " + quoted(file)
			}
			must.EqError(t, d.undo(t.Context(), err), expected)
			must.Eq(t, map[string]string{LatestKey: "of others"}, contents(t, dir))
			info, err := os.Stat(file)
			must.NoError(t, err)
			must.True(t, theirs.Equal(info.ModTime()), must.Sprint("the time of their file has changed"))
			_, err = os.Stat(filepath.Join(dir, "2026"))
			must.ErrorIs(t, err, fs.ErrNotExist)
		})
	}
}

// A directory that the copy has made is removed only where it made it. If its path leads elsewhere
// after that, the error says that it is left.
func TestCopyDir_NewAndElsewhere(t *testing.T) {
	ci.Parallel(t)
	for _, others := range []bool{false, true} {
		t.Run(map[bool]string{false: "empty", true: "with a file of others"}[others], func(t *testing.T) {
			base := t.TempDir()
			before, after, parent := filepath.Join(base, "before"), filepath.Join(base, "after"), filepath.Join(base, "parent")
			must.NoError(t, os.Mkdir(before, 0o700))
			must.NoError(t, os.MkdirAll(filepath.Join(after, "copy"), 0o700))
			link(t, before, parent)

			dir := filepath.Join(parent, "copy")
			d, err := openCopyDir(t.Context(), dir)
			must.NoError(t, err)
			defer d.close()
			must.NoError(t, d.makeFolder(t.Context(), "2026/12/29/a"))
			expected := "no copy; an empty directory can be left, the one that was at " + quoted(dir) + " when this run made it"
			if others {
				must.NoError(t, os.WriteFile(filepath.Join(dir, "other"), nil, 0o600))
				expected = "no copy"
			}
			must.NoError(t, os.Remove(parent))
			link(t, after, parent)
			must.EqError(t, d.undo(t.Context(), errors.New("no copy")), expected)
			_, err = os.Stat(filepath.Join(after, "copy"))
			must.NoError(t, err, must.Sprint("the directory of somebody else was removed"))
			_, err = os.Stat(filepath.Join(before, "copy", "2026"))
			must.ErrorIs(t, err, fs.ErrNotExist)
		})
	}
}
