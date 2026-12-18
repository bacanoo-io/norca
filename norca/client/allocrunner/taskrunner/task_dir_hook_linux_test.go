// Copyright (c) 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package taskrunner

import (
	"os"
	"path/filepath"
	"syscall"
	"testing"

	"github.com/bacanoo-io/norca/norca/ci"
	"github.com/bacanoo-io/norca/norca/client/allocrunner/interfaces"
	cstate "github.com/bacanoo-io/norca/norca/client/state"
	"github.com/bacanoo-io/norca/norca/norca/mock"
	"github.com/shoenig/test/must"
)

// TestTaskRunner_Prestart_SecretsLost asserts that after a restart of the
// host took the secrets tmpfs, the task dir hook mounts it again and the
// done hooks after it run again, so they write their files once more.
func TestTaskRunner_Prestart_SecretsLost(t *testing.T) {
	ci.Parallel(t)
	if os.Geteuid() != 0 {
		t.Skip("mounting a tmpfs needs root")
	}

	alloc := mock.BatchAlloc()
	task := alloc.Job.TaskGroups[0].Tasks[0]
	conf, cleanup := testTaskRunnerConfig(t, alloc, task.Name)
	conf.StateDB = cstate.NewMemDB(conf.Logger) // "persist" state between prestart calls
	defer cleanup()

	tr, err := NewTaskRunner(conf)
	must.NoError(t, err)
	mockHook := &mockEnvHook{}
	tr.runnerHooks = []interfaces.TaskHook{newTaskDirHook(tr, tr.logger), mockHook}

	if err := tr.prestart(); err != nil {
		t.Skipf("cannot mount a tmpfs here: %v", err)
	}
	must.Eq(t, 1, mockHook.called)

	// the client restarts: done hooks do not run again
	must.NoError(t, tr.prestart())
	must.Eq(t, 1, mockHook.called)

	// the host restarts: the tmpfs mounts are gone
	must.NoError(t, syscall.Unmount(tr.taskDir.SecretsDir, 0))
	must.NoError(t, syscall.Unmount(tr.taskDir.PrivateDir, 0))

	must.NoError(t, tr.prestart())
	must.Eq(t, 2, mockHook.called, must.Sprint("the done hook did not run again after the secrets were lost"))
	_, err = os.Stat(filepath.Join(tr.taskDir.SecretsDir, ".nomad-mount"))
	must.NoError(t, err, must.Sprint("the secrets directory was not mounted again"))
}
