// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

//go:build unix

package taskfs

import (
	"errors"
	"io"
	"net"
	"os"
	"path/filepath"
	"runtime"
	"syscall"
	"testing"
	"time"

	"github.com/bacanoo-io/norca/norca/ci"
	"github.com/shoenig/test/must"
	"golang.org/x/sys/unix"
)

func dial(path string) (net.Conn, error) { return net.Dial("unix", path) }

// within fails the test when f does not return in time.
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

// A fifo that takes the place of a file or of a directory blocks nothing.
func TestFifoInPlaceOfFile(t *testing.T) {
	ci.Parallel(t)
	l := newAllocLayout(t)
	path := filepath.Join(l.secrets, "token")
	must.NoError(t, unix.Mkfifo(path, 0o666))
	within(t, func() {
		_, err := ReadFile(l.base, path)
		must.ErrorIs(t, err, ErrWrongType)
		_, err = OpenAppend(l.base, path, 0o600)
		must.ErrorIs(t, err, ErrWrongType)
		_, err = OpenInside(filepath.Join(l.base, "web"), path)
		must.ErrorIs(t, err, ErrWrongType)
		_, err = OpenDir(l.base, path)
		must.ErrorIs(t, err, ErrWrongType)
		must.NoError(t, WriteFile(l.base, path, []byte("x"), 0o600))
	})
	must.Eq(t, "x", mustRead(t, path))
}

func TestFifo(t *testing.T) {
	ci.Parallel(t)
	l := newAllocLayout(t)
	d, err := OpenDir(l.base, l.logs)
	must.NoError(t, err)
	defer d.Close()

	must.NoError(t, d.Mkfifo("web", 0o600))
	must.ErrorIs(t, d.Mkfifo("web", 0o600), os.ErrExist)
	got := make(chan string, 1)
	go func() {
		r, err := d.OpenFifo("web", os.O_RDONLY)
		if err != nil {
			got <- err.Error()
			return
		}
		b, _ := io.ReadAll(r)
		_ = r.Close()
		got <- string(b)
	}()
	within(t, func() {
		w, err := d.OpenFifo("web", os.O_WRONLY)
		must.NoError(t, err)
		_, err = w.WriteString("line")
		must.NoError(t, err)
		must.NoError(t, w.Close())
	})
	must.Eq(t, "line", <-got)

	symlink(t, "web", filepath.Join(l.logs, "link"))
	symlink(t, l.hostFile, filepath.Join(l.logs, "host"))
	must.NoError(t, os.WriteFile(filepath.Join(l.logs, "file"), nil, 0o600))
	within(t, func() {
		for _, name := range []string{"link", "host", "file"} {
			for _, flag := range []int{os.O_RDONLY, os.O_WRONLY} {
				_, err := d.OpenFifo(name, flag)
				must.ErrorIs(t, err, ErrWrongType, must.Sprintf("%s", name))
			}
			must.ErrorIs(t, d.ChownFifo(name, os.Getuid(), -1), ErrWrongType)
		}
	})
	must.NoError(t, d.ChownFifo("web", os.Getuid(), -1))
}

// Close ends a read that waits, as logmon needs it.
func TestFifo_CloseEndsRead(t *testing.T) {
	ci.Parallel(t)
	l := newAllocLayout(t)
	d, err := OpenDir(l.base, l.logs)
	must.NoError(t, err)
	defer d.Close()
	must.NoError(t, d.Mkfifo("web", 0o600))
	keep, err := os.OpenFile(filepath.Join(l.logs, "web"), os.O_RDWR, 0)
	must.NoError(t, err)
	defer keep.Close()
	r, err := d.OpenFifo("web", os.O_RDONLY)
	must.NoError(t, err)
	go func() {
		time.Sleep(50 * time.Millisecond)
		_ = r.Close()
	}()
	within(t, func() {
		_, err := r.Read(make([]byte, 1))
		must.ErrorIs(t, err, os.ErrClosed)
	})
}

func TestWriteFile_ModeAndOwner(t *testing.T) {
	ci.Parallel(t)
	l := newAllocLayout(t)
	d, err := OpenDir(l.base, l.secrets)
	must.NoError(t, err)
	defer d.Close()
	must.NoError(t, d.WriteFile("plain", nil, 0o600, NoOwner))
	fi, err := os.Lstat(filepath.Join(l.secrets, "plain"))
	must.NoError(t, err)
	must.Eq(t, 0o600, fi.Mode())
	must.Eq(t, uint32(os.Geteuid()), fi.Sys().(*syscall.Stat_t).Uid)

	err = d.WriteFile("owned", []byte("x"), 0o600, 54321)
	if os.Geteuid() != 0 {
		must.ErrorIs(t, err, os.ErrPermission)
		must.Eq(t, []string{"plain"}, names(t, l.secrets)) // no file stays
		return
	}
	must.NoError(t, err)
	fi, err = os.Lstat(filepath.Join(l.secrets, "owned"))
	must.NoError(t, err)
	must.Eq(t, uint32(54321), fi.Sys().(*syscall.Stat_t).Uid)
}

func TestWriteFile_NoTemporaryFileAfterError(t *testing.T) {
	ci.Parallel(t)
	l := newAllocLayout(t)
	must.NoError(t, os.MkdirAll(filepath.Join(l.secrets, "token", "sub"), 0o755))
	must.Error(t, WriteFile(l.base, filepath.Join(l.secrets, "token"), []byte("x"), 0o600))
	must.Eq(t, []string{"token"}, names(t, l.secrets))
}

