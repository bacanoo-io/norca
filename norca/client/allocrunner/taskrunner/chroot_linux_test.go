// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package taskrunner

import (
	"testing"
	"time"

	"github.com/bacanoo-io/norca/norca/ci"
	"github.com/bacanoo-io/norca/norca/client/config"
	"github.com/bacanoo-io/norca/norca/client/lib/chroot"
	ctestutil "github.com/bacanoo-io/norca/norca/client/testutil"
	"github.com/bacanoo-io/norca/norca/norca/mock"
	"github.com/bacanoo-io/norca/norca/norca/structs"
	"github.com/shoenig/test/must"
)

// A task has the files of the node by the chroot_env of the client. It would not see a
// template below them: such a task fails with the reason, and is not started again.
func TestTaskRunner_Chroot(t *testing.T) {
	ci.Parallel(t)
	ctestutil.ExecCompatible(t)

	alloc := mock.BatchAlloc()
	task := alloc.Job.TaskGroups[0].Tasks[0]
	task.RestartPolicy = &structs.RestartPolicy{Attempts: 3, Interval: time.Hour, Mode: structs.RestartPolicyModeFail}
	alloc.Job.TaskGroups[0].RestartPolicy = task.RestartPolicy
	task.Driver = "exec"
	task.Config = map[string]any{"command": "true"}
	task.Templates = []*structs.Template{{EmbeddedTmpl: "set", DestPath: "etc/app.conf", ChangeMode: structs.TemplateChangeModeNoop}}

	conf, cleanup := testTaskRunnerConfig(t, alloc, task.Name)
	defer cleanup()
	conf.ClientConfig.ChrootEnv = nil // the default
	tr, err := NewTaskRunner(conf)
	must.NoError(t, err)
	mounts, err := tr.chrootMounts()
	must.NoError(t, err)
	exp, err := chroot.Mounts(config.DefaultChrootEnv, conf.ClientConfig.AllocDir)
	must.NoError(t, err)
	must.Eq(t, exp, mounts)

	go tr.Run()
	testWaitForTaskToDie(t, tr)
	state := tr.TaskState()
	must.True(t, state.Failed)
	must.Zero(t, state.Restarts)
	found := ""
	for _, event := range state.Events {
		found += event.Details["driver_error"]
	}
	must.StrContains(t, found, "the task would not see its file /etc/app.conf")
}
