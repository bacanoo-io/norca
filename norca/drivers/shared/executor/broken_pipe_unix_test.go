// Copyright (c) 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

//go:build linux

package executor

import (
	"encoding/json"
	"os"
	"os/exec"
	"syscall"
	"testing"
	"time"

	"github.com/bacanoo-io/norca/norca/ci"
	"github.com/bacanoo-io/norca/norca/plugins/base"
	"github.com/shoenig/test/must"
)

// TestExecutorCmd_BrokenPipe checks that an executor process whose stdout
// has no reader (its agent is gone) is not ended by SIGPIPE when it writes
// there. The test binary serves as the executor (see z_executor_cmd.go); its
// first write to stdout is the plugin handshake.
func TestExecutorCmd_BrokenPipe(t *testing.T) {
	ci.Parallel(t)

	bin, err := os.Executable()
	must.NoError(t, err)
	cfg, err := json.Marshal(&ExecutorConfig{LogFile: t.TempDir() + "/executor.out", LogLevel: "debug"})
	must.NoError(t, err)

	r, w, err := os.Pipe()
	must.NoError(t, err)
	must.NoError(t, r.Close()) // no reader

	cmd := exec.Command(bin, "executor", string(cfg))
	cmd.Env = append(os.Environ(), base.Handshake.MagicCookieKey+"="+base.Handshake.MagicCookieValue)
	cmd.Stdout = w
	cmd.Stderr = w
	must.NoError(t, cmd.Start())
	must.NoError(t, w.Close())

	exited := make(chan error, 1)
	go func() { exited <- cmd.Wait() }()
	t.Cleanup(func() { _ = cmd.Process.Kill() })

	select {
	case err := <-exited:
		var status syscall.WaitStatus
		if ee, ok := err.(*exec.ExitError); ok {
			status, _ = ee.Sys().(syscall.WaitStatus)
		}
		t.Fatalf("the executor exited (signal %v): %v", status.Signal(), err)
	case <-time.After(2 * time.Second):
		// still running
	}
}