// A task exchanges the names all the time. No round may reach the host file.
func TestExchangedMeanwhile(t *testing.T) {
	ci.Parallel(t)
	l := newAllocLayout(t)
	fifo := filepath.Join(l.host, "fifo")
	must.NoError(t, unix.Mkfifo(fifo, 0o600))
	must.NoError(t, os.Chmod(l.host, 0o700))
	stop := make(chan struct{})
	stopped := make(chan struct{})
	token := filepath.Join(l.secrets, "file")
	real := l.secrets + ".real"
	go func() {
		defer close(stopped)
		for {
			select {
			case <-stop:
				return
			default:
			}
			// the directory
			_ = os.Rename(l.secrets, real)
			_ = os.Symlink(l.host, l.secrets)
			_ = os.Remove(l.secrets)
			_ = os.Rename(real, l.secrets)
			// the file
			_ = os.Remove(token)
			_ = os.Symlink(l.hostFile, token)
			_ = os.Remove(token)
			_ = unix.Mkfifo(token, 0o600)
			_ = os.Remove(token)
			_ = os.WriteFile(token, []byte("task"), 0o600)
		}
	}()
	end := time.Now().Add(2 * time.Second)
	wrote, read := 0, 0
	for time.Now().Before(end) {
		if WriteFile(l.base, token, []byte("client"), 0o600) == nil {
			wrote++
		}
		if b, err := ReadFile(l.base, token); err == nil {
			read++
			must.NotEq(t, "host", string(b))
		}
		if f, err := OpenAppend(l.base, token, 0o600); err == nil {
			_, _ = f.WriteString("client")
			_ = f.Close()
		}
		if d, err := MkdirAll(l.base, l.secrets, 0o755); err == nil {
			_ = d.Chmod(0o777)
			if runtime.GOOS == "linux" { // others bind by path
				if ln, err := d.Listen("sock"); err == nil {
					_ = ln.Chmod(0o777)
					_ = ln.Close()
				}
			}
			_ = d.Close()
		}
	}
	close(stop)
	<-stopped
	t.Logf("%d writes, %d reads", wrote, read)
	must.Positive(t, wrote)
	must.Positive(t, read)
	must.Eq(t, "host", mustRead(t, l.hostFile))
	must.Eq(t, []string{"fifo", "file"}, names(t, l.host))
	for path, mode := range map[string]os.FileMode{l.host: 0o700, l.hostFile: 0o600} {
		fi, err := os.Stat(path)
		must.NoError(t, err)
		must.Eq(t, mode, fi.Mode().Perm())
	}
}

// MkdirAllInside follows a link that stays in the directory, and no other.
func TestMkdirAllInside(t *testing.T) {
	ci.Parallel(t)
	top := t.TempDir()
	host := filepath.Join(top, "host")
	must.NoError(t, os.Mkdir(host, 0o755))
	dir := filepath.Join(top, "id", "web")
	must.NoError(t, os.MkdirAll(filepath.Join(dir, "releases", "1"), 0o755))
	must.NoError(t, os.Symlink("releases/1", filepath.Join(dir, "current")))
	must.NoError(t, os.Symlink(host, filepath.Join(dir, "abs")))
	must.NoError(t, os.Symlink("../../host", filepath.Join(dir, "up")))

	write := func(path string) error {
		d, err := MkdirAllInside(dir, path, 0o755)
		if err != nil {
			return err
		}
		defer d.Close()
		return d.WriteFile("f", []byte("x"), 0o600, NoOwner)
	}
	for _, name := range []string{"", "a", "a/b/c", "current", "current/sub"} {
		must.NoError(t, write(filepath.Join(dir, name)), must.Sprint(name))
		b, err := os.ReadFile(filepath.Join(dir, name, "f"))
		must.NoError(t, err)
		must.Eq(t, "x", string(b))
	}
	must.FileExists(t, filepath.Join(dir, "releases", "1", "sub", "f"))
	for _, name := range []string{"abs", "abs/sub", "up", "up/sub", "..", "../db"} {
		must.Error(t, write(filepath.Join(dir, name)), must.Sprint(name))
	}
	entries, err := os.ReadDir(host)
	must.NoError(t, err)
	must.Len(t, 0, entries)
}

// ReplaceFile writes a new file whose mode and owner the caller sets, whatever
// had the name.
func TestDir_ReplaceFile(t *testing.T) {
	ci.Parallel(t)
	top := t.TempDir()
	host := filepath.Join(top, "host")
	must.NoError(t, os.WriteFile(host, []byte("host"), 0o600))
	path := filepath.Join(top, "id", "web", "f")
	must.NoError(t, os.MkdirAll(filepath.Dir(path), 0o755))
	must.NoError(t, os.Symlink(host, path))
	d, err := OpenDir(filepath.Join(top, "id"), filepath.Dir(path))
	must.NoError(t, err)
	defer d.Close()

	must.NoError(t, d.ReplaceFile("f", []byte("new"), func(f *os.File) error {
		fi, err := f.Stat()
		must.NoError(t, err)
		must.Eq(t, 0o600, fi.Mode())
		return f.Chmod(0o666)
	}))
	fi, err := os.Lstat(path)
	must.NoError(t, err)
	must.Eq(t, 0o666, fi.Mode())
	uid, gid := Owner(fi)
	must.Eq(t, os.Getuid(), uid)
	must.Eq(t, os.Getgid(), gid)

	refused := errors.New("refused")
	must.ErrorIs(t, d.ReplaceFile("f", []byte("newer"), func(*os.File) error { return refused }), refused)
	b, err := os.ReadFile(path)
	must.NoError(t, err)
	must.Eq(t, "new", string(b))
	b, err = os.ReadFile(host)
	must.NoError(t, err)
	must.Eq(t, "host", string(b))
	entries, err := os.ReadDir(filepath.Dir(path))
	must.NoError(t, err)
	must.Len(t, 1, entries)
}
