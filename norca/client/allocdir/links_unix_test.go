// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

//go:build unix

package allocdir

import (
	"archive/tar"
	"bytes"
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"syscall"
	"testing"
	"time"

	"github.com/bacanoo-io/norca/norca/ci"
	"github.com/bacanoo-io/norca/norca/helper/testlog"
	"github.com/shoenig/test/must"
)

// hostDir returns a directory outside of any allocation, with a file, and a
// function that checks that neither was changed.
func hostDir(t *testing.T) (dir string, unchanged func()) {
	t.Helper()
	dir = filepath.Join(t.TempDir(), "host")
	must.NoError(t, os.Mkdir(dir, 0o700))
	file := filepath.Join(dir, "file")
	must.NoError(t, os.WriteFile(file, []byte("host content"), 0o600))
	return dir, func() {
		t.Helper()
		entries, err := os.ReadDir(dir)
		must.NoError(t, err)
		must.Len(t, 1, entries)
		b, err := os.ReadFile(file)
		must.NoError(t, err)
		must.Eq(t, "host content", string(b))
		for path, mode := range map[string]os.FileMode{dir: os.ModeDir | 0o700, file: 0o600} {
			fi, err := os.Stat(path)
			must.NoError(t, err)
			must.Eq(t, mode, fi.Mode())
			must.Eq(t, uint32(os.Geteuid()), fi.Sys().(*syscall.Stat_t).Uid)
		}
	}
}

func within(t *testing.T, f func()) {
	t.Helper()
	done := make(chan struct{})
	go func() {
		defer close(done)
		f()
	}()
	select {
	case <-done:
	case <-time.After(10 * time.Second):
		t.Fatal("blocked")
	}
}

// The file system API gives nothing that a link of a task leads to outside of the
// allocation, also when that is no parent of it.
func TestAllocDir_LinkToHost(t *testing.T) {
	ci.Parallel(t)
	d, td := newSecretsTestDir(t)
	host, unchanged := hostDir(t)
	must.NoError(t, os.Symlink(filepath.Join(host, "file"), filepath.Join(td.LocalDir, "l")))
	must.NoError(t, os.Symlink(host, filepath.Join(td.LocalDir, "d")))
	local := func(name string) string { return filepath.Join(t1.Name, TaskLocal, name) }
	const escapes = "Path escapes the alloc directory"

	for _, path := range []string{local("l"), local("d/file"), local("d"), local("d/missing")} {
		_, err := d.Stat(path)
		must.EqError(t, err, escapes)
		_, err = d.ReadAt(path, 0)
		must.EqError(t, err, escapes)
		_, err = d.List(path)
		must.EqError(t, err, escapes)
		ctx, cancel := context.WithCancel(context.Background())
		_, err = d.BlockUntilExists(ctx, path)
		must.EqError(t, err, escapes)
		_, err = d.ChangeEvents(ctx, path, 0)
		must.EqError(t, err, escapes)
		cancel()
	}
	unchanged()
}

// What was readable stays readable: links that stay inside, relative and absolute,
// a name that starts with two dots, and a client directory that is itself a link.
func TestAllocDir_LinksInside(t *testing.T) {
	ci.Parallel(t)
	top := t.TempDir()
	must.NoError(t, os.Mkdir(filepath.Join(top, "real"), 0o755))
	must.NoError(t, os.Symlink("real", filepath.Join(top, "linked")))
	d := NewAllocDir(testlog.HCLogger(t), filepath.Join(top, "linked"), "test")
	must.NoError(t, d.Build())
	defer d.Destroy()
	td := d.NewTaskDir(t1.Name)
	must.NoError(t, td.Build(false, nil))
	must.NoError(t, os.WriteFile(filepath.Join(td.LocalDir, "..data"), []byte("plain"), 0o600))
	must.NoError(t, os.Symlink("..data", filepath.Join(td.LocalDir, "rel")))
	must.NoError(t, os.Symlink(filepath.Join(td.LocalDir, "..data"), filepath.Join(td.LocalDir, "abs")))
	must.NoError(t, os.Symlink(td.LocalDir, filepath.Join(d.SharedDir, "data", "local")))

	for _, path := range []string{"web/local/..data", "web/local/rel", "web/local/abs", "alloc/data/local/rel"} {
		r, err := d.ReadAt(path, 2)
		must.NoError(t, err, must.Sprint(path))
		must.Eq(t, "ain", readAll(t, r))
		fi, err := d.Stat(path)
		must.NoError(t, err)
		must.Eq(t, filepath.Base(path), fi.Name)
		must.Eq(t, 5, fi.Size)
	}
	files, err := d.List("alloc/data/local")
	must.NoError(t, err)
	must.Len(t, 3, files)
	files, err = d.List("/")
	must.NoError(t, err)
	must.Len(t, 2, files)
	fi, err := d.Stat("/")
	must.NoError(t, err)
	must.True(t, fi.IsDir)
	_, err = d.Stat("web/local/missing")
	must.True(t, os.IsNotExist(err))
	_, err = d.ReadAt("web/local/missing", 0)
	must.True(t, os.IsNotExist(err))
}

// A fifo of a task blocks neither the file system API nor the archive that moves the
// data of the allocation.
func TestAllocDir_Fifo(t *testing.T) {
	ci.Parallel(t)
	d, td := newSecretsTestDir(t)
	must.NoError(t, syscall.Mkfifo(filepath.Join(td.LocalDir, "fifo"), 0o600))
	within(t, func() {
		path := filepath.Join(t1.Name, TaskLocal, "fifo")
		_, err := d.Stat(path)
		must.NoError(t, err)
		_, err = d.ReadAt(path, 0)
		must.Error(t, err)
		must.NoError(t, d.Snapshot(io.Discard))
	})
}

