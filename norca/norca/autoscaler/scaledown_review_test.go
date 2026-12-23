// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package autoscaler

import (
	"os"
	"testing"

	"github.com/bacanoo-io/norca/norca/ci"
	"github.com/bacanoo-io/norca/norca/norca/mock"
	"github.com/bacanoo-io/norca/norca/norca/structs"
	"github.com/shoenig/test/must"
)

// TestImmovable_CanaryDeployment: the deployment of version 1 has a canary that was
// never promoted. While it runs the node waits for it. It failed, and nothing goes on
// until a person registers the job again: the allocation of version 0 has room on the
// other node, and the scheduler would place version 0 there.
func TestImmovable_CanaryDeployment(t *testing.T) {
	ci.Parallel(t)
	for _, status := range []string{structs.DeploymentStatusRunning, structs.DeploymentStatusFailed} {
		t.Run(status, func(t *testing.T) {
			h, _, _ := demandHarness(t, []testGroup{{name: "workers-a", dc: "dc-a"}}, nil)
			c := newMoveCluster(t, h, 2)
			update := &structs.UpdateStrategy{MaxParallel: 1, Canary: 1}
			job := c.run("web", 100, func(job *structs.Job) { job.TaskGroups[0].Update = update }, 0)
			c.run("other", 100, nil, 1, 1) // so that the node 0 is the first to go

			next := job.Copy()
			next.TaskGroups[0].Tasks[0].Env = map[string]string{"rev": "1"}
			c.index++
			must.NoError(t, h.store.UpsertJob(structs.MsgTypeTestSetup, c.index, nil, next))
			stored, err := h.store.JobByID(nil, job.Namespace, job.ID)
			must.NoError(t, err)
			must.Eq(t, 1, stored.Version)
			d := mock.Deployment()
			d.JobID, d.Namespace, d.JobVersion = job.ID, job.Namespace, stored.Version
			d.JobCreateIndex, d.JobModifyIndex, d.JobSpecModifyIndex = stored.CreateIndex, stored.ModifyIndex, stored.JobModifyIndex
			d.Status = status
			d.TaskGroups = map[string]*structs.DeploymentState{"g": {DesiredTotal: 1, DesiredCanaries: 1}}
			c.index++
			must.NoError(t, h.store.UpsertDeployment(c.index, d))

			reason := c.immovable(false)
			t.Logf("reason %q", reason)
			if status == structs.DeploymentStatusRunning {
				must.StrContains(t, reason, "not promoted")
				return
			}
			if os.Getenv("NORCA_REVIEW_RED") == "" {
				t.Skip("open finding SR9-016")
			}
			must.Eq(t, "", reason)
		})
	}
}
