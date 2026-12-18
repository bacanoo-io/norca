// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

//go:build !windows

package allocdir

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/bacanoo-io/norca/norca/ci"
	"github.com/bacanoo-io/norca/norca/helper/testlog"
	"github.com/bacanoo-io/norca/norca/norca/structs"
	"github.com/stretchr/testify/require"
)

// TestAllocDir_MoveRefusesSymlinks asserts that Move refuses a data dir or a
// task local dir that is a symlink, so the new alloc dir never gets a dir that
// points somewhere else on the node.
func TestAllocDir_MoveRefusesSymlinks(t *testing.T) {
	ci.Parallel(t)

	cases := []struct {
		name string
		// link replaces a dir of the previous alloc dir by a symlink and
		// returns the path of that dir in the new alloc dir.
		link func(t *testing.T, prev, next *AllocDir, outside string) string
		want string
	}{
		{
			name: "data dir",
			link: func(t *testing.T, prev, next *AllocDir, outside string) string {
				dataDir := filepath.Join(prev.SharedDir, SharedDataDir)
				require.NoError(t, os.RemoveAll(dataDir))
				require.NoError(t, os.Symlink(outside, dataDir))
				return filepath.Join(next.SharedDir, SharedDataDir)
			},
			want: "error moving data dir",
		},
		{
			name: "task local dir",
			link: func(t *testing.T, prev, next *AllocDir, outside string) string {
				td := prev.NewTaskDir(t1.Name)
				require.NoError(t, td.Build(false, nil))
				require.NoError(t, os.RemoveAll(td.LocalDir))
				require.NoError(t, os.Symlink(outside, td.LocalDir))
				return next.NewTaskDir(t1.Name).LocalDir
			},
			want: "error moving task",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			prev := NewAllocDir(testlog.HCLogger(t), t.TempDir(), "prev")
			require.NoError(t, prev.Build())
			defer prev.Destroy()

			next := NewAllocDir(testlog.HCLogger(t), t.TempDir(), "next")
			require.NoError(t, next.Build())
			defer next.Destroy()

			outside := t.TempDir()
			moved := tc.link(t, prev, next, outside)

			err := next.Move(prev, []*structs.Task{t1})
			require.ErrorContains(t, err, tc.want)
			require.ErrorContains(t, err, "is not a directory")

			if fi, err := os.Lstat(moved); err == nil {
				require.Zero(t, fi.Mode()&os.ModeSymlink, "%s became a symlink", moved)
			}
		})
	}
}
