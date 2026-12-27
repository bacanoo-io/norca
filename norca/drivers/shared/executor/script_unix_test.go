// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

//go:build linux

package executor

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/bacanoo-io/norca/norca/ci"
	"github.com/bacanoo-io/norca/norca/client/testutil"
	"github.com/bacanoo-io/norca/norca/helper/testlog"
	tu "github.com/bacanoo-io/norca/norca/testutil"
	"github.com/shoenig/test/must"
)

// sleeping returns how many processes sleep for that long.
func sleeping(seconds string) (n int) {
	files, _ := filepath.Glob("/proc/[0-9]*/cmdline")
	for _, file := range files {
		args, _ := os.ReadFile(file)
		if strings.HasSuffix(string(args), "sleep\x00"+seconds+"\x00") {
			n++
		}
	}
	return n
}

// A script that takes too long ends with all it started, and the task goes on.
func TestExecutor_Exec_Deadline(t *testing.T) {
	ci.Parallel(t)
	testutil.ExecCompatible(t)
	for name, factory := range executorFactories {
		t.Run(name, func(t *testing.T) {
			seconds := map[string]string{"UniversalExecutor": "4301", "LibcontainerExecutor": "4302"}[name]
			testCmd := testExecutorCommand(t)
			command := testCmd.command
			command.Cmd, command.Args = "/bin/sleep", []string{"600"}
			factory.configureExecCmd(t, command)
			defer testCmd.allocDir.Destroy()
			executor := factory.new(testlog.HCLogger(t), 0)
			defer func() { _ = executor.Shutdown("", 0) }()
			_, err := executor.Launch(command)
			must.NoError(t, err)

			start := time.Now()
			_, _, err = executor.Exec(time.Now().Add(500*time.Millisecond), "/bin/sh", []string{"-c", "/bin/sleep " + seconds + "; echo end"})
			must.ErrorIs(t, err, context.DeadlineExceeded)
			must.Less(t, 5*time.Second, time.Since(start))
			tu.WaitForResult(func() (bool, error) { return sleeping(seconds) == 0, nil },
				func(error) { t.Fatalf("%d processes of the script are left", sleeping(seconds)) })

			ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
			defer cancel()
			_, err = executor.Wait(ctx)
			must.ErrorIs(t, err, context.DeadlineExceeded, must.Sprint("the task has ended"))
			out, code, err := executor.Exec(time.Now().Add(10*time.Second), "/bin/echo", []string{"next"})
			must.NoError(t, err)
			must.Zero(t, code)
			must.Eq(t, "next\n", string(out))
		})
	}
}

// A script that ends has ended, also when something it started still has its output open.
func TestUniversalExecutor_Exec_Background(t *testing.T) {
	ci.Parallel(t)
	start := time.Now()
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	out, code, err := ExecScript(ctx, "/", nil, nil, nil, "/bin/sh", []string{"-c", "sleep 15 & echo started; exit 3"})
	must.NoError(t, err)
	must.Eq(t, 3, code)
	must.Eq(t, "started\n", string(out))
	must.Less(t, 10*time.Second, time.Since(start))
}
