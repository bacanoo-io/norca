// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package leftover

import (
	"context"
	"os"
	"os/exec"
	"slices"
	"testing"
	"time"

	"github.com/shoenig/test/must"
	"github.com/shoenig/test/wait"

	"github.com/bacanoo-io/norca/norca/ci"
	"github.com/bacanoo-io/norca/norca/helper/testlog"
	"github.com/bacanoo-io/norca/norca/helper/uuid"
)

// processEnv has the role of a process of this test program: that of an executor or a task.
const processEnv = "NORCA_TEST_LEFTOVER_PROCESS"

// TestProcess is a process of the other tests, and no test of its own.
func TestProcess(t *testing.T) {
	switch os.Getenv(processEnv) {
	case "":
		t.Skip("a process of other tests")
	case "executor":
		task := exec.Command(os.Args[0], "-test.run=^TestProcess$")
		task.Env = append(os.Environ(), processEnv+"=task")
		must.NoError(t, task.Start())
	}
	time.Sleep(time.Minute)
}

// The arguments are read as they were given, and the owner is ended with what it started, on
// each system.
func TestSearch_Stop_Arguments(t *testing.T) {
	ci.Parallel(t)
	args := []string{os.Args[0], "-test.run=^TestProcess$", "--", `{"LogFile":"C:\\my allocs\\` + uuid.Generate() + `\\web\\executor.out"}`}
	owner := exec.Command(args[0], args[1:]...)
	owner.Env = append(os.Environ(), processEnv+"=executor")
	must.NoError(t, owner.Start())
	ended := make(chan struct{})
	go func() {
		_ = owner.Wait()
		close(ended)
	}()
	t.Cleanup(func() { _ = owner.Process.Kill(); <-ended })

	search := Search{Owner: func(found []string) bool { return slices.Equal(found, args) }}
	var owners, task []process
	must.Wait(t, wait.InitialSuccess(wait.ErrorFunc(func() (err error) {
		if owners, err = search.owners(); err != nil {
			return err
		}
		if task, err = search.task(owners); err == nil && len(task) == 0 {
			err = os.ErrNotExist
		}
		return err
	}), wait.Timeout(20*time.Second), wait.Gap(50*time.Millisecond)))
	must.Eq(t, []int{owner.Process.Pid}, pids(owners))

	found, err := search.Stop(context.Background(), testlog.HCLogger(t), 0, "")
	must.NoError(t, err)
	must.True(t, found)
	running, err := list()
	must.NoError(t, err)
	must.SliceEmpty(t, alive(running, append(owners, task...)))

	found, err = search.Stop(context.Background(), testlog.HCLogger(t), 0, "")
	must.NoError(t, err)
	must.False(t, found)
}
