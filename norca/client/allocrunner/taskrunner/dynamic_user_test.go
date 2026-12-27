// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package taskrunner

import (
	"testing"

	"github.com/shoenig/test/must"

	"github.com/bacanoo-io/norca/norca/ci"
	"github.com/bacanoo-io/norca/norca/client/config"
	cstate "github.com/bacanoo-io/norca/norca/client/state"
	"github.com/bacanoo-io/norca/norca/helper/testlog"
	"github.com/bacanoo-io/norca/norca/helper/users/dynamic"
	"github.com/bacanoo-io/norca/norca/norca/structs"
	"github.com/bacanoo-io/norca/norca/plugins/drivers"
)

func TestTaskRunner_taskUser(t *testing.T) {
	ci.Parallel(t)
	ids := dynamic.NewIDs(dynamic.PoolConfig{Min: 100, Max: 101}, cstate.NoopDB{}, "", testlog.HCLogger(t))
	must.NoError(t, ids.Assign("alloc", "web"))
	for _, tc := range []struct {
		name    string
		task    string
		user    string
		support bool
		uses    bool
		want    string
	}{
		{name: "dynamic user", task: "web", support: true, uses: true, want: "norca:100"},
		{name: "not assigned", task: "db", support: true, uses: true},
		// These have an ID when a version of the job before had the task run with one
		{name: "task names a user", task: "web", user: "www", support: true, want: "www"},
		{name: "driver without dynamic users", task: "web"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			tr := &TaskRunner{
				allocID:            "alloc",
				taskName:           tc.task,
				task:               &structs.Task{Name: tc.task, User: tc.user},
				driverCapabilities: &drivers.Capabilities{DynamicWorkloadUsers: tc.support},
				clientConfig:       &config.Config{DynamicIDs: ids},
			}
			must.Eq(t, tc.uses, tr.UsesDynamicUser())
			must.Eq(t, tc.want, tr.taskUser())
			must.Eq(t, tc.want, tr.taskWithUser().User)
			must.Eq(t, tc.user, tr.Task().User, must.Sprint("the task itself is not changed"))
		})
	}
}
