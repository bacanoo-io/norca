// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package norca

import (
	"testing"
	"time"

	"github.com/shoenig/test/must"

	"github.com/bacanoo-io/norca/norca/ci"
	"github.com/bacanoo-io/norca/norca/norca/autoscaler"
	"github.com/bacanoo-io/norca/norca/norca/mock"
	"github.com/bacanoo-io/norca/norca/norca/structs"
	"github.com/bacanoo-io/norca/norca/testutil"
)

// The deployment watcher of the leader asks its autoscaler whether a node is on its way: the
// progress deadline of a deployment whose work is blocked waits when it says so, as it does in the
// first minutes of a leader, and not when the autoscaler is off.
func TestServer_DeploymentWaitsForNode(t *testing.T) {
	ci.Parallel(t)
	for name, isEnabled := range map[string]bool{"enabled": true, "disabled": false} {
		t.Run(name, func(t *testing.T) {
			ci.Parallel(t)
			s, cleanup := TestServer(t, func(c *Config) {
				c.NumSchedulers = 0
				c.Autoscaler = autoscaler.DefaultConfig()
				c.Autoscaler.Enabled = isEnabled
			})
			defer cleanup()
			testutil.WaitForLeader(t, s.RPC)

			job := mock.Job()
			job.TaskGroups[0].Update = structs.DefaultUpdateStrategy.Copy()
			group := job.TaskGroups[0].Name
			store := s.State()
			must.NoError(t, store.UpsertJob(structs.MsgTypeTestSetup, 1000, nil, job))
			eval := mock.BlockedEval()
			eval.JobID, eval.Namespace = job.ID, job.Namespace
			eval.FailedTGAllocs = map[string]*structs.AllocMetric{group: {}}
			must.NoError(t, store.UpsertEvals(structs.MsgTypeTestSetup, 1001, []*structs.Evaluation{eval}))
			d := mock.Deployment()
			d.JobID, d.JobCreateIndex, d.JobModifyIndex, d.JobVersion = job.ID, job.CreateIndex, job.JobModifyIndex, job.Version
			d.TaskGroups = map[string]*structs.DeploymentState{group: {
				DesiredTotal: 2, ProgressDeadline: time.Second, RequireProgressBy: time.Now().Add(time.Second),
			}}
			must.NoError(t, store.UpsertDeployment(1002, d))

			time.Sleep(4 * time.Second)
			got, err := store.DeploymentByID(nil, d.ID)
			must.NoError(t, err)
			if isEnabled {
				must.Eq(t, structs.DeploymentStatusRunning, got.Status)
			} else {
				must.Eq(t, structs.DeploymentStatusFailed, got.Status)
			}
		})
	}
}
