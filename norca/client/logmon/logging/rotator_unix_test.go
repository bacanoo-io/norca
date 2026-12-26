// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

//go:build unix

package logging

import (
	"bytes"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/bacanoo-io/norca/norca/ci"
	"github.com/bacanoo-io/norca/norca/helper/testlog"
	"github.com/shoenig/test/must"
	"github.com/shoenig/test/wait"
	"golang.org/x/sys/unix"
)

// linkDirs returns a host directory with a file, and the log directory of an
// allocation.
func linkDirs(t *testing.T) (host, logs string) {
	t.Helper()
	top := t.TempDir()
	host, logs = filepath.Join(top, "host"), filepath.Join(top, "id", "alloc", "logs")
	must.NoError(t, os.MkdirAll(host, 0o755))
	must.NoError(t, os.MkdirAll(logs, 0o755))
	must.NoError(t, os.WriteFile(filepath.Join(host, "file"), []byte("host content"), 0o600))
	return host, logs
}

func assertHostUnchanged(t *testing.T, host string) {
	t.Helper()
	entries, err := os.ReadDir(host)
	must.NoError(t, err)
	must.Len(t, 1, entries)
	b, err := os.ReadFile(filepath.Join(host, "file"))
	must.NoError(t, err)
	must.Eq(t, "host content", string(b))
}

// What a task put at the name of a log file is not written to. The rotator
// replaces it with a file of its own, so the names of the files stay as they
// are.
func TestFileRotator_PlantedFile(t *testing.T) {
	ci.Parallel(t)
	for _, tc := range []struct {
		name  string
		place func(host, path string) error
	}{
		{"link to a host file", func(host, path string) error { return os.Symlink(filepath.Join(host, "file"), path) }},
		{"link to a new host file", func(host, path string) error { return os.Symlink(filepath.Join(host, "new"), path) }},
		{"hard link", func(host, path string) error { return os.Link(filepath.Join(host, "file"), path) }},
		{"fifo", func(_, path string) error { return unix.Mkfifo(path, 0o600) }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			host, logs := linkDirs(t)
			// at the file that the rotator starts with, and at the next one
			must.NoError(t, tc.place(host, filepath.Join(logs, "web.stdout.0")))
			fr, err := NewFileRotator(logs, "web.stdout", 10, 20, testlog.HCLogger(t))
			must.NoError(t, err)
			defer fr.Close()
			must.NoError(t, tc.place(host, filepath.Join(logs, "web.stdout.1")))

			written := make(chan error, 1)
			go func() {
				_, err := fr.Write(bytes.Repeat([]byte("x"), 25))
				written <- err
			}()
			select {
			case err := <-written:
				must.NoError(t, err)
			case <-time.After(10 * time.Second):
				t.Fatal("the write waits")
			}
			must.NoError(t, fr.Close())

			assertHostUnchanged(t, host)
			for name, size := range map[string]int64{"web.stdout.0": 20, "web.stdout.1": 5} {
				fi, err := os.Lstat(filepath.Join(logs, name))
				must.NoError(t, err)
				must.True(t, fi.Mode().IsRegular(), must.Sprint(name))
				must.Eq(t, size, fi.Size(), must.Sprint(name))
			}
		})
	}
}

// A directory at the name of a log file is passed over, also at the start.
func TestFileRotator_PlantedDirectory(t *testing.T) {
	ci.Parallel(t)
	_, logs := linkDirs(t)
	must.NoError(t, os.MkdirAll(filepath.Join(logs, "web.stdout.0", "d"), 0o755))
	fr, err := NewFileRotator(logs, "web.stdout", 10, 10, testlog.HCLogger(t))
	must.NoError(t, err)
	_, err = fr.Write([]byte("x"))
	must.NoError(t, err)
	must.NoError(t, fr.Close())
	b, err := os.ReadFile(filepath.Join(logs, "web.stdout.1"))
	must.NoError(t, err)
	must.Eq(t, "x", string(b))
}

// The rotator neither writes nor removes files in a directory that a link in
// place of the log directory leads to.
func TestFileRotator_LinkedLogDir(t *testing.T) {
	ci.Parallel(t)
	host, logs := linkDirs(t)
	fr, err := NewFileRotator(logs, "web.stdout", 1, 10, testlog.HCLogger(t))
	must.NoError(t, err)
	defer fr.Close()

	must.NoError(t, os.Rename(logs, logs+".moved"))
	must.NoError(t, os.Symlink(host, logs))
	_, err = fr.Write(bytes.Repeat([]byte("x"), 15))
	must.Error(t, err)
	assertHostUnchanged(t, host)

	_, err = NewFileRotator(logs, "web.stdout", 1, 10, testlog.HCLogger(t))
	must.Error(t, err)
	assertHostUnchanged(t, host)

	// files there with the names of log files
	for _, name := range []string{"web.stdout.0", "web.stdout.1", "web.stdout.2"} {
		must.NoError(t, os.WriteFile(filepath.Join(host, name), nil, 0o600))
	}
	fr.SetLimits(1, 10)
	must.Wait(t, wait.ContinualSuccess(wait.BoolFunc(func() bool {
		entries, err := os.ReadDir(host)
		return err == nil && len(entries) == 4
	}), wait.Timeout(300*time.Millisecond), wait.Gap(20*time.Millisecond)))
}
