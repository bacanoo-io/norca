// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package norca

import (
	"os"
	"testing"
	"time"

	"github.com/shoenig/test/must"

	"github.com/bacanoo-io/norca/norca/helper/pointer"
	"github.com/bacanoo-io/norca/norca/norca/mock"
	"github.com/bacanoo-io/norca/norca/norca/structs"
)

// Two servers with the same state apply the same log entry at different times: another clock, a
// slow follower, or a server that reads its log again after a restart. They must come to the
// same state.
func TestFSM_ReconcileSummaries_TwoServers(t *testing.T) {
	if os.Getenv("NORCA_REVIEW_RED") == "" {
		t.Skip("open finding SR6-025")
	}
	for name, status := range map[string]string{
		"max_client_disconnect ends": structs.AllocClientStatusUnknown,
		"a reschedule delay ends":    structs.AllocClientStatusFailed,
	} {
		t.Run(name, func(t *testing.T) {
			job, node := mock.Job(), mock.Node()
			tg := job.TaskGroups[0]
			tg.Count, tg.Networks, tg.Update, tg.Tasks[0].Services = 1, nil, nil, nil
			tg.ReschedulePolicy = &structs.ReschedulePolicy{Unlimited: true, Delay: 2 * time.Second, DelayFunction: "constant"}
			tg.MaxClientDisconnect = pointer.Of(2 * time.Second)
			alloc := mock.Alloc()
			alloc.Job, alloc.JobID, alloc.NodeID, alloc.Name = job, job.ID, node.ID, structs.AllocName(job.ID, "web", 0)
			alloc.ClientStatus = status
			alloc.TaskStates = map[string]*structs.TaskState{"web": {State: structs.TaskStateDead, Failed: true, FinishedAt: time.Now()}}
			if status == structs.AllocClientStatusUnknown {
				alloc.TaskStates = nil
				alloc.AppendState(structs.AllocStateFieldClientStatus, status)
			}
			nodeStatus := structs.NodeStatusReady
			if status == structs.AllocClientStatusUnknown {
				nodeStatus = structs.NodeStatusDisconnected
			}
			at := time.Now().UnixNano()

			servers := []*nomadFSM{testFSM(t), testFSM(t)}
			for _, fsm := range servers {
				state := fsm.State()
				must.NoError(t, state.UpsertNode(structs.MsgTypeTestSetup, 1000, node.Copy()))
				must.NoError(t, state.UpdateNodeStatus(structs.MsgTypeTestSetup, 1001, node.ID, nodeStatus, at, nil))
				must.NoError(t, state.UpsertJob(structs.MsgTypeTestSetup, 1002, nil, job.Copy()))
				must.NoError(t, state.UpsertAllocs(structs.MsgTypeTestSetup, 1003, []*structs.Allocation{alloc.Copy()}))
			}
			buf, err := structs.Encode(structs.ReconcileJobSummariesRequestType, structs.GenericRequest{})
			must.NoError(t, err)
			var queued []int
			for i, fsm := range servers {
				if i == 1 {
					time.Sleep(3 * time.Second)
				}
				must.Nil(t, fsm.Apply(makeLog(buf)))
				summary, err := fsm.State().JobSummaryByID(nil, job.Namespace, job.ID)
				must.NoError(t, err)
				queued = append(queued, summary.Summary["web"].Queued)
			}
			must.Eq(t, queued[0], queued[1], must.Sprintf("queued on the two servers: %v", queued))
		})
	}
}
