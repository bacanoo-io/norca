// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

//go:build unix

package logmon

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/bacanoo-io/norca/norca/ci"
	"github.com/bacanoo-io/norca/norca/client/lib/fifo"
	"github.com/bacanoo-io/norca/norca/helper/testlog"
	"github.com/shoenig/test/must"
	"github.com/shoenig/test/wait"
	"golang.org/x/sys/unix"
)

// The task puts something else at the name of its fifo and is restarted. Logmon
// makes the fifo again: it reads nothing else, the output of the next run is
// collected, and the file behind a link stays as it is.
func TestLogmon_Start_restart_replacedFifo(t *testing.T) {
	ci.Parallel(t)
	for _, tc := range []struct {
		name  string
		place func(t *testing.T, host, path string)
	}{
		{"link to a host file", func(t *testing.T, host, path string) { must.NoError(t, os.Symlink(host, path)) }},
		{"link to nothing", func(t *testing.T, host, path string) { must.NoError(t, os.Symlink(host+".new", path)) }},
		{"hard link", func(t *testing.T, host, path string) { must.NoError(t, os.Link(host, path)) }},
		{"regular file", func(t *testing.T, _, path string) {
			must.NoError(t, os.WriteFile(path, []byte("planted"), 0o600))
		}},
		{"directory", func(t *testing.T, _, path string) { must.NoError(t, os.MkdirAll(filepath.Join(path, "d"), 0o755)) }},
		{"missing", func(*testing.T, string, string) {}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			top := t.TempDir()
			hostDir, dir := filepath.Join(top, "host"), filepath.Join(top, "id", "alloc", "logs")
			must.NoError(t, os.MkdirAll(hostDir, 0o755))
			must.NoError(t, os.MkdirAll(dir, 0o755))
			host := filepath.Join(hostDir, "file")
			must.NoError(t, os.WriteFile(host, []byte("host content"), 0o600))
			cfg := &LogConfig{
				LogDir: dir, StdoutLogFile: "web.stdout", StderrLogFile: "web.stderr",
				StdoutFifo: filepath.Join(dir, ".web.stdout.fifo"), StderrFifo: filepath.Join(dir, ".web.stderr.fifo"),
				MaxFiles: 2, MaxFileSizeMB: 1,
			}
			lm := NewLogMon(testlog.HCLogger(t))
			must.NoError(t, lm.Start(cfg))
			defer lm.Stop()

			// one run of the task
			run := func(line string) {
				stdout, err := fifo.OpenWriter(cfg.StdoutFifo)
				must.NoError(t, err)
				stderr, err := fifo.OpenWriter(cfg.StderrFifo)
				must.NoError(t, err)
				_, err = stdout.Write([]byte(line))
				must.NoError(t, err)
				must.NoError(t, stdout.Close())
				must.NoError(t, stderr.Close())
				must.Wait(t, wait.InitialSuccess(
					wait.BoolFunc(func() bool { return !lm.(*logmonImpl).tl.IsRunning() }),
					wait.Timeout(10*time.Second), wait.Gap(10*time.Millisecond)))
			}
			run("one\n")
			must.NoError(t, os.Remove(cfg.StdoutFifo))
			tc.place(t, host, cfg.StdoutFifo)

			must.NoError(t, lm.Start(cfg)) // as the hook does for a restart
			run("two\n")
			must.NoError(t, lm.Stop())

			b, err := os.ReadFile(filepath.Join(dir, "web.stdout.0"))
			must.NoError(t, err)
			must.Eq(t, "one\ntwo\n", string(b))
			b, err = os.ReadFile(host)
			must.NoError(t, err)
			must.Eq(t, "host content", string(b))
			entries, err := os.ReadDir(hostDir)
			must.NoError(t, err)
			must.Len(t, 1, entries)
		})
	}
}

// Logmon does not work in another directory that took the place of alloc/logs.
func TestLogmon_Start_linkedLogDir(t *testing.T) {
	ci.Parallel(t)
	top := t.TempDir()
	hostDir, dir := filepath.Join(top, "host"), filepath.Join(top, "id", "alloc", "logs")
	must.NoError(t, os.MkdirAll(hostDir, 0o755))
	must.NoError(t, os.MkdirAll(filepath.Dir(dir), 0o755))
	must.NoError(t, os.Symlink(hostDir, dir))
	lm := NewLogMon(testlog.HCLogger(t))
	defer lm.Stop()
	err := lm.Start(&LogConfig{
		LogDir: dir, StdoutLogFile: "web.stdout", StderrLogFile: "web.stderr",
		StdoutFifo: filepath.Join(dir, ".web.stdout.fifo"), StderrFifo: filepath.Join(dir, ".web.stderr.fifo"),
		MaxFiles: 2, MaxFileSizeMB: 1,
	})
	must.ErrorContains(t, err, "symbolic link")
	entries, err := os.ReadDir(hostDir)
	must.NoError(t, err)
	must.Len(t, 0, entries)
}

// The reader of stdout does not stay behind when stderr can't be collected.
func TestLogmon_Start_stderrFails(t *testing.T) {
	ci.Parallel(t)
	dir := filepath.Join(t.TempDir(), "alloc", "logs")
	must.NoError(t, os.MkdirAll(dir, 0o755))
	lm := NewLogMon(testlog.HCLogger(t))
	must.Error(t, lm.Start(&LogConfig{
		LogDir: dir, StdoutLogFile: "web.stdout", StderrLogFile: "web.stderr",
		StdoutFifo: filepath.Join(dir, "out"), StderrFifo: filepath.Join(dir, "missing", "err"),
		MaxFiles: 2, MaxFileSizeMB: 1,
	}))
	err := unix.Access(filepath.Join(dir, "out"), unix.F_OK)
	must.NoError(t, err)
	_, err = os.OpenFile(filepath.Join(dir, "out"), os.O_WRONLY|unix.O_NONBLOCK, 0)
	must.ErrorIs(t, err, unix.ENXIO) // nobody reads
	must.False(t, strings.Contains(err.Error(), "no such file"))
}
