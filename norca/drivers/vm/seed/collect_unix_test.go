// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

//go:build unix

package seed

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/bacanoo-io/norca/norca/ci"
	"github.com/shoenig/test/must"
	"golang.org/x/sys/unix"
)

// A pipe would block the client, and a device can do anything when it is
// opened.
func TestCollect_RefusesPipesAndDevices(t *testing.T) {
	ci.Parallel(t)
	for want, mode := range map[string]uint32{"a pipe": unix.S_IFIFO, "a device": unix.S_IFCHR} {
		t.Run(want, func(t *testing.T) {
			dir, _ := taskDir(t, nil)
			err := unix.Mknod(filepath.Join(dir, "local", "node"), mode|0o600, int(unix.Mkdev(1, 5)))
			if errors.Is(err, unix.EPERM) {
				t.Skip("only root makes a device")
			}
			must.NoError(t, err)
			_, err = Collect(dir)
			must.ErrorContains(t, err, `"local/node"`)
			must.ErrorContains(t, err, want)
		})
	}
}

func TestCollect_HugeFile(t *testing.T) {
	ci.Parallel(t)
	dir, _ := taskDir(t, nil)
	f, err := os.Create(filepath.Join(dir, "local", "huge"))
	must.NoError(t, err)
	defer f.Close()
	if err := f.Truncate(1 << 40); err != nil {
		t.Skipf("no file with holes here: %v", err)
	}
	_, err = Collect(dir)
	must.ErrorContains(t, err, "16 MiB")
}

// A task exchanges the names all the time. No round may read the file of the
// host.
func TestCollect_ExchangedMeanwhile(t *testing.T) {
	ci.Parallel(t)
	dir, host := taskDir(t, map[string]string{"local/d/file": "task"})
	d, file := filepath.Join(dir, "local", "d"), filepath.Join(dir, "local", "d", "file")
	hostDir := filepath.Join(filepath.Dir(host), "host")
	must.NoError(t, os.Mkdir(hostDir, 0o700))
	must.NoError(t, os.WriteFile(filepath.Join(hostDir, "file"), []byte(hostSecret), 0o600))
	stop, stopped := make(chan struct{}), make(chan struct{})
	defer func() { close(stop); <-stopped }()
	go func() {
		defer close(stopped)
		for round := 0; ; round++ {
			select {
			case <-stop:
				return
			default:
			}
			_ = os.Rename(d, d+".real")
			_ = os.Symlink(hostDir, d)
			_ = os.Remove(d)
			_ = os.Rename(d+".real", d)
			_ = os.Remove(file)
			_ = os.Symlink(host, file)
			_ = os.Remove(file)
			_ = unix.Mkfifo(file, 0o600)
			_ = os.Remove(file)
			_ = os.Link(host, file)
			_ = os.Remove(file)
			_ = os.WriteFile(file, []byte("task"), 0o600)
			if round%8 == 0 {
				time.Sleep(30 * time.Millisecond) // so that some rounds find a file that stays
			}
		}
	}()
	read := 0
	for end := time.Now().Add(time.Second); time.Now().Before(end); {
		files, err := Collect(dir)
		if err != nil {
			must.StrNotContains(t, err.Error(), hostSecret)
			continue
		}
		for _, f := range files {
			read++
			must.False(t, strings.Contains(string(f.Data), hostSecret))
		}
	}
	t.Logf("%d files read", read)
	must.Eq(t, []string{"file"}, dirNames(t, hostDir))
}

func dirNames(t *testing.T, dir string) []string {
	t.Helper()
	entries, err := os.ReadDir(dir)
	must.NoError(t, err)
	names := []string{}
	for _, e := range entries {
		names = append(names, e.Name())
	}
	return names
}
