// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package scheduler

import (
	"fmt"
	"testing"
	"time"

	"github.com/shoenig/test/must"

	"github.com/bacanoo-io/norca/norca/helper/uuid"
	"github.com/bacanoo-io/norca/norca/norca/mock"
	"github.com/bacanoo-io/norca/norca/norca/structs"
)

// BenchmarkSystemSched_Evaluate is one evaluation of a system job with one small group on
// all nodes: of a new job, of a job for which there is nothing to do, of a new version that
// replaces all allocations at once, and of one that replaces them in rounds.
func BenchmarkSystemSched_Evaluate(b *testing.B) {
	for _, nodes := range []int{1000, 5000} {
		for _, what := range []string{"new", "nothing", "update", "rolling"} {
			b.Run(fmt.Sprintf("%s/nodes=%d", what, nodes), func(b *testing.B) {
				for b.Loop() {
					b.StopTimer()
					h, job := NewHarness(b), mock.SystemJob()
					job.Constraints = nil
					job.TaskGroups[0].Networks = nil
					job.TaskGroups[0].Tasks[0].Resources = &structs.Resources{CPU: 100, MemoryMB: 64}
					if what == "rolling" {
						job.Update = structs.UpdateStrategy{MaxParallel: 10, Stagger: 30 * time.Second}
					}
					must.NoError(b, h.State.UpsertJob(structs.MsgTypeTestSetup, h.NextIndex(), nil, job))
					var allocs []*structs.Allocation
					for range nodes {
						node := mock.Node()
						must.NoError(b, node.ComputeClass())
						must.NoError(b, h.State.UpsertNode(structs.MsgTypeTestSetup, h.NextIndex(), node))
						alloc := mock.AllocForNode(node)
						alloc.Job, alloc.JobID, alloc.Name = job, job.ID, structs.AllocName(job.Name, "web", 0)
						allocs = append(allocs, alloc)
					}
					if what != "new" {
						must.NoError(b, h.State.UpsertAllocs(structs.MsgTypeTestSetup, h.NextIndex(), allocs))
					}
					if what == "update" || what == "rolling" {
						job = job.Copy()
						job.TaskGroups[0].Tasks[0].Env = map[string]string{"version": "2"}
						must.NoError(b, h.State.UpsertJob(structs.MsgTypeTestSetup, h.NextIndex(), nil, job))
					}
					eval := &structs.Evaluation{
						ID: uuid.Generate(), Namespace: job.Namespace, Priority: job.Priority, Type: job.Type, JobID: job.ID,
						TriggeredBy: structs.EvalTriggerJobRegister, Status: structs.EvalStatusPending,
					}
					must.NoError(b, h.State.UpsertEvals(structs.MsgTypeTestSetup, h.NextIndex(), []*structs.Evaluation{eval}))
					b.StartTimer()
					must.NoError(b, h.Process(NewSystemScheduler, eval))
				}
			})
		}
	}
}
