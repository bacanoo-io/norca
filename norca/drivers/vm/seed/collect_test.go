// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package seed

import (
	"bytes"
	"fmt"
	"io"
	"io/fs"
	"net"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/bacanoo-io/norca/norca/ci"
	"github.com/shoenig/test/must"
)

// hostSecret is the content of a file of the host that no error and no seed
// disk may have.
const hostSecret = "root:hash"

// taskDir makes the directory of a task with these files, and a file of the host
// beside it.
func taskDir(t *testing.T, files map[string]string) (dir, hostFile string) {
	t.Helper()
	top := t.TempDir()
	dir, hostFile = filepath.Join(top, "vm"), filepath.Join(top, "shadow")
	must.NoError(t, os.WriteFile(hostFile, []byte(hostSecret), 0o600))
	for _, d := range []string{"local", "secrets", "tmp"} {
		must.NoError(t, os.MkdirAll(filepath.Join(dir, d), 0o755))
	}
	for name, data := range files {
		path := filepath.Join(dir, filepath.FromSlash(name))
		must.NoError(t, os.MkdirAll(filepath.Dir(path), 0o755))
		must.NoError(t, os.WriteFile(path, []byte(data), 0o644))
	}
	return dir, hostFile
}

func pathsOf(files []File) []string {
	paths := []string{}
	for _, f := range files {
		paths = append(paths, f.Path)
	}
	return paths
}

func TestCollect(t *testing.T) {
	ci.Parallel(t)
	dir, _ := taskDir(t, map[string]string{
		"local/b/c/run": "run", "local/a": "", "local/-x y": "dash", "secrets/token": "t0ken", "tmp/other": "no", "other": "no",
	})
	must.NoError(t, os.MkdirAll(filepath.Join(dir, "local", "spool", "in"), 0o755))
	must.NoError(t, os.Chmod(filepath.Join(dir, "secrets", "token"), 0o400))
	files, err := Collect(dir)
	must.NoError(t, err)
	must.Eq(t, []string{"local/-x y", "local/a", "local/b/c/run", "local/spool/in", "secrets/token"}, pathsOf(files))
	must.Eq(t, "dash", string(files[0].Data))
	must.Eq(t, "run", string(files[2].Data))
	must.True(t, files[3].Mode.IsDir()) // an empty directory is not lost
	must.Eq(t, "t0ken", string(files[4].Data))
	must.True(t, files[4].Mode.IsRegular())
	if runtime.GOOS != "windows" {
		must.Eq(t, 0o644, files[0].Mode)
		must.Eq(t, 0o400, files[4].Mode)
	}

	c := content()
	c.Files = files
	names, _, _ := tarOf(t, write(t, c))
	must.SliceContains(t, names, "local/spool/in/")
}

func TestCollect_MissingDirectories(t *testing.T) {
	ci.Parallel(t)
	files, err := Collect(t.TempDir())
	must.NoError(t, err)
	must.SliceEmpty(t, files)

	_, err = Collect(filepath.Join(t.TempDir(), "gone"))
	must.ErrorIs(t, err, fs.ErrNotExist)
	must.StrNotContains(t, err.Error(), "gone") // the path of the host
}

func TestCollect_RefusesLinks(t *testing.T) {
	ci.Parallel(t)
	symlink := func(t *testing.T, target, name string) error {
		if err := os.Symlink(target, name); err != nil {
			t.Skipf("no symbolic links here: %v", err)
		}
		return nil
	}
	for _, c := range []struct {
		name, at, want string
		put            func(t *testing.T, hostFile, path string) error
	}{
		{"link to a file outside", "local/conf/shadow", "a symbolic link", func(t *testing.T, host, path string) error { return symlink(t, host, path) }},
		{"link to a file of the task", "secrets/link", "a symbolic link", func(t *testing.T, _, path string) error { return symlink(t, "token", path) }},
		{"link to nothing", "local/link", "a symbolic link", func(t *testing.T, _, path string) error { return symlink(t, "nothing", path) }},
		{"link to a directory in the path", "local/conf/dir", "a symbolic link", func(t *testing.T, host, path string) error { return symlink(t, filepath.Dir(host), path) }},
		{"link instead of local", "local", "a symbolic link", func(t *testing.T, host, path string) error {
			if err := os.RemoveAll(path); err != nil {
				return err
			}
			return symlink(t, filepath.Dir(host), path)
		}},
		{"file instead of secrets", "secrets", "not a directory", func(t *testing.T, _, path string) error {
			if err := os.RemoveAll(path); err != nil {
				return err
			}
			return os.WriteFile(path, nil, 0o600)
		}},
		{"hard link to a file outside", "local/conf/hard", "more than one name", func(t *testing.T, host, path string) error { return os.Link(host, path) }},
		{"socket", "secrets/s", "a socket", func(t *testing.T, _, path string) error {
			l, err := net.Listen("unix", path)
			if err == nil {
				t.Cleanup(func() { _ = l.Close() })
			}
			return err
		}},
	} {
		t.Run(c.name, func(t *testing.T) {
			dir, host := taskDir(t, map[string]string{"local/conf/a": "a", "secrets/token": "t0ken"})
			must.NoError(t, c.put(t, host, filepath.Join(dir, filepath.FromSlash(c.at))))
			files, err := Collect(dir)
			must.Error(t, err)
			must.SliceEmpty(t, files)
			t.Log(err)
			must.StrContains(t, err.Error(), fmt.Sprintf("%q", c.at))
			must.StrNotContains(t, err.Error(), hostSecret)
			must.StrNotContains(t, err.Error(), "t0ken")
			must.StrNotContains(t, err.Error(), filepath.Base(filepath.Dir(dir))) // no path of the host
			must.StrContains(t, err.Error(), c.want)
		})
	}
}

