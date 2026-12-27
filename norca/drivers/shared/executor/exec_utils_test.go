// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

//go:build !windows

package executor

import (
	"context"
	"fmt"
	"os"
	"testing"
	"time"

	"github.com/shoenig/test/must"

	"github.com/bacanoo-io/norca/norca/ci"
	"github.com/bacanoo-io/norca/norca/helper/testlog"
)

// Without logs the end of the main process is the end of the task, also when a child goes on.
func TestUniversalExecutor_NoLogs(t *testing.T) {
	ci.Parallel(t)
	for _, path := range []string{"", os.DevNull} {
		t.Run(fmt.Sprintf("path %q", path), func(t *testing.T) {
			testExecCmd := testExecutorCommand(t)
			execCmd := testExecCmd.command
			defer testExecCmd.allocDir.Destroy()
			execCmd.SetWriters(nil, nil)
			execCmd.StdoutPath, execCmd.StderrPath = path, path
			execCmd.Cmd = "/bin/sh"
			execCmd.Args = []string{"-c", "sleep 20 & exit 3"}

			executor := NewExecutor(testlog.HCLogger(t), 0)
			_, err := executor.Launch(execCmd)
			must.NoError(t, err)
			defer executor.Shutdown("SIGKILL", 0)
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			state, err := executor.Wait(ctx)
			must.NoError(t, err)
			must.Eq(t, 3, state.ExitCode)
		})
	}
}
