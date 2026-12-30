// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package taskfs

import (
	"errors"
	"io"
	"os"
	"path/filepath"
	"testing"

	"github.com/bacanoo-io/norca/norca/ci"
	"github.com/shoenig/test/must"
)

// allocLayout is the directory of an allocation with the tasks web and db,
// and a host directory next to it with the file "file".
type allocLayout struct {
	base, logs, secrets, dbSecrets string

	host, hostFile string
}

func newAllocLayout(t *testing.T) *allocLayout {
	t.Helper()
	top := t.TempDir()
	base := filepath.Join(top, "allocs", "id")
	l := &allocLayout{
		base:      base,
		logs:      filepath.Join(base, "alloc", "logs"),
		secrets:   filepath.Join(base, "web", "secrets"),
		dbSecrets: filepath.Join(base, "db", "secrets"),
		host:      filepath.Join(top, "host"),
	}
	l.hostFile = filepath.Join(l.host, "file")
	for _, dir := range []string{l.logs, l.secrets, l.dbSecrets, l.host} {
		must.NoError(t, os.MkdirAll(dir, 0o755))
	}
	must.NoError(t, os.WriteFile(l.hostFile, []byte("host"), 0o600))
	must.NoError(t, os.WriteFile(filepath.Join(l.dbSecrets, "file"), []byte("db"), 0o600))
	return l
}

func symlink(t *testing.T, target, name string) {
	t.Helper()
	if err := os.Symlink(target, name); err != nil {
		t.Skipf("no symbolic links here: %v", err)
	}
}

func mustRead(t *testing.T, path string) string {
	t.Helper()
	b, err := os.ReadFile(path)
	must.NoError(t, err)
	return string(b)
}

func names(t *testing.T, dir string) []string {
	t.Helper()
	entries, err := os.ReadDir(dir)
	must.NoError(t, err)
	out := []string{}
	for _, e := range entries {
		out = append(out, e.Name())
	}
	return out
}

func TestWriteFile(t *testing.T) {
	ci.Parallel(t)
	l := newAllocLayout(t)
	path := filepath.Join(l.secrets, "token")

	must.NoError(t, WriteFile(l.base, path, []byte("one"), 0o600))
	must.Eq(t, "one", mustRead(t, path))
	must.NoError(t, WriteFile(l.base, path, []byte("2"), 0o600))
	must.Eq(t, "2", mustRead(t, path))
	must.Eq(t, []string{"token"}, names(t, l.secrets))

	b, err := ReadFile(l.base, path)
	must.NoError(t, err)
	must.Eq(t, "2", string(b))

	err = WriteFile(l.base, filepath.Join(l.base, "web", "missing", "token"), nil, 0o600)
	must.ErrorIs(t, err, os.ErrNotExist)
}

func TestWriteFile_OutsideBase(t *testing.T) {
	ci.Parallel(t)
	l := newAllocLayout(t)
	must.Error(t, WriteFile(l.base, l.hostFile, []byte("x"), 0o600))
	must.Error(t, WriteFile(l.base, filepath.Join(l.base, "..", "..", "host", "file"), []byte("x"), 0o600))
	must.Eq(t, "host", mustRead(t, l.hostFile))

	d, err := OpenDir(l.base, l.secrets)
	must.NoError(t, err)
	defer d.Close()
	for _, name := range []string{"", ".", "..", "../../../host/file", "a/b", l.hostFile} {
		must.Error(t, d.WriteFile(name, []byte("x"), 0o600, NoOwner), must.Sprintf("%q", name))
		_, err := d.Open(name)
		must.Error(t, err, must.Sprintf("%q", name))
	}
}

