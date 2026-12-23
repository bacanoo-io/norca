// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package norca

import (
	"testing"
	"time"

	"github.com/shoenig/test/must"

	"github.com/bacanoo-io/norca/norca/ci"
	"github.com/bacanoo-io/norca/norca/helper/pointer"
	"github.com/bacanoo-io/norca/norca/norca/mock"
	"github.com/bacanoo-io/norca/norca/norca/structs"
)

// "norca system reconcile summaries" counts as queued what is still to be placed, and nothing
// that has an allocation: not one that waits for its disconnected client, and not one that only
// gets an update in place. A lost one is to be replaced.
func TestFSM_ReconcileSummaries_Queued(t *testing.T) {
	ci.Parallel(t)
	for name, tc := range map[string]struct {
		change func(job *structs.Job)
		status string // of the node of the first allocation
		client string // the status of this allocation
		count  int    // of the group, which has two allocations
		want   int    // queued
	}{
		"nothing to do":                       {nil, structs.NodeStatusReady, structs.AllocClientStatusRunning, 2, 0},
		"one more":                            {nil, structs.NodeStatusReady, structs.AllocClientStatusRunning, 3, 1},
		"the client was just disconnected":    {nil, structs.NodeStatusDisconnected, structs.AllocClientStatusRunning, 2, 0},
		"the client is disconnected":          {nil, structs.NodeStatusDisconnected, structs.AllocClientStatusUnknown, 2, 0},
		"the client is down":                  {nil, structs.NodeStatusDown, structs.AllocClientStatusRunning, 2, 1},
		"an update in place":                  {func(job *structs.Job) { job.TaskGroups[0].Tasks[0].KillTimeout++ }, structs.NodeStatusReady, structs.AllocClientStatusRunning, 2, 0},
		"an update that replaces allocations": {func(job *structs.Job) { job.TaskGroups[0].Tasks[0].User = "bob" }, structs.NodeStatusReady, structs.AllocClientStatusRunning, 2, 2},
	} {
		t.Run(name, func(t *testing.T) {
			fsm := testFSM(t)
			state := fsm.State()
			job := mock.Job()
			tg := job.TaskGroups[0]
			tg.Count, tg.Networks, tg.Update, tg.Tasks[0].Services = tc.count, nil, nil, nil
			tg.MaxClientDisconnect = pointer.Of(time.Hour)
			tg.ReschedulePolicy = &structs.ReschedulePolicy{Unlimited: true, Delay: time.Minute, DelayFunction: "constant"}
			must.NoError(t, state.UpsertJob(structs.MsgTypeTestSetup, 1000, nil, job))
			var allocs []*structs.Allocation
			for i := range 2 {
				node := mock.Node()
				must.NoError(t, state.UpsertNode(structs.MsgTypeTestSetup, 1001, node))
				alloc := mock.Alloc()
				alloc.Job, alloc.JobID, alloc.NodeID = job, job.ID, node.ID
				alloc.Name = structs.AllocName(job.ID, "web", uint(i))
				alloc.ClientStatus = structs.AllocClientStatusRunning
				if i == 0 {
					must.NoError(t, state.UpdateNodeStatus(structs.MsgTypeTestSetup, 1002, node.ID, tc.status, time.Now().UnixNano(), nil))
					alloc.ClientStatus = tc.client
					if tc.client == structs.AllocClientStatusUnknown {
						alloc.AppendState(structs.AllocStateFieldClientStatus, tc.client)
					}
				}
				allocs = append(allocs, alloc)
			}
			must.NoError(t, state.UpsertAllocs(structs.MsgTypeTestSetup, 1003, allocs))
			if tc.change != nil {
				next := job.Copy()
				tc.change(next)
				must.NoError(t, state.UpsertJob(structs.MsgTypeTestSetup, 1004, nil, next))
			}

			buf, err := structs.Encode(structs.ReconcileJobSummariesRequestType, structs.GenericRequest{})
			must.NoError(t, err)
			must.Nil(t, fsm.Apply(makeLog(buf)))
			summary, err := state.JobSummaryByID(nil, job.Namespace, job.ID)
			must.NoError(t, err)
			must.Eq(t, tc.want, summary.Summary["web"].Queued, must.Sprintf("%+v", summary.Summary["web"]))
		})
	}
}
