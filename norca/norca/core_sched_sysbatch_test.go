// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package norca

import (
	"math"
	"testing"

	"github.com/shoenig/test/must"

	"github.com/bacanoo-io/norca/norca/ci"
	"github.com/bacanoo-io/norca/norca/helper/testlog"
	"github.com/bacanoo-io/norca/norca/helper/uuid"
	"github.com/bacanoo-io/norca/norca/norca/mock"
	"github.com/bacanoo-io/norca/norca/norca/state"
	"github.com/bacanoo-io/norca/norca/norca/structs"
)

// The allocations of a sysbatch job tell on which nodes it ran. They are kept until it is
// finished: the job would run there again. Those of an older version are not needed.
func TestCoreScheduler_GCSysBatch(t *testing.T) {
	ci.Parallel(t)
	for _, tc := range []struct {
		name    string
		desired string
		version int  // versions of the job after that which the allocation was created for
		inPlace bool // the allocation was updated in place to the last one
		running bool // the job runs on another node
		gc      bool
	}{
		{"it runs on another node", structs.AllocDesiredStatusRun, 0, false, true, false},
		{"stopped, it runs on another node", structs.AllocDesiredStatusStop, 0, false, true, false},
		{"updated in place, it runs on another node", structs.AllocDesiredStatusRun, 1, true, true, false},
		{"of an older version", structs.AllocDesiredStatusRun, 1, false, true, true},
		{"finished", structs.AllocDesiredStatusRun, 0, false, false, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			store, index := state.TestStateStore(t), uint64(10)
			next := func() uint64 { index++; return index }
			job := mock.SystemBatchJob()
			must.NoError(t, store.UpsertJob(structs.MsgTypeTestSetup, next(), nil, job))
			eval := mock.Eval()
			eval.JobID, eval.Type, eval.Status = job.ID, job.Type, structs.EvalStatusComplete
			must.NoError(t, store.UpsertEvals(structs.MsgTypeTestSetup, next(), []*structs.Evaluation{eval}))
			upsert := func(evalID, status string) *structs.Allocation {
				a := mock.SysBatchAlloc()
				a.Job, a.JobID, a.EvalID, a.DesiredStatus, a.ClientStatus = job, job.ID, evalID, tc.desired, status
				must.NoError(t, store.UpsertAllocs(structs.MsgTypeTestSetup, next(), []*structs.Allocation{a}))
				return a
			}
			ended := upsert(eval.ID, structs.AllocClientStatusComplete)
			for range tc.version {
				job = job.Copy()
				job.Version++
				must.NoError(t, store.UpsertJob(structs.MsgTypeTestSetup, next(), nil, job))
			}
			if tc.inPlace {
				ended = ended.Copy()
				ended.Job = job
				must.NoError(t, store.UpsertAllocs(structs.MsgTypeTestSetup, next(), []*structs.Allocation{ended}))
			}
			if tc.running {
				tc.desired = structs.AllocDesiredStatusRun
				upsert(uuid.Generate(), structs.AllocClientStatusRunning)
			}
			snap, err := store.Snapshot()
			must.NoError(t, err)
			core := &CoreScheduler{snap: snap, logger: testlog.HCLogger(t)}
			gc, collected, err := core.gcEval(eval, math.MaxUint64, false)
			must.NoError(t, err)
			must.Eq(t, tc.gc, gc)
			must.Eq(t, tc.gc, len(collected) == 1)
		})
	}
}