// Whatever a task puts at the name of a file, the new file takes the name and
// what the name led to stays as it is.
func TestWriteFile_ReplacesLinks(t *testing.T) {
	ci.Parallel(t)
	for _, tc := range []struct {
		name string
		link func(t *testing.T, l *allocLayout, path string)
	}{
		{"link to a host file", func(t *testing.T, l *allocLayout, path string) { symlink(t, l.hostFile, path) }},
		{"link to a missing host file", func(t *testing.T, l *allocLayout, path string) {
			symlink(t, filepath.Join(l.host, "new"), path)
		}},
		{"relative link to the other task", func(t *testing.T, l *allocLayout, path string) {
			symlink(t, filepath.Join("..", "..", "db", "secrets", "file"), path)
		}},
		{"hard link", func(t *testing.T, l *allocLayout, path string) { must.NoError(t, os.Link(l.hostFile, path)) }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			l := newAllocLayout(t)
			path := filepath.Join(l.secrets, "token")
			tc.link(t, l, path)
			must.NoError(t, WriteFile(l.base, path, []byte("token"), 0o600))

			must.Eq(t, "token", mustRead(t, path))
			fi, err := os.Lstat(path)
			must.NoError(t, err)
			must.True(t, fi.Mode().IsRegular())
			must.Eq(t, "host", mustRead(t, l.hostFile))
			must.Eq(t, "db", mustRead(t, filepath.Join(l.dbSecrets, "file")))
			must.Eq(t, []string{"file"}, names(t, l.host))
			must.Eq(t, []string{"token"}, names(t, l.secrets))
		})
	}
}

// A link in the middle of the path is an error for every function, also when it
// stays in the allocation.
func TestMiddleLink(t *testing.T) {
	ci.Parallel(t)
	for _, tc := range []struct {
		name   string
		target func(l *allocLayout) string
	}{
		{"to the host", func(l *allocLayout) string { return l.host }},
		{"to the other task", func(*allocLayout) string { return filepath.Join("..", "db", "secrets") }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			l := newAllocLayout(t)
			must.NoError(t, os.Remove(l.secrets))
			symlink(t, tc.target(l), l.secrets)
			path := filepath.Join(l.secrets, "file")

			must.ErrorIs(t, WriteFile(l.base, path, []byte("x"), 0o600), ErrWrongType)
			_, err := ReadFile(l.base, path)
			must.ErrorIs(t, err, ErrWrongType)
			_, err = OpenAppend(l.base, path, 0o600)
			must.ErrorIs(t, err, ErrWrongType)
			must.ErrorIs(t, RemoveAll(l.base, path), ErrWrongType)
			_, err = MkdirAll(l.base, filepath.Join(l.secrets, "dir"), 0o755)
			must.ErrorIs(t, err, ErrWrongType)
			_, err = OpenDir(l.base, l.secrets)
			must.ErrorIs(t, err, ErrWrongType)
			must.StrContains(t, err.Error(), "a symbolic link, not a directory")

			must.Eq(t, "host", mustRead(t, l.hostFile))
			must.Eq(t, []string{"file"}, names(t, l.host))
			must.Eq(t, []string{"file"}, names(t, l.dbSecrets))
		})
	}
}

func TestReadFile_Links(t *testing.T) {
	ci.Parallel(t)
	l := newAllocLayout(t)
	path := filepath.Join(l.secrets, "token")
	symlink(t, l.hostFile, path)
	_, err := ReadFile(l.base, path)
	must.ErrorIs(t, err, ErrWrongType)

	must.NoError(t, os.Remove(path))
	symlink(t, filepath.Join("..", "..", "db", "secrets", "file"), path)
	_, err = ReadFile(l.base, path)
	must.ErrorIs(t, err, ErrWrongType)

	must.NoError(t, os.Remove(path))
	_, err = ReadFile(l.base, path)
	must.ErrorIs(t, err, os.ErrNotExist)
	_, err = ReadFile(l.base, l.secrets)
	must.ErrorIs(t, err, ErrWrongType)
}

