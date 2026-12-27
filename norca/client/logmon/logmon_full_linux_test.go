// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package logmon

import (
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/bacanoo-io/norca/norca/ci"
	"github.com/bacanoo-io/norca/norca/client/lib/fifo"
	"github.com/bacanoo-io/norca/norca/helper/testlog"
	"github.com/shoenig/test/must"
	"github.com/shoenig/test/wait"
)

// The disk of the logs is full for a time. The task can go on writing, more than the pipe
// and the buffer take, and its output is collected again once there is room.
func TestLogmon_FullDisk(t *testing.T) {
	ci.Parallel(t)
	logs := filepath.Join(t.TempDir(), "alloc", "logs")
	must.NoError(t, os.MkdirAll(logs, 0o755))
	if err := syscall.Mount("tmpfs", logs, "tmpfs", 0, "size=256k"); err != nil {
		t.Skipf("needs the right to mount: %v", err)
	}
	t.Cleanup(func() { _ = syscall.Unmount(logs, syscall.MNT_DETACH) })
	cfg := &LogConfig{
		LogDir: logs, StdoutLogFile: "web.stdout", StderrLogFile: "web.stderr",
		StdoutFifo: filepath.Join(logs, ".web.stdout.fifo"), StderrFifo: filepath.Join(logs, ".web.stderr.fifo"),
		MaxFiles: 2, MaxFileSizeMB: 1,
	}
	lm := NewLogMon(testlog.HCLogger(t))
	must.NoError(t, lm.Start(cfg))
	defer lm.Stop()
	stdout, err := fifo.OpenWriter(cfg.StdoutFifo)
	must.NoError(t, err)
	defer stdout.Close()
	stderr, err := fifo.OpenWriter(cfg.StderrFifo)
	must.NoError(t, err)
	defer stderr.Close()

	other := filepath.Join(logs, "other")
	must.Error(t, os.WriteFile(other, make([]byte, 1<<20), 0o644)) // takes all the space
	line := []byte(strings.Repeat("x", 1023) + "\n")
	for range 1000 {
		_, err := stdout.Write(line)
		must.NoError(t, err)
	}
	time.Sleep(300 * time.Millisecond)
	must.True(t, lm.(*logmonImpl).tl.IsRunning())

	must.NoError(t, os.Remove(other))
	must.Wait(t, wait.InitialSuccess(wait.BoolFunc(func() bool {
		_, err := stdout.Write([]byte("room again\n"))
		must.NoError(t, err)
		raw, err := os.ReadFile(filepath.Join(logs, "web.stdout.0"))
		return err == nil && strings.Contains(string(raw), "room again\n")
	}), wait.Timeout(10*time.Second), wait.Gap(50*time.Millisecond)))
}
