// Copyright (c) 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

//go:build windows

package executor

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/bacanoo-io/norca/norca/helper/testlog"
	"golang.org/x/sys/windows"
)

const (
	// jobRoleEnv makes the test binary the task of TestTieTaskToExecutor
	// ("task") or the process the task leaves behind ("leftover").
	jobRoleEnv = "NORCA_TEST_JOB_ROLE"
	// jobPidFileEnv names the file the task writes the PID of its leftover to.
	jobPidFileEnv = "NORCA_TEST_JOB_PIDFILE"
)

// TestTaskJobHelper is the task of TestTieTaskToExecutor and the process it
// leaves behind: the task starts the leftover, writes its PID, and sleeps
// ("task") or exits at once ("task-exits").
func TestTaskJobHelper(t *testing.T) {
	switch role := os.Getenv(jobRoleEnv); role {
	case "task", "task-exits":
		leftover := exec.Command(os.Args[0], "-test.run=^TestTaskJobHelper$")
		leftover.Env = append(os.Environ(), jobRoleEnv+"=leftover")
		if err := leftover.Start(); err != nil {
			t.Fatal(err)
		}
		pidFile := os.Getenv(jobPidFileEnv)
		if err := os.WriteFile(pidFile+".tmp", []byte(strconv.Itoa(leftover.Process.Pid)), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.Rename(pidFile+".tmp", pidFile); err != nil {
			t.Fatal(err)
		}
		if role == "task" {
			time.Sleep(2 * time.Minute)
		}
	case "leftover":
		time.Sleep(2 * time.Minute)
	default:
		t.Skip("runs as the task of TestTieTaskToExecutor")
	}
}

// processRunning reports whether the process with the PID still runs.
func processRunning(pid int) bool {
	h, err := windows.OpenProcess(windows.SYNCHRONIZE, false, uint32(pid))
	if err != nil {
		return false
	}
	defer windows.CloseHandle(h)
	ev, _ := windows.WaitForSingleObject(h, 0)
	return ev == uint32(windows.WAIT_TIMEOUT)
}

// waitGone waits up to d for the process with the PID to end.
func waitGone(pid int, d time.Duration) bool {
	deadline := time.Now().Add(d)
	for processRunning(pid) {
		if time.Now().After(deadline) {
			return false
		}
		time.Sleep(100 * time.Millisecond)
	}
	return true
}

// TestTieTaskToExecutor starts a task, which starts a process of its own,
// through a real executor process, and then kills the executor process. When
// the executor dies while the main process of the task runs, as in a crash,
// the task and its process end with it. When the executor stopped the task
// first, or the task exited by itself and the driver then destroys the task
// (Shutdown, then the kill of the executor), the process the task left behind
// outlives the executor, as it always did.
func TestTieTaskToExecutor(t *testing.T) {
	cases := []struct {
		name          string
		role          string // of the task, see TestTaskJobHelper
		stopTaskFirst bool
		wantLeftover  bool // the process of the task outlives the executor
	}{
		{name: "the executor crashes", role: "task", wantLeftover: false},
		{name: "the executor stopped the task first", role: "task", stopTaskFirst: true, wantLeftover: true},
		{name: "the task exited by itself", role: "task-exits", stopTaskFirst: true, wantLeftover: true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			execImpl, client, err := CreateExecutor(testlog.HCLogger(t), nil, &ExecutorConfig{
				LogFile:  filepath.Join(dir, "executor.out"),
				LogLevel: "debug",
			})
			if err != nil {
				t.Fatalf("starting an executor: %v", err)
			}
			t.Cleanup(client.Kill)
			executorPid := client.ReattachConfig().Pid

			pidFile := filepath.Join(dir, "leftover.pid")
			ps, err := execImpl.Launch(&ExecCommand{
				Cmd:        os.Args[0],
				Args:       []string{"-test.run=^TestTaskJobHelper$"},
				Env:        append(os.Environ(), jobRoleEnv+"="+tc.role, jobPidFileEnv+"="+pidFile),
				TaskDir:    dir,
				StdoutPath: os.DevNull,
				StderrPath: os.DevNull,
			})
			if err != nil {
				t.Fatalf("launching the task: %v", err)
			}
			killAtCleanup(t, ps.Pid)

			var leftover int
			deadline := time.Now().Add(30 * time.Second)
			for leftover == 0 {
				if b, err := os.ReadFile(pidFile); err == nil {
					leftover, _ = strconv.Atoi(strings.TrimSpace(string(b)))
				} else if time.Now().After(deadline) {
					t.Fatalf("the task wrote no PID of its process: %v", err)
				} else {
					time.Sleep(100 * time.Millisecond)
				}
			}
			killAtCleanup(t, leftover)

			if tc.role == "task-exits" {
				// the driver sees the exit, then destroys the task
				if _, err := execImpl.Wait(context.Background()); err != nil {
					t.Fatalf("waiting for the task: %v", err)
				}
				// the PID of the gone task cannot be opened any more, so
				// Shutdown may report an error here; the driver goes on
				if err := execImpl.Shutdown("", 0); err != nil {
					t.Logf("Shutdown of the exited task: %v", err)
				}
			} else if tc.stopTaskFirst {
				if err := execImpl.Shutdown("", 0); err != nil {
					t.Fatalf("stopping the task: %v", err)
				}
				if !waitGone(ps.Pid, 10*time.Second) {
					t.Fatalf("the task %d still runs after the executor stopped it", ps.Pid)
				}
			}

			executorProc, err := os.FindProcess(executorPid)
			if err != nil {
				t.Fatal(err)
			}
			if err := executorProc.Kill(); err != nil {
				t.Fatalf("killing the executor: %v", err)
			}

			if tc.wantLeftover {
				time.Sleep(2 * time.Second)
				if !processRunning(leftover) {
					t.Fatalf("the process %d the task left behind ended with the executor", leftover)
				}
				return
			}
			if !waitGone(ps.Pid, 10*time.Second) {
				t.Fatalf("the task %d still runs 10 s after its executor was killed", ps.Pid)
			}
			if !waitGone(leftover, 10*time.Second) {
				t.Fatalf("the process %d of the task still runs 10 s after its executor was killed", leftover)
			}
		})
	}
}

// killAtCleanup kills the process with the PID at the end of the test, if it
// still runs.
func killAtCleanup(t *testing.T, pid int) {
	t.Helper()
	t.Cleanup(func() {
		if processRunning(pid) {
			if p, err := os.FindProcess(pid); err == nil {
				_ = p.Kill()
			}
		}
	})
}
