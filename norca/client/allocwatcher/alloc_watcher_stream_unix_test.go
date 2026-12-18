// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

//go:build !windows

package allocwatcher

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/bacanoo-io/norca/norca/ci"
	"github.com/stretchr/testify/require"
)

// TestPrevAlloc_StreamAllocDir_SymlinkEscape asserts that a symlink of a
// snapshot cannot be used to write outside the destination, and that the top of
// a local dir cannot be a symlink.
func TestPrevAlloc_StreamAllocDir_SymlinkEscape(t *testing.T) {
	ci.Parallel(t)

	cases := []struct {
		name    string
		entries func(outside string) []snapshotEntry
		want    string
	}{
		{
			name: "file through an absolute symlink",
			entries: func(outside string) []snapshotEntry {
				return []snapshotEntry{
					symlinkEntry("alloc/data/evil", outside),
					fileEntry("alloc/data/evil/escape.txt", "x"),
				}
			},
		},
		{
			name: "file through a relative symlink",
			entries: func(string) []snapshotEntry {
				return []snapshotEntry{
					symlinkEntry("alloc/data/up", "../../.."),
					fileEntry("alloc/data/up/escape.txt", "x"),
				}
			},
		},
		{
			name: "directory through a symlink",
			entries: func(outside string) []snapshotEntry {
				return []snapshotEntry{
					symlinkEntry("alloc/data/evil", outside),
					dirEntry("alloc/data/evil/escape.txt"),
				}
			},
		},
		{
			name: "local dir as a symlink",
			entries: func(outside string) []snapshotEntry {
				return []snapshotEntry{symlinkEntry("web/local", outside)}
			},
			want: "must be a directory",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			// dest is parent/dest, so "../../.." from alloc/data/up is
			// parent itself.
			parent := t.TempDir()
			dest := filepath.Join(parent, "dest")
			require.NoError(t, os.Mkdir(dest, 0o755))
			outside := t.TempDir()

			entries := append([]snapshotEntry{dirEntry("alloc/data")}, tc.entries(outside)...)
			err := newStreamTestPrevAlloc(t).streamAllocDir(context.Background(), buildSnapshot(t, entries...), dest)
			require.Error(t, err)
			if tc.want != "" {
				require.ErrorContains(t, err, tc.want)
			}

			require.NoFileExists(t, filepath.Join(outside, "escape.txt"))
			require.NoDirExists(t, filepath.Join(outside, "escape.txt"))
			require.NoFileExists(t, filepath.Join(parent, "escape.txt"))
		})
	}
}

// TestPrevAlloc_StreamAllocDir_PermissionBitsOnly asserts that setuid, setgid
// and sticky bits of a snapshot are not applied on this node.
func TestPrevAlloc_StreamAllocDir_PermissionBitsOnly(t *testing.T) {
	ci.Parallel(t)

	dest := t.TempDir()
	setuid := fileEntry("alloc/data/tool", "#!/bin/sh\n")
	setuid.mode = 0o4755
	setgidDir := dirEntry("alloc/data/shared")
	setgidDir.mode = 0o3775

	rc := buildSnapshot(t, dirEntry("alloc/data"), setuid, setgidDir)
	require.NoError(t, newStreamTestPrevAlloc(t).streamAllocDir(context.Background(), rc, dest))

	special := os.ModeSetuid | os.ModeSetgid | os.ModeSticky

	fi, err := os.Lstat(filepath.Join(dest, "alloc", "data", "tool"))
	require.NoError(t, err)
	require.Zero(t, fi.Mode()&special, "file mode %v", fi.Mode())
	require.Equal(t, os.FileMode(0o755), fi.Mode().Perm())

	fi, err = os.Lstat(filepath.Join(dest, "alloc", "data", "shared"))
	require.NoError(t, err)
	require.True(t, fi.IsDir())
	require.Zero(t, fi.Mode()&special, "dir mode %v", fi.Mode())
}
