// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package allocdir

import (
	"context"
	"os"
	"path/filepath"
	"runtime"
	"testing"
	"time"

	"github.com/bacanoo-io/norca/norca/ci"
	"github.com/bacanoo-io/norca/norca/helper/testlog"
	"github.com/shoenig/test/must"
)

func newWatchedDir(t *testing.T) *AllocDir {
	t.Helper()
	d := NewAllocDir(testlog.HCLogger(t), t.TempDir(), "test")
	must.NoError(t, d.Build())
	return d
}

// The follower of a file is told what happens to it. The task owns the directories of the
// path, so whatever it puts there may end the watch of the file, but nothing else.
func TestAllocDir_ChangeEvents(t *testing.T) {
	ci.Parallel(t)

	const gone, truncated, modified, nothing = "deleted", "truncated", "modified", "nothing"
	for _, tc := range []struct {
		name   string
		change func(t *testing.T, file string)
		want   string
		unix   bool
	}{
		{name: "nothing", change: func(*testing.T, string) {}, want: nothing},
		{name: "appended", want: modified, change: func(t *testing.T, file string) {
			must.NoError(t, os.WriteFile(file, []byte("some content"), 0o600))
		}},
		{name: "truncated", want: truncated, change: func(t *testing.T, file string) {
			must.NoError(t, os.Truncate(file, 1))
		}},
		{name: "removed", want: gone, change: func(t *testing.T, file string) {
			must.NoError(t, os.Remove(file))
		}},
		{name: "another file", want: gone, change: func(t *testing.T, file string) {
			must.NoError(t, os.WriteFile(file+".new", []byte("some more content"), 0o600))
			must.NoError(t, os.Rename(file+".new", file))
		}},
		{name: "directory removed", want: gone, change: func(t *testing.T, file string) {
			must.NoError(t, os.RemoveAll(filepath.Dir(file)))
		}},
		{name: "directory is a file", want: gone, change: func(t *testing.T, file string) {
			must.NoError(t, os.RemoveAll(filepath.Dir(file)))
			must.NoError(t, os.WriteFile(filepath.Dir(file), nil, 0o600))
		}},
		{name: "link to itself", want: gone, unix: true, change: func(t *testing.T, file string) {
			must.NoError(t, os.Remove(file))
			must.NoError(t, os.Symlink(filepath.Base(file), file))
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ci.Parallel(t)
			if tc.unix && runtime.GOOS == "windows" {
				t.Skip("links take a privilege on Windows")
			}
			d := newWatchedDir(t)
			file := filepath.Join(d.SharedDir, SharedDataDir, "sub", "f")
			must.NoError(t, os.Mkdir(filepath.Dir(file), 0o700))
			must.NoError(t, os.WriteFile(file, []byte("some"), 0o600))

			changes, err := d.ChangeEvents(t.Context(), "alloc/data/sub/f", 4)
			must.NoError(t, err)
			tc.change(t, file)

			got := nothing
			select {
			case <-changes.Deleted:
				got = gone
			case <-changes.Truncated:
				got = truncated
			case <-changes.Modified:
				got = modified
			case <-time.After(3 * filePollInterval):
			}
			must.Eq(t, tc.want, got)
		})
	}
}

// Whoever follows a file that is not there is told so, as by an open.
func TestAllocDir_ChangeEvents_Missing(t *testing.T) {
	ci.Parallel(t)
	d := newWatchedDir(t)
	_, err := d.ChangeEvents(t.Context(), "alloc/logs/missing", 0)
	must.True(t, os.IsNotExist(err))
}

func TestAllocDir_BlockUntilExists(t *testing.T) {
	ci.Parallel(t)
	d := newWatchedDir(t)
	wait := func(ch chan error) (error, bool) {
		select {
		case err := <-ch:
			return err, true
		case <-time.After(3 * filePollInterval):
			return nil, false
		}
	}

	ch, err := d.BlockUntilExists(t.Context(), "alloc/logs/next")
	must.NoError(t, err)
	_, ended := wait(ch)
	must.False(t, ended)
	must.NoError(t, os.WriteFile(filepath.Join(d.SharedDir, LogDirName, "next"), nil, 0o600))
	err, ended = wait(ch)
	must.True(t, ended)
	must.NoError(t, err)

	if runtime.GOOS != "windows" { // where the error is "does not exist"
		// The wait ends with an error when nothing can appear there any more.
		sub := filepath.Join(d.SharedDir, SharedDataDir, "sub")
		must.NoError(t, os.Mkdir(sub, 0o700))
		ch, err = d.BlockUntilExists(t.Context(), "alloc/data/sub/next")
		must.NoError(t, err)
		must.NoError(t, os.Remove(sub))
		must.NoError(t, os.WriteFile(sub, nil, 0o600))
		err, ended = wait(ch)
		must.True(t, ended)
		must.Error(t, err)
	}

	ctx, cancel := context.WithCancel(t.Context())
	ch, err = d.BlockUntilExists(ctx, "alloc/logs/other")
	must.NoError(t, err)
	cancel()
	_, ended = wait(ch)
	must.True(t, ended)
}
