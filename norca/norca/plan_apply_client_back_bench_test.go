// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package norca

import (
	"maps"
	"testing"
	"time"

	log "github.com/hashicorp/go-hclog"
	"github.com/shoenig/test/must"

	"github.com/bacanoo-io/norca/norca/helper/pointer"
	"github.com/bacanoo-io/norca/norca/helper/uuid"
	"github.com/bacanoo-io/norca/norca/norca/mock"
	"github.com/bacanoo-io/norca/norca/norca/state"
	"github.com/bacanoo-io/norca/norca/norca/structs"
)

// BenchmarkPlanApply_Lost measures the check of a plan in a region of 10,000 nodes, and the write
// of its result: 1,000 nodes went down at once with 10 allocations each, which the plan makes
// lost. "place" is a plan that places one allocation on each of 1,000 nodes.
func BenchmarkPlanApply_Lost(b *testing.B) {
	const nodes, down, perNode = 10_000, 1000, 10
	for _, name := range []string{"lost", "lost with stop_after_client_disconnect", "place"} {
		b.Run(name, func(b *testing.B) {
			store := state.TestStateStore(b)
			job := mock.Job()
			job.TaskGroups[0].Networks = nil
			if name == "lost with stop_after_client_disconnect" {
				job.TaskGroups[0].StopAfterClientDisconnect = pointer.Of(time.Minute)
			}
			must.NoError(b, store.UpsertJob(structs.MsgTypeTestSetup, 10, nil, job))
			plan := &structs.Plan{Job: job, SnapshotIndex: 100_000,
				NodeUpdate: map[string][]*structs.Allocation{}, NodeAllocation: map[string][]*structs.Allocation{}}
			var allocs []*structs.Allocation
			for i := range nodes {
				node := mock.Node()
				if i < down && name != "place" {
					node.Status = structs.NodeStatusDown
				}
				must.NoError(b, store.UpsertNode(structs.MsgTypeTestSetup, uint64(100+i), node))
				if i >= down {
					continue
				}
				for j := range perNode {
					alloc := mock.Alloc()
					alloc.Job, alloc.JobID, alloc.NodeID, alloc.DeploymentID = job, job.ID, node.ID, ""
					alloc.Name = structs.AllocName(job.ID, alloc.TaskGroup, uint(i*perNode+j))
					alloc.AllocatedResources.Tasks["web"].Networks = nil
					alloc.AllocatedResources.Shared.Networks, alloc.AllocatedResources.Shared.Ports = nil, nil
					alloc.ClientStatus = structs.AllocClientStatusPending
					if name == "place" {
						alloc.ID = uuid.Generate()
						plan.NodeAllocation[node.ID] = []*structs.Allocation{alloc}
						break
					}
					allocs = append(allocs, alloc)
					plan.NodeUpdate[node.ID] = append(plan.NodeUpdate[node.ID], &structs.Allocation{ID: alloc.ID,
						DesiredDescription: "lost", ClientStatus: structs.AllocClientStatusLost})
				}
			}
			must.NoError(b, store.UpsertAllocs(structs.MsgTypeTestSetup, 99_999, allocs))
			snap, err := store.Snapshot()
			must.NoError(b, err)
			pool := NewEvaluatePool(4, workerPoolBufferSize)
			defer pool.Shutdown()

			var result *structs.PlanResult
			b.Run("check", func(b *testing.B) {
				b.ReportAllocs()
				for b.Loop() {
					again := *plan
					again.NodeUpdate = maps.Clone(plan.NodeUpdate)
					result, err = evaluatePlan(pool, snap, &again, log.NewNullLogger())
					must.NoError(b, err)
				}
			})
			must.Zero(b, result.RefreshIndex, must.Sprint(result.RejectedNodes))

			b.Run("write", func(b *testing.B) {
				b.ReportAllocs()
				now := time.Now().UnixNano()
				for b.Loop() {
					req := &structs.ApplyPlanResultsRequest{AllocUpdateRequest: structs.AllocUpdateRequest{Job: job}, UpdatedAt: now}
					for _, stops := range result.NodeUpdate {
						for _, stop := range stops {
							req.AllocsStopped = append(req.AllocsStopped, normalizeStoppedAlloc(stop, now))
						}
					}
					for _, places := range result.NodeAllocation {
						req.AllocsUpdated = append(req.AllocsUpdated, places[0].CopySkipJob())
					}
					into, err := store.Snapshot()
					must.NoError(b, err)
					must.NoError(b, into.UpsertPlanResults(structs.ApplyPlanResultsRequestType, 200_000, req))
				}
			})
		})
	}
}