// OpenSingle is for a file whose contents go elsewhere: a hard link could bring
// one of the host here.
func TestDir_OpenSingle(t *testing.T) {
	ci.Parallel(t)
	l := newAllocLayout(t)
	d, err := OpenDir(l.base, l.secrets)
	must.NoError(t, err)
	defer d.Close()

	must.NoError(t, os.WriteFile(filepath.Join(l.secrets, "own"), []byte("own"), 0o600))
	f, err := d.OpenSingle("own")
	must.NoError(t, err)
	b, err := io.ReadAll(f)
	must.NoError(t, err)
	must.NoError(t, f.Close())
	must.Eq(t, "own", string(b))

	must.NoError(t, os.Link(l.hostFile, filepath.Join(l.secrets, "hard")))
	_, err = d.OpenSingle("hard")
	must.ErrorIs(t, err, ErrWrongType)
	must.StrContains(t, err.Error(), "hard link")

	// The task takes the hard link away after the open, so the file has one name
	// again: that of the host.
	host, err := os.Open(l.hostFile)
	must.NoError(t, err)
	defer host.Close()
	must.NoError(t, os.Remove(filepath.Join(l.secrets, "hard")))
	must.ErrorIs(t, d.checkSingleEntry(host, "hard"), os.ErrNotExist)
	must.NoError(t, os.WriteFile(filepath.Join(l.secrets, "hard"), nil, 0o600))
	must.ErrorIs(t, d.checkSingleEntry(host, "hard"), ErrWrongType)

	_, err = d.OpenSingle("missing")
	must.ErrorIs(t, err, os.ErrNotExist)
	_, err = d.OpenSingle("../secrets/own")
	must.Error(t, err)

	symlink(t, l.hostFile, filepath.Join(l.secrets, "link"))
	_, err = d.OpenSingle("link")
	must.ErrorIs(t, err, ErrWrongType)
}

func TestOpenAppend(t *testing.T) {
	ci.Parallel(t)
	l := newAllocLayout(t)
	path := filepath.Join(l.logs, "web.stdout.0")
	for range 2 {
		f, err := OpenAppend(l.base, path, 0o644)
		must.NoError(t, err)
		_, err = f.WriteString("line\n")
		must.NoError(t, err)
		must.NoError(t, f.Close())
	}
	must.Eq(t, "line\nline\n", mustRead(t, path))

	link := filepath.Join(l.logs, "web.stdout.1")
	symlink(t, l.hostFile, link)
	_, err := OpenAppend(l.base, link, 0o644)
	must.ErrorIs(t, err, ErrWrongType)

	hard := filepath.Join(l.logs, "web.stdout.2")
	must.NoError(t, os.Link(l.hostFile, hard))
	_, err = OpenAppend(l.base, hard, 0o644)
	must.ErrorIs(t, err, ErrWrongType)
	must.StrContains(t, err.Error(), "hard link")
	must.Eq(t, "host", mustRead(t, l.hostFile))
}

func TestMkdirAll(t *testing.T) {
	ci.Parallel(t)
	l := newAllocLayout(t)
	d, err := MkdirAll(l.base, filepath.Join(l.secrets, "a", "b"), 0o755)
	must.NoError(t, err)
	must.NoError(t, d.WriteFile("f", []byte("x"), 0o600, NoOwner))
	must.NoError(t, d.Close())
	must.Eq(t, "x", mustRead(t, filepath.Join(l.secrets, "a", "b", "f")))

	d, err = MkdirAll(l.base, l.base, 0o755)
	must.NoError(t, err)
	must.NoError(t, d.Close())
}

// The way to the base belongs to the operator, who may use links.
func TestBaseUnderLink(t *testing.T) {
	ci.Parallel(t)
	l := newAllocLayout(t)
	link := filepath.Join(t.TempDir(), "data")
	symlink(t, filepath.Dir(l.base), link)
	base := filepath.Join(link, "id")
	must.NoError(t, WriteFile(base, filepath.Join(base, "web", "secrets", "token"), []byte("x"), 0o600))
	must.Eq(t, "x", mustRead(t, filepath.Join(l.secrets, "token")))
}

