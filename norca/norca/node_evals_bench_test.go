// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package norca

import (
	"fmt"
	"testing"

	"github.com/shoenig/test/must"

	"github.com/bacanoo-io/norca/norca/norca/mock"
	"github.com/bacanoo-io/norca/norca/norca/state"
	"github.com/bacanoo-io/norca/norca/norca/structs"
)

// BenchmarkNode_NodeEvals measures the evaluations of a node that joins a region with many
// sysbatch jobs: finished ones, which get none, and ones that are not, which get one each.
func BenchmarkNode_NodeEvals(b *testing.B) {
	for _, finished := range []bool{true, false} {
		for _, jobs := range []int{100, 1000, 10000} {
			b.Run(fmt.Sprintf("finished=%t/jobs=%d", finished, jobs), func(b *testing.B) {
				store := state.TestStateStore(b)
				for i := range jobs {
					job := mock.SystemBatchJob()
					job.ID = fmt.Sprintf("job-%d", i) // the random ones are too short for so many
					must.NoError(b, store.UpsertJob(structs.MsgTypeTestSetup, uint64(10+2*i), nil, job))
					if finished {
						alloc := mock.SysBatchAlloc()
						alloc.Job, alloc.JobID, alloc.ClientStatus = job, job.ID, structs.AllocClientStatusComplete
						must.NoError(b, store.UpsertAllocs(structs.MsgTypeTestSetup, uint64(11+2*i), []*structs.Allocation{alloc}))
					}
				}
				snap, err := store.Snapshot()
				must.NoError(b, err)
				node, endpoint := mock.Node(), new(Node)
				for b.Loop() {
					evals, err := endpoint.nodeEvals(snap, node)
					must.NoError(b, err)
					must.Eq(b, !finished, len(evals) == jobs)
				}
			})
		}
	}
}