// What can't be moved to another node, and what is not there, is left out of the archive. The
// rest is moved, as on the same node.
func TestAllocDir_Snapshot_LeavesOut(t *testing.T) {
	ci.Parallel(t)
	d, td := newSecretsTestDir(t)
	d.NewTaskDir(t2.Name) // never started
	data := filepath.Join(d.SharedDir, SharedDataDir)
	must.NoError(t, syscall.Mkfifo(filepath.Join(data, "fifo"), 0o600))
	// the name of a socket is short, so it is bound in the working directory
	fd, err := syscall.Socket(syscall.AF_UNIX, syscall.SOCK_STREAM, 0)
	must.NoError(t, err)
	defer syscall.Close(fd)
	dir, err := os.MkdirTemp("", "s")
	must.NoError(t, err)
	defer os.RemoveAll(dir)
	must.NoError(t, syscall.Bind(fd, &syscall.SockaddrUnix{Name: filepath.Join(dir, "sock")}))
	must.NoError(t, os.Rename(filepath.Join(dir, "sock"), filepath.Join(td.LocalDir, "a.sock")))
	must.NoError(t, os.WriteFile(filepath.Join(data, "x"), []byte("data"), 0o600))

	must.Eq(t, []string{"alloc/data||", "alloc/data/x||data", "web/local||", "web/local/plain||plain"}, snapshotOf(t, d))

	must.NoError(t, os.RemoveAll(data))
	must.Eq(t, []string{"web/local||", "web/local/plain||plain"}, snapshotOf(t, d))

	// without the directory of the allocation nothing is known of its data
	must.NoError(t, d.Destroy())
	must.ErrorIs(t, d.Snapshot(io.Discard), os.ErrNotExist)
}

// snapshotOf returns the entries of the archive as name|target of the link|content.
func snapshotOf(t *testing.T, d *AllocDir) (got []string) {
	t.Helper()
	var buf bytes.Buffer
	must.NoError(t, d.Snapshot(&buf))
	r := tar.NewReader(&buf)
	for {
		hdr, err := r.Next()
		if errors.Is(err, io.EOF) {
			return got
		}
		must.NoError(t, err)
		b, err := io.ReadAll(r)
		must.NoError(t, err)
		got = append(got, hdr.Name+"|"+hdr.Linkname+"|"+string(b))
	}
}

// Build runs again when the client starts again. What a task put in place of a shared
// directory stays as it is, and the other directories are there.
func TestAllocDir_Build_Links(t *testing.T) {
	ci.Parallel(t)
	d, _ := newSecretsTestDir(t)
	host, unchanged := hostDir(t)
	data, logs := filepath.Join(d.SharedDir, SharedDataDir), filepath.Join(d.SharedDir, LogDirName)
	must.NoError(t, os.Remove(data))
	must.NoError(t, os.Symlink(host, data))
	must.NoError(t, os.Remove(logs))
	must.NoError(t, d.Build())
	unchanged()
	fi, err := os.Lstat(logs)
	must.NoError(t, err)
	must.Eq(t, os.ModeDir|0o777, fi.Mode())
}

// The directory of a task can hold what came with the data of an earlier allocation.
func TestTaskDir_Build_Links(t *testing.T) {
	ci.Parallel(t)
	for _, name := range []string{TaskLocal, TmpDirName, TaskSecrets, TaskPrivate, SharedAllocName} {
		t.Run(name, func(t *testing.T) {
			if name == SharedAllocName {
				MountCompatible(t)
			}
			d := NewAllocDir(testlog.HCLogger(t), t.TempDir(), "test")
			must.NoError(t, d.Build())
			defer d.Destroy()
			host, unchanged := hostDir(t)
			td := d.NewTaskDir(t1.Name)
			must.NoError(t, os.Mkdir(td.Dir, 0o755))
			must.NoError(t, os.Symlink(host, filepath.Join(td.Dir, name)))
			must.ErrorContains(t, td.Build(name == SharedAllocName, nil), "symbolic link")
			unchanged()
			must.NoError(t, d.Destroy())
			unchanged()
		})
	}
}

// The archive has the links as links, and the whole tree in the order of its names.
func TestAllocDir_Snapshot_Links(t *testing.T) {
	ci.Parallel(t)
	d, td := newSecretsTestDir(t)
	host, unchanged := hostDir(t)
	must.NoError(t, os.MkdirAll(filepath.Join(td.LocalDir, "b", "c"), 0o755))
	must.NoError(t, os.WriteFile(filepath.Join(td.LocalDir, "b", "c", "f"), []byte("deep"), 0o600))
	must.NoError(t, os.Symlink(host, filepath.Join(td.LocalDir, "a")))
	must.NoError(t, os.Remove(filepath.Join(d.SharedDir, SharedDataDir)))
	must.NoError(t, os.Symlink(host, filepath.Join(d.SharedDir, SharedDataDir)))

	must.Eq(t, []string{
		"alloc/data|" + host + "|",
		"web/local||",
		"web/local/a|" + host + "|",
		"web/local/b||",
		"web/local/b/c||",
		"web/local/b/c/f||deep",
		"web/local/plain||plain",
	}, snapshotOf(t, d))
	unchanged()
}
