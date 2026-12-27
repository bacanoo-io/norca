// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

//go:build !windows

package leftover

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/shoenig/test/must"
	"github.com/shoenig/test/wait"

	"github.com/bacanoo-io/norca/norca/ci"
	"github.com/bacanoo-io/norca/norca/helper/testlog"
	"github.com/bacanoo-io/norca/norca/helper/uuid"
)

// startOwner runs a shell script as an executor runs a task: the shell has a session of its own,
// and runs the lines in the file task.sh as its child. Each process of the task writes its ID to
// the file pids. It returns the search that finds the task, the directory of the task, and its
// processes with the owner.
func startOwner(t *testing.T, task string) (search Search, dir string, pids []int) {
	t.Helper()
	dir = t.TempDir()
	key := uuid.Generate()
	must.NoError(t, os.WriteFile(filepath.Join(dir, "task.sh"), []byte(task), 0o644))
	owner := exec.Command("/bin/sh", "-c", "mkfifo never; /bin/sh task.sh & read line < never", "owner", key)
	owner.Dir = dir
	owner.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	must.NoError(t, owner.Start())
	t.Cleanup(func() {
		_ = syscall.Kill(-owner.Process.Pid, syscall.SIGKILL)
		_ = owner.Wait()
	})

	expected := strings.Count(task, "pids")
	taskPIDs := func() []int {
		text, _ := os.ReadFile(filepath.Join(dir, "pids"))
		var found []int
		for _, line := range strings.Fields(string(text)) {
			pid, err := strconv.Atoi(line)
			must.NoError(t, err)
			found = append(found, pid)
		}
		return found
	}
	must.Wait(t, wait.InitialSuccess(wait.BoolFunc(func() bool { return len(taskPIDs()) == expected }),
		wait.Timeout(10*time.Second), wait.Gap(10*time.Millisecond)))
	pids = append(taskPIDs(), owner.Process.Pid)
	t.Cleanup(func() {
		for _, pid := range pids {
			_ = syscall.Kill(pid, syscall.SIGKILL)
		}
	})
	return Search{Owner: func(args []string) bool { return slices.Contains(args, key) }}, dir, pids
}

func stillThere(t *testing.T, pids []int) []int {
	t.Helper()
	running, err := list()
	must.NoError(t, err)
	var left []int
	for _, p := range running {
		if slices.Contains(pids, p.pid) {
			left = append(left, p.pid)
		}
	}
	return left
}

const (
	loop      = "\nwhile true; do sleep 0.05; done\n"
	familyOf3 = "echo $$ >> pids\n" +
		"/bin/sh -c 'echo $$ >> pids; while true; do sleep 0.05; done' &\n" + // a child
		"(/bin/sh -c 'echo $$ >> pids; while true; do sleep 0.05; done' &)\n" + // its parent ends
		loop
)

// All processes of the task are stopped with their owner, and nothing of another task.
func TestSearch_Stop(t *testing.T) {
	ci.Parallel(t)
	for name, timeout := range map[string]time.Duration{"by force": 0, "with a signal": time.Second} {
		t.Run(name, func(t *testing.T) {
			search, _, pids := startOwner(t, familyOf3)
			_, _, others := startOwner(t, familyOf3)
			must.Len(t, 4, stillThere(t, pids))

			found, err := search.Stop(context.Background(), testlog.HCLogger(t), timeout, "SIGTERM")
			must.NoError(t, err)
			must.True(t, found)
			must.SliceEmpty(t, stillThere(t, pids))
			must.Len(t, 4, stillThere(t, others))

			found, err = search.Stop(context.Background(), testlog.HCLogger(t), timeout, "SIGTERM")
			must.NoError(t, err)
			must.False(t, found)
		})
	}
}

// The main process of the task gets the signal, and has the time to end by itself.
func TestSearch_Stop_Gracefully(t *testing.T) {
	ci.Parallel(t)
	search, dir, pids := startOwner(t, "trap 'sleep 0.5; echo done > ended; exit' USR1\necho $$ >> pids"+loop)
	begin := time.Now()
	_, err := search.Stop(context.Background(), testlog.HCLogger(t), 20*time.Second, "SIGUSR1")
	must.NoError(t, err)
	must.Less(t, 10*time.Second, time.Since(begin))
	must.SliceEmpty(t, stillThere(t, pids))
	must.FileExists(t, filepath.Join(dir, "ended"))
}

// A task that does not listen ends with the timeout.
func TestSearch_Stop_IgnoredSignal(t *testing.T) {
	ci.Parallel(t)
	search, _, pids := startOwner(t, "trap '' INT\necho $$ >> pids"+loop)
	begin := time.Now()
	_, err := search.Stop(context.Background(), testlog.HCLogger(t), time.Second, "")
	must.NoError(t, err)
	must.GreaterEq(t, time.Second, time.Since(begin))
	must.SliceEmpty(t, stillThere(t, pids))
}

// The client may end in the middle of it; the next one does the rest.
func TestSearch_Stop_Again(t *testing.T) {
	ci.Parallel(t)
	search, _, pids := startOwner(t, "trap '' TERM\necho $$ >> pids"+loop)
	ctx, cancel := context.WithTimeout(context.Background(), 500*time.Millisecond)
	defer cancel()
	found, err := search.Stop(ctx, testlog.HCLogger(t), time.Minute, "SIGTERM")
	must.ErrorIs(t, err, context.DeadlineExceeded)
	must.True(t, found)
	must.Len(t, 2, stillThere(t, pids))

	// Also when it ended while they were suspended
	for _, pid := range pids {
		must.NoError(t, syscall.Kill(pid, syscall.SIGSTOP))
	}
	found, err = search.Stop(context.Background(), testlog.HCLogger(t), 0, "")
	must.NoError(t, err)
	must.True(t, found)
	must.SliceEmpty(t, stillThere(t, pids))
}