func TestDir_KeepsDirectory(t *testing.T) {
	ci.Parallel(t)
	l := newAllocLayout(t)
	d, err := OpenDir(l.base, l.secrets)
	must.NoError(t, err)
	defer d.Close()
	moved := l.secrets + ".moved"
	if err := os.Rename(l.secrets, moved); err != nil {
		t.Skipf("an open directory can't be renamed here: %v", err)
	}
	symlink(t, l.host, l.secrets)
	must.NoError(t, d.WriteFile("file", []byte("x"), 0o600, NoOwner))
	must.Eq(t, "host", mustRead(t, l.hostFile))
	must.Eq(t, "x", mustRead(t, filepath.Join(moved, "file")))
}

func TestDir_RemoveAll(t *testing.T) {
	ci.Parallel(t)
	l := newAllocLayout(t)
	symlink(t, l.host, filepath.Join(l.secrets, "link"))
	must.NoError(t, os.MkdirAll(filepath.Join(l.secrets, "dir", "sub"), 0o755))
	symlink(t, l.host, filepath.Join(l.secrets, "dir", "sub", "link"))
	must.NoError(t, RemoveAll(l.base, filepath.Join(l.secrets, "link")))
	must.NoError(t, RemoveAll(l.base, filepath.Join(l.secrets, "dir")))
	must.NoError(t, RemoveAll(l.base, filepath.Join(l.secrets, "missing")))
	must.NoError(t, RemoveAll(l.base, filepath.Join(l.base, "web", "missing", "file")))
	must.Eq(t, []string{}, names(t, l.secrets))
	must.Eq(t, "host", mustRead(t, l.hostFile))
}

func TestOpenInside(t *testing.T) {
	ci.Parallel(t)
	l := newAllocLayout(t)
	web := filepath.Join(l.base, "web")
	must.NoError(t, os.MkdirAll(filepath.Join(web, "local", "v1"), 0o755))
	must.NoError(t, os.WriteFile(filepath.Join(web, "local", "v1", "f"), []byte("v1"), 0o600))
	symlink(t, "v1", filepath.Join(web, "local", "current"))
	symlink(t, l.hostFile, filepath.Join(web, "local", "host"))
	symlink(t, filepath.Join("..", "..", "db", "secrets"), filepath.Join(web, "local", "db"))

	f, err := OpenInside(web, filepath.Join(web, "local", "current", "f"))
	must.NoError(t, err)
	must.NoError(t, f.Close())
	for _, p := range []string{"local/host", "local/db/file", "local", "../db/secrets/file"} {
		_, err := OpenInside(web, filepath.Join(web, filepath.FromSlash(p)))
		must.Error(t, err, must.Sprintf("%s", p))
	}
}

func TestCheckAllocPath(t *testing.T) {
	ci.Parallel(t)
	l := newAllocLayout(t)
	local := filepath.Join(l.base, "web", "local")
	must.NoError(t, os.MkdirAll(filepath.Join(local, "v1"), 0o755))
	symlink(t, "v1", filepath.Join(local, "current"))
	symlink(t, l.logs, filepath.Join(local, "logs"))
	symlink(t, l.host, filepath.Join(local, "host"))
	symlink(t, l.dbSecrets, filepath.Join(local, "db"))
	symlink(t, filepath.Join(l.host, "none"), filepath.Join(local, "dangling"))

	for _, p := range []string{"", "v1", "current", "current/new/dir", "logs", "new"} {
		must.NoError(t, CheckAllocPath(l.base, filepath.Join(local, p)), must.Sprintf("%s", p))
	}
	for _, p := range []string{"host", "host/file", "host/new/dir", "db", "dangling", "dangling/x"} {
		must.Error(t, CheckAllocPath(l.base, filepath.Join(local, p)), must.Sprintf("%s", p))
	}
	must.NoError(t, CheckAllocPath(l.base, filepath.Join(local, "host", "file"), l.host))
	must.NoError(t, CheckAllocPath(l.base, l.dbSecrets))
	must.NoError(t, CheckAllocPath(l.base, l.base))
	must.NoError(t, CheckAllocPath(l.base, l.host))
}

