// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package scheduler

import (
	"testing"

	"github.com/shoenig/test/must"

	"github.com/bacanoo-io/norca/norca/ci"
	"github.com/bacanoo-io/norca/norca/helper/testlog"
	"github.com/bacanoo-io/norca/norca/helper/uuid"
	"github.com/bacanoo-io/norca/norca/norca/mock"
	"github.com/bacanoo-io/norca/norca/norca/structs"
)

// TestScheduler_InvalidReservedPortOfOneNode asserts a registered node with a
// reserved port of 65536 takes no allocation, and that the evaluation still
// places on the other nodes.
func TestScheduler_InvalidReservedPortOfOneNode(t *testing.T) {
	ci.Parallel(t)

	cases := []struct {
		name    string
		job     func() *structs.Job
		factory Factory
		want    int
	}{
		{name: "service", job: mock.Job, factory: NewServiceScheduler, want: 2},
		{name: "batch", job: mock.BatchJob, factory: NewBatchScheduler, want: 2},
		{name: "system", job: mock.SystemJob, factory: NewSystemScheduler, want: 2},
		{name: "sysbatch", job: mock.SystemBatchJob, factory: NewSysBatchScheduler, want: 2},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			h := NewHarness(t)
			bad := mock.Node()
			bad.ReservedResources.Networks.ReservedHostPorts = "22,65536"
			nodes := []*structs.Node{bad, mock.Node(), mock.Node()}
			for _, n := range nodes {
				must.NoError(t, h.State.UpsertNode(structs.MsgTypeTestSetup, h.NextIndex(), n))
			}

			job := tc.job()
			if job.Type == structs.JobTypeService || job.Type == structs.JobTypeBatch {
				job.TaskGroups[0].Count = 2
			}
			must.NoError(t, h.State.UpsertJob(structs.MsgTypeTestSetup, h.NextIndex(), nil, job))

			eval := &structs.Evaluation{
				Namespace:   job.Namespace,
				ID:          uuid.Generate(),
				Priority:    job.Priority,
				Type:        job.Type,
				TriggeredBy: structs.EvalTriggerJobRegister,
				JobID:       job.ID,
				Status:      structs.EvalStatusPending,
			}
			must.NoError(t, h.State.UpsertEvals(structs.MsgTypeTestSetup, h.NextIndex(), []*structs.Evaluation{eval}))

			// The harness fails the test for the event of the invalid
			// node, so the scheduler gets its own channel.
			events := make(chan any, 64)
			sched := tc.factory(testlog.HCLogger(t), events, h.Snapshot(), h)
			must.NoError(t, sched.Process(eval))
			h.AssertEvalStatus(t, structs.EvalStatusComplete)

			allocs, err := h.State.AllocsByJob(nil, job.Namespace, job.ID, false)
			must.NoError(t, err)
			must.Len(t, tc.want, allocs)
			for _, a := range allocs {
				must.NotEq(t, bad.ID, a.NodeID)
			}
		})
	}
}
