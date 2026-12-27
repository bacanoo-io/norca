// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

//go:build linux

package testutils

import (
	"fmt"
	"os"
	"os/exec"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/shoenig/test/must"
	"golang.org/x/sys/unix"
)

// NamespaceTask is a running task of the driver under test.
type NamespaceTask struct {
	Harness *DriverHarness

	// ID is that of the task config.
	ID string

	// Pid is the number of the main process of the task on the host.
	Pid int
}

// TaskNamespaceCases are the modes of a task and what they have to give. A task
// without a mode gets the default of a plugin that is not configured.
var TaskNamespaceCases = []struct {
	Name       string
	PIDMode    string
	IPCMode    string
	PrivatePID bool
	PrivateIPC bool
}{
	{Name: "no mode set", PrivatePID: true, PrivateIPC: true},
	{Name: "pid_mode host", PIDMode: "host", PrivateIPC: true},
	{Name: "ipc_mode host", IPCMode: "host", PrivatePID: true},
}

// TaskNamespaceConformanceTests checks which processes and which shared memory of the
// host a task sees, in the task and through both ways to run a command in it. start
// runs a task with the modes, whose main process has no children; the plugin has the
// default configuration.
func TaskNamespaceConformanceTests(t *testing.T, start func(t *testing.T, pidMode, ipcMode string) *NamespaceTask) {
	for _, c := range TaskNamespaceCases {
		t.Run(c.Name, func(t *testing.T) {
			// What a task without isolation would find on the host.
			hostPid := startHostProcess(t)
			hostSegment := createHostSharedMemory(t)

			task := start(t, c.PIDMode, c.IPCMode)
			must.NoError(t, task.Harness.WaitUntilStarted(task.ID, 10*time.Second))

			checkNamespace(t, task.Pid, "pid", c.PrivatePID)
			checkNamespace(t, task.Pid, "ipc", c.PrivateIPC)

			numbers := processNumbers(t, task.Pid)
			if c.PrivatePID {
				must.Greater(t, 1, len(numbers), must.Sprintf("the task has no process number of its own: %v", numbers))
				must.Eq(t, 1, numbers[len(numbers)-1], must.Sprintf("numbers of the task from the host inwards: %v", numbers))
			} else {
				must.Eq(t, []int{task.Pid}, numbers)
			}

			script := viewScript(hostPid)
			for _, way := range []struct {
				name string
				run  func(t *testing.T) string
			}{
				{"command in the task", func(t *testing.T) string {
					res, err := task.Harness.ExecTask(task.ID, []string{"/bin/sh", "-c", script}, 10*time.Second)
					must.NoError(t, err)
					must.Zero(t, res.ExitResult.ExitCode, must.Sprintf("output: %s", res.Stdout))
					return string(res.Stdout)
				}},
				{"session in the task", func(t *testing.T) string {
					code, stdout, stderr := ExecTask(t, task.Harness, task.ID, script, false, "")
					must.Zero(t, code, must.Sprintf("stdout: %s\nstderr: %s", stdout, stderr))
					return stdout
				}},
			} {
				t.Run(way.name, func(t *testing.T) {
					view := parseView(t, way.run(t))

					if c.PrivatePID {
						// The task and the shell of the command, and nothing else.
						must.Greater(t, 1, view.self)
						must.Eq(t, []int{1, view.self}, view.processes)
					} else {
						must.True(t, view.hostProcess, must.Sprintf("process %d of the host is not visible", hostPid))
					}

					if c.PrivateIPC {
						must.SliceEmpty(t, view.segments, must.Sprint("shared memory of the host is visible"))
					} else {
						must.SliceContains(t, view.segments, hostSegment)
					}
				})
			}
		})
	}
}

// startHostProcess starts a process beside the task and returns its number.
func startHostProcess(t *testing.T) int {
	t.Helper()
	cmd := exec.Command("sleep", "600")
	must.NoError(t, cmd.Start())
	t.Cleanup(func() {
		_ = cmd.Process.Kill()
		_ = cmd.Wait()
	})
	return cmd.Process.Pid
}

// createHostSharedMemory creates a System V shared memory segment beside the task and
// returns its ID.
func createHostSharedMemory(t *testing.T) int {
	t.Helper()
	const ipcPrivate = 0 // a new segment without a key
	id, err := unix.SysvShmGet(ipcPrivate, 4096, unix.IPC_CREAT|0o600)
	must.NoError(t, err)
	t.Cleanup(func() {
		_, err := unix.SysvShmCtl(id, unix.IPC_RMID, nil)
		must.NoError(t, err)
	})
	return id
}

// checkNamespace checks whether the process has a namespace of its own.
func checkNamespace(t *testing.T, pid int, kind string, private bool) {
	t.Helper()
	host, err := os.Readlink("/proc/self/ns/" + kind)
	must.NoError(t, err)
	task, err := os.Readlink(fmt.Sprintf("/proc/%d/ns/%s", pid, kind))
	must.NoError(t, err)
	if private {
		must.NotEq(t, host, task, must.Sprintf("the task is in the %s namespace of the host", kind))
	} else {
		must.Eq(t, host, task)
	}
}

// processNumbers returns the numbers of a process in the PID namespaces, from the one
// of the test to its own.
func processNumbers(t *testing.T, pid int) []int {
	t.Helper()
	status, err := os.ReadFile(fmt.Sprintf("/proc/%d/status", pid))
	must.NoError(t, err)
	for _, line := range strings.Split(string(status), "\n") {
		list, ok := strings.CutPrefix(line, "NSpid:")
		if !ok {
			continue
		}
		var numbers []int
		for _, field := range strings.Fields(list) {
			n, err := strconv.Atoi(field)
			must.NoError(t, err)
			numbers = append(numbers, n)
		}
		return numbers
	}
	t.Fatalf("no NSpid in the status of process %d:\n%s", pid, status)
	return nil
}

// viewScript prints what a shell in the task sees. It has only builtins, since every
// program that it started would be one more process in the list. The list comes first:
// of a long output, as with the processes of the host, a driver keeps the end.
func viewScript(hostPid int) string {
	return fmt.Sprintf(`
for p in /proc/[0-9]*; do echo "process ${p#/proc/}"; done
while read -r key id rest; do echo "segment $id"; done < /proc/sysvipc/shm
if [ -e /proc/%d ]; then echo "host yes"; else echo "host no"; fi
echo "self $$"`, hostPid)
}

type taskView struct {
	self        int
	processes   []int
	segments    []int
	hostProcess bool
}

func parseView(t *testing.T, output string) taskView {
	t.Helper()
	var view taskView
	var host string
	for _, line := range strings.Split(output, "\n") {
		key, value, _ := strings.Cut(strings.TrimSpace(line), " ")
		n, err := strconv.Atoi(value)
		switch key {
		case "process":
			if err == nil {
				view.processes = append(view.processes, n)
			}
		case "segment":
			if value == "shmid" {
				continue // the header of the table
			}
			must.NoError(t, err, must.Sprintf("line %q", line))
			view.segments = append(view.segments, n)
		case "self":
			must.NoError(t, err, must.Sprintf("line %q", line))
			view.self = n
		case "host":
			host = value
		}
	}
	// Without these two the script did not get to its end.
	must.Positive(t, view.self, must.Sprintf("output:\n%s", output))
	must.NotEq(t, "", host, must.Sprintf("output:\n%s", output))
	view.hostProcess = host == "yes"
	slices.Sort(view.processes) // the shell sorts them as text
	return view
}