func TestCheckMountSource(t *testing.T) {
	ci.Parallel(t)
	l := newAllocLayout(t)
	web := filepath.Join(l.base, "web")
	local := filepath.Join(web, "local")
	must.NoError(t, os.MkdirAll(filepath.Join(local, "v1"), 0o755))
	symlink(t, "v1", filepath.Join(local, "current"))
	symlink(t, l.logs, filepath.Join(local, "logs"))
	symlink(t, l.host, filepath.Join(local, "host"))
	symlink(t, "..", filepath.Join(local, "task"))
	symlink(t, l.base, filepath.Join(l.base, "alloc", "all"))

	for _, p := range []string{"local", "local/v1", "local/current/new", "local/logs", "new/dir", "secrets", "../alloc", "../alloc/new", "../db/secrets"} {
		must.NoError(t, CheckMountSource(l.base, filepath.Join(web, p)), must.Sprintf("%s", p))
	}
	for _, p := range []string{"", ".", "local/..", "..", "../", "../db", "../none", "local/task", "local/task/", "../alloc/all", "../alloc/all/web", "local/host"} {
		must.Error(t, CheckMountSource(l.base, filepath.Join(web, p)), must.Sprintf("%s", p))
	}
	must.NoError(t, CheckMountSource(l.base, l.host))
}

func TestAddModeInside(t *testing.T) {
	ci.Parallel(t)
	l := newAllocLayout(t)
	web := filepath.Join(l.base, "web")
	file := filepath.Join(web, "file")
	must.NoError(t, os.WriteFile(file, nil, 0o400))
	symlink(t, "file", filepath.Join(web, "link"))
	symlink(t, l.hostFile, filepath.Join(web, "host"))
	before, err := os.Stat(l.hostFile)
	must.NoError(t, err)

	must.NoError(t, AddModeInside(web, filepath.Join(web, "link"), 0o200))
	fi, err := os.Stat(file)
	must.NoError(t, err)
	must.Eq(t, 0o600, fi.Mode()&0o600)

	must.Error(t, AddModeInside(web, filepath.Join(web, "host"), 0o777))
	must.NoError(t, os.Link(l.hostFile, filepath.Join(web, "hard")))
	must.ErrorIs(t, AddModeInside(web, filepath.Join(web, "hard"), 0o777), ErrWrongType)
	after, err := os.Stat(l.hostFile)
	must.NoError(t, err)
	must.Eq(t, before.Mode(), after.Mode())
}

func TestAllocDirOf(t *testing.T) {
	ci.Parallel(t)
	l := newAllocLayout(t)
	must.Eq(t, l.base, AllocDirOf(l.logs))
	must.Eq(t, l.base, AllocDirOf(l.secrets))
}

func TestListen(t *testing.T) {
	ci.Parallel(t)
	l := newAllocLayout(t)
	d, err := OpenDir(l.base, l.secrets)
	must.NoError(t, err)
	symlink(t, l.hostFile, filepath.Join(l.secrets, "api.sock"))
	ln, err := d.Listen("api.sock")
	must.NoError(t, err)
	must.NoError(t, d.Close()) // the listener does not need it
	path := filepath.Join(l.secrets, "api.sock")
	must.Eq(t, path, ln.Addr().String())
	must.NoError(t, ln.Chmod(0o600))

	accepted := make(chan error, 1)
	go func() {
		c, err := ln.Accept()
		if err == nil {
			err = c.Close()
		}
		accepted <- err
	}()
	c, err := dial(path)
	must.NoError(t, err)
	must.NoError(t, <-accepted)
	must.NoError(t, c.Close())

	must.NoError(t, ln.Close())
	_, err = os.Lstat(path)
	must.True(t, errors.Is(err, os.ErrNotExist))
	must.Error(t, ln.Close())
	must.Eq(t, "host", mustRead(t, l.hostFile))
}
