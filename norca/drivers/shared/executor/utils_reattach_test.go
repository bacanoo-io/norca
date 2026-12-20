// Copyright (c) 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

//go:build linux || windows

package executor

import (
	"errors"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"

	"github.com/bacanoo-io/norca/norca/helper/testlog"
	pstructs "github.com/bacanoo-io/norca/norca/plugins/shared/structs"
)

const bystanderEnv = "NORCA_TEST_REATTACH_BYSTANDER"

// TestReattachBystander is the process of TestReattachToExecutor_StoredPid
// that has nothing to do with Norca: it runs until its stdin is closed.
func TestReattachBystander(t *testing.T) {
	if os.Getenv(bystanderEnv) == "" {
		t.Skip("runs as the bystander of TestReattachToExecutor_StoredPid")
	}
	_, _ = io.Copy(io.Discard, os.Stdin)
}

// startBystander starts a process that is not a plugin and returns it with a
// channel that is closed when it exits.
func startBystander(t *testing.T) (*exec.Cmd, <-chan struct{}) {
	t.Helper()
	cmd := exec.Command(os.Args[0], "-test.run=^TestReattachBystander$")
	cmd.Env = append(os.Environ(), bystanderEnv+"=1")
	stdin, err := cmd.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	exited := make(chan struct{})
	go func() {
		_ = cmd.Wait()
		close(exited)
	}()
	t.Cleanup(func() {
		_ = stdin.Close()
		<-exited
	})
	return cmd, exited
}

// TestReattachToExecutor_StoredPid drives the reattach of a task's executor
// the way the drivers do (ReattachConfigToGoPlugin, then ReattachToExecutor)
// with a stored config whose address answers. go-plugin checks no more than
// that the address answers; when the stored PID belongs to another process
// now, killing the plugin client killed that process.
func TestReattachToExecutor_StoredPid(t *testing.T) {
	logger := testlog.HCLogger(t)
	_, client, err := CreateExecutor(logger, nil, &ExecutorConfig{
		LogFile:  filepath.Join(t.TempDir(), "executor.out"),
		LogLevel: "debug",
	})
	if err != nil {
		t.Fatalf("starting an executor: %v", err)
	}
	t.Cleanup(client.Kill)

	cases := []struct {
		name string
		// pid returns the PID the stored config names
		pid func(t *testing.T, executorPid int) (int, <-chan struct{})
		// refused is true when the config must not be used
		refused bool
	}{
		{
			name: "the executor still has its pid",
			pid: func(_ *testing.T, executorPid int) (int, <-chan struct{}) {
				return executorPid, nil
			},
		},
		{
			name: "another process has the pid now",
			pid: func(t *testing.T, _ int) (int, <-chan struct{}) {
				cmd, exited := startBystander(t)
				return cmd.Process.Pid, exited
			},
			refused: true,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			stored := pstructs.ReattachConfigFromGoPlugin(client.ReattachConfig())
			pid, exited := tc.pid(t, stored.Pid)
			stored.Pid = pid

			plugRC, convErr := pstructs.ReattachConfigToGoPlugin(stored)
			if convErr == nil {
				exec, reattached, err := ReattachToExecutor(plugRC, logger)
				if err != nil {
					t.Fatalf("reattach: %v", err)
				}
				if tc.refused {
					// what a driver does with a task that it cannot use
					reattached.Kill()
				} else if _, err := exec.Version(); err != nil {
					t.Fatalf("the reattached executor does not answer: %v", err)
				}
			}

			if exited != nil {
				select {
				case <-exited:
					t.Fatal("the reattach killed a process that is not an executor")
				case <-time.After(500 * time.Millisecond):
				}
			}
			if got := errors.Is(convErr, pstructs.ErrPluginProcessChanged); got != tc.refused {
				t.Fatalf("stored config refused = %v (%v), want %v", got, convErr, tc.refused)
			}
		})
	}
}
