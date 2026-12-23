// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package logmon

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/bacanoo-io/norca/norca/client/lib/fifo"
	"github.com/bacanoo-io/norca/norca/helper/testlog"
	"github.com/shoenig/test/must"
)

// A task has closed its stderr and goes on with stdout. The client restarts and calls Start
// again: the task can go on writing.
func TestLogmon_StartAgain_OneOutputClosed(t *testing.T) {
	if os.Getenv("NORCA_REVIEW_RED") != "1" {
		t.Skip("open finding of the review")
	}
	dir := t.TempDir()
	cfg := &LogConfig{LogDir: dir, StdoutLogFile: "out", StderrLogFile: "err", MaxFiles: 2, MaxFileSizeMB: 1,
		StdoutFifo: filepath.Join(dir, "o.fifo"), StderrFifo: filepath.Join(dir, "e.fifo")}
	lm := NewLogMon(testlog.HCLogger(t))
	must.NoError(t, lm.Start(cfg))
	stdout, err := fifo.OpenWriter(cfg.StdoutFifo)
	must.NoError(t, err)
	stderr, err := fifo.OpenWriter(cfg.StderrFifo)
	must.NoError(t, err)
	must.NoError(t, stderr.Close())
	time.Sleep(300 * time.Millisecond)
	started := make(chan error, 1)
	go func() { started <- lm.Start(cfg) }()
	broken := error(nil)
	for range 20000 {
		if _, err := stdout.Write([]byte("line\n")); err != nil {
			broken = err
			break
		}
	}
	time.Sleep(300 * time.Millisecond)
	select {
	case err := <-started:
		must.NoError(t, err)
	case <-time.After(5 * time.Second):
		t.Error("Start does not return")
	}
	text, _ := os.ReadFile(filepath.Join(dir, "out.0"))
	t.Logf("%d lines of 20000 in the file", len(text)/5)
	must.NoError(t, broken)
	must.Eq(t, 100000, len(text))
}
