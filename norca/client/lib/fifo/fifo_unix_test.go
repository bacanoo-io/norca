// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

//go:build unix

package fifo

import (
	"io"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/bacanoo-io/norca/norca/ci"
	"github.com/shoenig/test/must"
	"github.com/shoenig/test/wait"
	"golang.org/x/sys/unix"
)

// The task can write the directory of the fifo. Reader and writer open nothing
// but a fifo that is at its place in the allocation, and do not wait for
// anything else.
func TestOpen_OnlyTheFifo(t *testing.T) {
	ci.Parallel(t)
	const host = "host content"
	for _, tc := range []struct {
		name  string
		place func(t *testing.T, hostDir, logs, path string)
	}{
		{"link to a host file", func(t *testing.T, hostDir, _, path string) {
			must.NoError(t, os.Symlink(filepath.Join(hostDir, "web"), path))
		}},
		{"link to a fifo", func(t *testing.T, _, logs, path string) {
			must.NoError(t, unix.Mkfifo(filepath.Join(logs, "db"), 0o600))
			must.NoError(t, os.Symlink("db", path))
		}},
		{"link in place of the log directory", func(t *testing.T, hostDir, logs, _ string) {
			must.NoError(t, os.Remove(logs))
			must.NoError(t, os.Symlink(hostDir, logs))
		}},
		{"link in place of the shared directory", func(t *testing.T, hostDir, logs, _ string) {
			must.NoError(t, os.RemoveAll(filepath.Dir(logs)))
			must.NoError(t, os.Symlink(filepath.Dir(hostDir), filepath.Dir(logs)))
		}},
		{"regular file", func(t *testing.T, _, _, path string) {
			must.NoError(t, os.WriteFile(path, []byte(host), 0o600))
		}},
		{"hard link", func(t *testing.T, hostDir, _, path string) {
			must.NoError(t, os.Link(filepath.Join(hostDir, "web"), path))
		}},
		{"directory", func(t *testing.T, _, _, path string) { must.NoError(t, os.Mkdir(path, 0o755)) }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			top := t.TempDir()
			hostDir, logs := filepath.Join(top, "host", "logs"), filepath.Join(top, "id", "alloc", "logs")
			must.NoError(t, os.MkdirAll(hostDir, 0o755))
			must.NoError(t, os.MkdirAll(logs, 0o755))
			hostFile, path := filepath.Join(hostDir, "web"), filepath.Join(logs, "web")
			must.NoError(t, os.WriteFile(hostFile, []byte(host), 0o600))
			tc.place(t, hostDir, logs, path)

			done := make(chan struct{})
			go func() {
				defer close(done)
				if r, err := OpenReader(path); err == nil {
					t.Error("the reader opened it")
					_ = r.Close()
				}
				if w, err := OpenWriter(path); err == nil {
					t.Error("the writer opened it")
					_, _ = w.Write([]byte("TASK"))
					_ = w.Close()
				}
				if err := ReleaseReader(path); err == nil {
					t.Error("ReleaseReader opened it")
				}
			}()
			select {
			case <-done:
			case <-time.After(5 * time.Second):
				t.Fatal("the open waits")
			}
			b, err := os.ReadFile(hostFile)
			must.NoError(t, err)
			must.Eq(t, host, string(b))
		})
	}
}

// With disabled logs a driver gets the null device in place of the fifo.
func TestOpenWriter_DevNull(t *testing.T) {
	ci.Parallel(t)
	w, err := OpenWriter(os.DevNull)
	must.NoError(t, err)
	_, err = w.Write([]byte("x"))
	must.NoError(t, err)
	must.NoError(t, w.Close())
}

// TryOpenWriter waits for no reader, and Close ends a write that nobody takes.
func TestTryOpenWriter(t *testing.T) {
	path := filepath.Join(t.TempDir(), "alloc", "logs", "web")
	must.NoError(t, os.MkdirAll(filepath.Dir(path), 0o700))
	_, err := TryOpenWriter(path)
	must.ErrorIs(t, err, os.ErrNotExist)
	openReader, err := CreateAndRead(path)
	must.NoError(t, err)
	_, err = TryOpenWriter(path)
	must.ErrorIs(t, err, unix.ENXIO)

	readers := make(chan io.ReadCloser, 1)
	go func() {
		reader, err := openReader()
		if err != nil {
			t.Error(err)
		}
		readers <- reader
	}()
	var writer io.WriteCloser
	must.Wait(t, wait.InitialSuccess(wait.ErrorFunc(func() (err error) {
		writer, err = TryOpenWriter(path)
		return err
	}), wait.Timeout(10*time.Second), wait.Gap(time.Millisecond)))
	reader := <-readers
	defer reader.Close()
	_, err = io.WriteString(writer, "text")
	must.NoError(t, err)
	got := make([]byte, 4)
	_, err = io.ReadFull(reader, got)
	must.NoError(t, err)
	must.Eq(t, "text", string(got))

	stuck := make(chan error, 1)
	go func() {
		_, err := writer.Write(make([]byte, 1024*1024)) // more than a fifo holds
		stuck <- err
	}()
	time.Sleep(50 * time.Millisecond)
	must.NoError(t, writer.Close())
	select {
	case err := <-stuck:
		must.ErrorIs(t, err, os.ErrClosed)
	case <-time.After(10 * time.Second):
		t.Fatal("the write does not end")
	}

	writer, err = TryOpenWriter(os.DevNull)
	must.NoError(t, err)
	must.NoError(t, writer.Close())
}
