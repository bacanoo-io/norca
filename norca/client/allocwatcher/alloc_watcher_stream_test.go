// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package allocwatcher

import (
	"archive/tar"
	"bytes"
	"context"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/bacanoo-io/norca/norca/ci"
	"github.com/bacanoo-io/norca/norca/client/allocdir"
	"github.com/bacanoo-io/norca/norca/helper/testlog"
	"github.com/stretchr/testify/require"
)

// snapshotEntry is one entry of a test snapshot.
type snapshotEntry struct {
	name     string
	typeflag byte
	linkname string
	mode     int64
	body     string
}

func dirEntry(name string) snapshotEntry {
	return snapshotEntry{name: name, typeflag: tar.TypeDir, mode: 0o755}
}

func fileEntry(name, body string) snapshotEntry {
	return snapshotEntry{name: name, typeflag: tar.TypeReg, mode: 0o644, body: body}
}

func symlinkEntry(name, target string) snapshotEntry {
	return snapshotEntry{name: name, typeflag: tar.TypeSymlink, linkname: target, mode: 0o777}
}

// buildSnapshot writes the entries as a tar stream, the form a previous node
// sends.
func buildSnapshot(t *testing.T, entries ...snapshotEntry) io.ReadCloser {
	t.Helper()

	buf := new(bytes.Buffer)
	tw := tar.NewWriter(buf)
	for _, e := range entries {
		hdr := &tar.Header{
			Name:     e.name,
			Typeflag: e.typeflag,
			Linkname: e.linkname,
			Mode:     e.mode,
			ModTime:  time.Now(),
		}
		if e.typeflag == tar.TypeReg {
			hdr.Size = int64(len(e.body))
		}
		require.NoError(t, tw.WriteHeader(hdr))
		if e.typeflag == tar.TypeReg {
			_, err := io.WriteString(tw, e.body)
			require.NoError(t, err)
		}
	}
	require.NoError(t, tw.Close())

	return io.NopCloser(buf)
}

func newStreamTestPrevAlloc(t *testing.T) *remotePrevAlloc {
	return &remotePrevAlloc{
		logger:      testlog.HCLogger(t),
		allocID:     "new",
		prevAllocID: "prev",
		migrate:     true,
	}
}

// TestPrevAlloc_StreamAllocDir_Layout asserts that the data dir and the local
// dirs of the tasks of a snapshot are written below the destination.
func TestPrevAlloc_StreamAllocDir_Layout(t *testing.T) {
	ci.Parallel(t)

	dest := t.TempDir()
	rc := buildSnapshot(t,
		dirEntry("alloc/data"),
		fileEntry("alloc/data/a.txt", "a"),
		dirEntry("web/local/"),
		dirEntry("web/local/sub"),
		fileEntry("web/local/sub/b.txt", "b"),
	)

	require.NoError(t, newStreamTestPrevAlloc(t).streamAllocDir(context.Background(), rc, dest))

	got, err := os.ReadFile(filepath.Join(dest, "alloc", "data", "a.txt"))
	require.NoError(t, err)
	require.Equal(t, "a", string(got))

	got, err = os.ReadFile(filepath.Join(dest, "web", "local", "sub", "b.txt"))
	require.NoError(t, err)
	require.Equal(t, "b", string(got))
}

// TestPrevAlloc_StreamAllocDir_RejectsNames asserts that a snapshot entry
// outside the data dir and the local dirs, or one that leaves the destination,
// fails the migration before anything is written for it.
func TestPrevAlloc_StreamAllocDir_RejectsNames(t *testing.T) {
	ci.Parallel(t)

	cases := []struct {
		name  string
		entry snapshotEntry
		want  string
	}{
		{name: "parent dir", entry: fileEntry("../escape.txt", "x"), want: "outside the alloc dir"},
		{name: "parent dir after a prefix", entry: fileEntry("alloc/data/../../../escape.txt", "x"), want: "outside the alloc dir"},
		{name: "absolute", entry: fileEntry("/escape.txt", "x"), want: "outside the alloc dir"},
		{name: "prefix cleaned away", entry: fileEntry("alloc/data/../../escape.txt", "x"), want: "neither in the data dir"},
		{name: "logs dir", entry: fileEntry("alloc/logs/escape.txt", "x"), want: "neither in the data dir"},
		{name: "secrets dir", entry: fileEntry("web/secrets/escape.txt", "x"), want: "neither in the data dir"},
		{name: "task dir", entry: dirEntry("web"), want: "neither in the data dir"},
		{name: "data dir as a file", entry: fileEntry("alloc/data", "x"), want: "must be a directory"},
		{name: "local dir as a file", entry: fileEntry("web/local", "x"), want: "must be a directory"},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			parent := t.TempDir()
			dest := filepath.Join(parent, "dest")
			require.NoError(t, os.Mkdir(dest, 0o755))

			rc := buildSnapshot(t, dirEntry("alloc/data"), tc.entry)
			err := newStreamTestPrevAlloc(t).streamAllocDir(context.Background(), rc, dest)
			require.ErrorContains(t, err, tc.want)

			require.NoFileExists(t, filepath.Join(parent, "escape.txt"))
			require.NoFileExists(t, filepath.Join(dest, "escape.txt"))
		})
	}
}

// TestPrevAlloc_StreamAllocDir_ErrorMessageBounded asserts that the error
// message a previous node sends in place of a snapshot is read up to a bound.
func TestPrevAlloc_StreamAllocDir_ErrorMessageBounded(t *testing.T) {
	ci.Parallel(t)

	prevAlloc := newStreamTestPrevAlloc(t)
	message := strings.Repeat("x", 4*maxSnapshotErrorSize)
	rc := buildSnapshot(t, fileEntry(allocdir.SnapshotErrorFilename(prevAlloc.prevAllocID), message))

	err := prevAlloc.streamAllocDir(context.Background(), rc, t.TempDir())
	require.Error(t, err)
	require.Contains(t, err.Error(), strings.Repeat("x", 100))
	require.Less(t, len(err.Error()), maxSnapshotErrorSize+200)
}