// The client itself puts its socket into the directory of the secrets, so the
// driver names it.
func TestCollect_Skip(t *testing.T) {
	ci.Parallel(t)
	dir, host := taskDir(t, map[string]string{"local/a": "a", "local/b/c": "c", "local/bb": "bb", "secrets/token": "t"})
	must.NoError(t, os.Link(host, filepath.Join(dir, "secrets", "api.sock")))
	must.NoError(t, os.Link(host, filepath.Join(dir, "local", "b", "hard")))
	files, err := Collect(dir, "secrets/api.sock", "local/b", "local/nothing")
	must.NoError(t, err)
	must.Eq(t, []string{"local/a", "local/bb", "secrets/token"}, pathsOf(files))

	files, err = Collect(dir, "./secrets/", "local//b/")
	must.NoError(t, err)
	must.Eq(t, []string{"local/a", "local/bb"}, pathsOf(files))
}

func TestCollect_Limit(t *testing.T) {
	ci.Parallel(t)
	dir, host := taskDir(t, map[string]string{"local/a": "a"})
	must.NoError(t, os.WriteFile(filepath.Join(dir, "local", "b"), make([]byte, MaxFiles-2), 0o600))
	must.NoError(t, os.WriteFile(filepath.Join(dir, "secrets", "c"), []byte("c"), 0o600))
	files, err := Collect(dir)
	must.NoError(t, err)
	must.Len(t, 3, files)

	// One more byte is refused before the rest is read: the next file would be
	// another error.
	must.NoError(t, os.WriteFile(filepath.Join(dir, "secrets", "c"), []byte("cc"), 0o600))
	must.NoError(t, os.Link(host, filepath.Join(dir, "secrets", "d")))
	_, err = Collect(dir)
	must.ErrorContains(t, err, `"secrets/c"`)
	must.ErrorContains(t, err, "16 MiB")
}

func TestCollect_LimitOfEntries(t *testing.T) {
	ci.Parallel(t)
	dir, _ := taskDir(t, nil)
	c := collector{entries: 3}
	for i := range 3 {
		must.NoError(t, os.Mkdir(filepath.Join(dir, "local", fmt.Sprint(i)), 0o755))
	}
	must.NoError(t, c.collect(dir))
	must.Len(t, 3, c.files)

	must.NoError(t, os.WriteFile(filepath.Join(dir, "secrets", "one-more"), nil, 0o600))
	c = collector{entries: 3}
	must.ErrorContains(t, c.collect(dir), "too many files")
}

func TestCollect_LongPath(t *testing.T) {
	ci.Parallel(t)
	dir, _ := taskDir(t, nil)
	root, err := os.OpenRoot(filepath.Join(dir, "local"))
	must.NoError(t, err)
	defer root.Close()
	name := strings.Repeat("d", 200)
	path := name
	for range 6 {
		must.NoError(t, root.Mkdir(path, 0o755))
		path += "/" + name
	}
	_, err = Collect(dir)
	must.ErrorContains(t, err, "longer than 1024 bytes")
	must.ErrorContains(t, err, `"local/ddd`)
}

// A file that grows while it is read gives no more than what is left, and one
// that shrinks gives what it has.
func TestReadUpTo(t *testing.T) {
	ci.Parallel(t)
	endless := func() io.Reader { return io.LimitReader(zeros{}, 1<<30) }
	_, err := readUpTo(endless(), 5, 100)
	must.ErrorIs(t, err, errTooMuch)
	data, err := readUpTo(io.LimitReader(endless(), 100), 5, 100)
	must.NoError(t, err)
	must.Len(t, 100, data)
	data, err = readUpTo(bytes.NewReader([]byte("abc")), 50, 100)
	must.NoError(t, err)
	must.Eq(t, "abc", string(data))
	_, err = readUpTo(untouched{t}, 101, 100)
	must.ErrorIs(t, err, errTooMuch)
}

type zeros struct{}

func (zeros) Read(p []byte) (int, error) { clear(p); return len(p), nil }

type untouched struct{ t *testing.T }

func (u untouched) Read([]byte) (int, error) { u.t.Fatal("read"); return 0, io.EOF }
