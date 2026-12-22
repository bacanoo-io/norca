// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package norca

import (
	"fmt"
	"math"
	"testing"

	"github.com/bacanoo-io/norca/norca/ci"
	"github.com/bacanoo-io/norca/norca/helper/pointer"
	"github.com/bacanoo-io/norca/norca/helper/testlog"
	"github.com/bacanoo-io/norca/norca/helper/uuid"
	"github.com/bacanoo-io/norca/norca/norca/mock"
	"github.com/bacanoo-io/norca/norca/norca/structs"
	"github.com/bacanoo-io/norca/norca/testutil"
	"github.com/shoenig/test/must"
)

func TestFSM_QuotaSpecs(t *testing.T) {
	ci.Parallel(t)
	fsm := testFSM(t)

	q := mockQuotaSpec()
	q.Canonicalize()
	q.SetHash()

	// Sent with the ignore flag, as the RPC endpoint does
	buf, err := structs.Encode(structs.QuotaSpecUpsertRequestType|structs.IgnoreUnknownTypeFlag,
		structs.QuotaSpecUpsertRequest{Quotas: []*structs.QuotaSpec{q}})
	must.NoError(t, err)
	must.Nil(t, fsm.Apply(makeLog(buf)))

	out, err := fsm.State().QuotaSpecByName(nil, q.Name)
	must.NoError(t, err)
	must.NotNil(t, out)

	// allocQuota resolves the quota through the alloc's namespace
	ns := mock.Namespace()
	ns.Quota = q.Name
	must.NoError(t, fsm.State().UpsertNamespaces(10, []*structs.Namespace{ns}))
	job := mock.Job()
	job.Namespace = ns.Name
	must.NoError(t, fsm.State().UpsertJob(structs.MsgTypeTestSetup, 11, nil, job))
	alloc := mock.Alloc()
	alloc.Namespace = ns.Name
	alloc.Job = job
	alloc.JobID = job.ID
	must.NoError(t, fsm.State().UpsertAllocs(structs.MsgTypeTestSetup, 12, []*structs.Allocation{alloc}))

	quota, err := fsm.allocQuota(alloc.ID)
	must.NoError(t, err)
	must.Eq(t, q.Name, quota)
	quota, err = fsm.allocQuota(uuid.Generate())
	must.NoError(t, err)
	must.Eq(t, "", quota)

	// Snapshot and restore keep specs and usage
	fsm2 := testSnapshotRestore(t, fsm)
	out2, err := fsm2.State().QuotaSpecByName(nil, q.Name)
	must.NoError(t, err)
	must.Eq(t, out, out2)
	usage, err := fsm2.State().QuotaUsageByName(nil, q.Name)
	must.NoError(t, err)
	must.Eq(t, int64(1), usage.RegionUsage("global").UsageResources().Allocations)

	// Delete fails while in use
	buf, err = structs.Encode(structs.QuotaSpecDeleteRequestType|structs.IgnoreUnknownTypeFlag,
		structs.QuotaSpecDeleteRequest{Names: []string{q.Name}})
	must.NoError(t, err)
	resp := fsm.Apply(makeLog(buf))
	must.NotNil(t, resp)
	must.ErrorContains(t, resp.(error), "in use")
}

// TestFSM_QuotaUsage_RepairedByRestore: a usage in a snapshot that is not the
// sum of the allocations in it, as one that wrapped below zero, is counted
// again. Kept as it is, it would stay wrong for ever: later writes only add
// to it and subtract from it.
func TestFSM_QuotaUsage_RepairedByRestore(t *testing.T) {
	ci.Parallel(t)
	fsm := testFSM(t)

	q := mockQuotaSpec()
	q.Canonicalize()
	q.SetHash()
	must.NoError(t, fsm.State().UpsertQuotaSpecs(structs.MsgTypeTestSetup, 9, []*structs.QuotaSpec{q}))
	ns := mock.Namespace()
	ns.Quota = q.Name
	must.NoError(t, fsm.State().UpsertNamespaces(10, []*structs.Namespace{ns}))
	job := mock.Job()
	job.Namespace = ns.Name
	must.NoError(t, fsm.State().UpsertJob(structs.MsgTypeTestSetup, 11, nil, job))
	alloc := mock.Alloc()
	alloc.Namespace, alloc.Job, alloc.JobID = ns.Name, job, job.ID
	must.NoError(t, fsm.State().UpsertAllocs(structs.MsgTypeTestSetup, 12, []*structs.Allocation{alloc}))

	right, err := fsm.State().QuotaUsageByName(nil, q.Name)
	must.NoError(t, err)
	want := structs.AllocQuotaResources(alloc)
	must.Eq(t, want, right.RegionUsage("global").UsageResources())

	// A right usage is restored as it is.
	restored, err := testSnapshotRestore(t, fsm).State().QuotaUsageByName(nil, q.Name)
	must.NoError(t, err)
	must.Eq(t, right, restored)

	// Two tasks of 2^62 MHz were added to it.
	wrong := right.Copy()
	wrong.RegionUsage("global").SetUsageResources(want.Add(structs.QuotaResources{CPU: math.MinInt64}))
	restore, err := fsm.State().Restore()
	must.NoError(t, err)
	must.NoError(t, restore.QuotaUsageRestore(wrong))
	must.NoError(t, restore.Commit())

	restored, err = testSnapshotRestore(t, fsm).State().QuotaUsageByName(nil, q.Name)
	must.NoError(t, err)
	must.Eq(t, right, restored)
}

func TestPlanApply_EvaluatePlanQuota(t *testing.T) {
	ci.Parallel(t)
	fsm := testFSM(t)
	state := fsm.State()

	q := mockQuotaSpec()
	q.Limits[0].RegionLimit = &structs.Resources{CPU: 1000}
	q.Limits[0].Allocations = pointer.Of(2)
	q.Canonicalize()
	q.SetHash()
	must.NoError(t, state.UpsertQuotaSpecs(structs.MsgTypeTestSetup, 10, []*structs.QuotaSpec{q}))

	ns := mock.Namespace()
	ns.Quota = q.Name
	must.NoError(t, state.UpsertNamespaces(11, []*structs.Namespace{ns}))

	job := mock.Job()
	job.Namespace = ns.Name
	must.NoError(t, state.UpsertJob(structs.MsgTypeTestSetup, 12, nil, job))

	newAlloc := func() *structs.Allocation {
		a := mock.Alloc()
		a.Namespace = ns.Name
		a.Job = job
		a.JobID = job.ID
		return a
	}
	existing := newAlloc()
	must.NoError(t, state.UpsertAllocs(structs.MsgTypeTestSetup, 13, []*structs.Allocation{existing}))

	snap, err := state.Snapshot()
	must.NoError(t, err)

	// One more 500 MHz allocation fits
	plan := &structs.Plan{
		Job:            job,
		NodeAllocation: map[string][]*structs.Allocation{"n1": {newAlloc()}},
	}
	over, err := evaluatePlanQuota(snap, plan)
	must.NoError(t, err)
	must.False(t, over)

	// Two do not
	plan.NodeAllocation["n1"] = append(plan.NodeAllocation["n1"], newAlloc())
	dims, err := planQuotaViolations(snap, plan)
	must.NoError(t, err)
	must.Eq(t, []string{"cpu exhausted (1500 > 1000)", "allocations exhausted (3 > 2)"}, dims)

	// Unless the existing allocation is stopped by the same plan
	stopped := existing.Copy()
	stopped.DesiredStatus = structs.AllocDesiredStatusStop
	plan.NodeUpdate = map[string][]*structs.Allocation{"n1": {stopped}}
	over, err = evaluatePlanQuota(snap, plan)
	must.NoError(t, err)
	must.False(t, over)

	// Jobs in namespaces without a quota are never rejected
	other := mock.Job()
	over, err = evaluatePlanQuota(snap, &structs.Plan{
		Job:            other,
		NodeAllocation: map[string][]*structs.Allocation{"n1": {mock.Alloc(), mock.Alloc(), mock.Alloc()}},
	})
	must.NoError(t, err)
	must.False(t, over)
}

// A plan that is applied in part is checked against the quota for the part
// that is applied: a node that is refused takes the stops of the plan on it
// with it, and what is left may add to the quota.
func TestPlanApply_EvaluatePlan_QuotaOfPartialCommit(t *testing.T) {
	ci.Parallel(t)
	fsm := testFSM(t)
	state := fsm.State()

	q := mockQuotaSpec()
	q.Limits[0].RegionLimit = nil
	q.Limits[0].Allocations = pointer.Of(2)
	q.Canonicalize()
	q.SetHash()
	must.NoError(t, state.UpsertQuotaSpecs(structs.MsgTypeTestSetup, 10, []*structs.QuotaSpec{q}))

	ns := mock.Namespace()
	ns.Quota = q.Name
	must.NoError(t, state.UpsertNamespaces(11, []*structs.Namespace{ns}))

	job := mock.Job()
	job.Namespace = ns.Name
	must.NoError(t, state.UpsertJob(structs.MsgTypeTestSetup, 12, nil, job))

	full, other := mock.Node(), mock.Node()
	must.NoError(t, state.UpsertNode(structs.MsgTypeTestSetup, 13, full))
	must.NoError(t, state.UpsertNode(structs.MsgTypeTestSetup, 14, other))

	newAlloc := func(node *structs.Node) *structs.Allocation {
		a := mock.Alloc()
		a.Namespace = ns.Name
		a.Job = job
		a.JobID = job.ID
		a.NodeID = node.ID
		return a
	}

	// The quota is full: two allocations run on the first node.
	a1, a2 := newAlloc(full), newAlloc(full)
	must.NoError(t, state.UpsertAllocs(structs.MsgTypeTestSetup, 15, []*structs.Allocation{a1, a2}))
	snap, err := state.Snapshot()
	must.NoError(t, err)

	stop := func(a *structs.Allocation) *structs.Allocation {
		s := a.Copy()
		s.DesiredStatus = structs.AllocDesiredStatusStop
		return s
	}
	// The plan stops both and places two: one that does not fit its node,
	// and one on the other node. As a whole it adds nothing to the quota.
	tooBig := newAlloc(full)
	tooBig.AllocatedResources = structs.NodeResourcesToAllocatedResources(full.NodeResources)
	tooBig.AllocatedResources.Tasks["web"].Cpu.CpuShares *= 2
	placed := newAlloc(other)
	plan := &structs.Plan{
		Job:        job,
		NodeUpdate: map[string][]*structs.Allocation{full.ID: {stop(a1), stop(a2)}},
		NodeAllocation: map[string][]*structs.Allocation{
			full.ID:  {tooBig},
			other.ID: {placed},
		},
	}
	over, err := evaluatePlanQuota(snap, plan)
	must.NoError(t, err)
	must.False(t, over)

	pool := NewEvaluatePool(workerPoolSize, workerPoolBufferSize)
	defer pool.Shutdown()
	result, err := evaluatePlan(pool, snap, plan, testlog.HCLogger(t))
	must.NoError(t, err)
	must.NotNil(t, result)

	// The first node is refused with its stops. The placement on the other
	// node alone would be the third allocation of the quota: nothing of
	// the plan is applied.
	must.NonZero(t, result.RefreshIndex)
	must.MapEmpty(t, result.NodeAllocation)
	must.MapEmpty(t, result.NodeUpdate)
	// The node counts for the tracker of rejected nodes
	must.Eq(t, []string{full.ID}, result.RejectedNodes)
}

// The refresh index of a plan that is over its quota covers the binding of a
// namespace to a quota.
func TestPlanApply_RefreshIndex_NamespaceQuota(t *testing.T) {
	ci.Parallel(t)
	fsm := testFSM(t)
	state := fsm.State()

	q := mockQuotaSpec()
	q.Canonicalize()
	q.SetHash()
	must.NoError(t, state.UpsertQuotaSpecs(structs.MsgTypeTestSetup, 10, []*structs.QuotaSpec{q}))
	ns := mock.Namespace()
	must.NoError(t, state.UpsertNamespaces(11, []*structs.Namespace{ns}))

	bound := ns.Copy()
	bound.Quota = q.Name
	must.NoError(t, state.UpsertNamespaces(20, []*structs.Namespace{bound}))

	snap, err := state.Snapshot()
	must.NoError(t, err)
	index, err := refreshIndex(snap)
	must.NoError(t, err)
	must.Eq(t, 20, index)
}

// An allocation that is deleted with its evaluation while it is not terminal
// gives its quota back: the evaluations that wait for the quota are woken.
func TestFSM_DeleteEval_UnblocksQuota(t *testing.T) {
	ci.Parallel(t)
	fsm := testFSM(t)
	fsm.blockedEvals.SetEnabled(true)
	state := fsm.State()

	q := mockQuotaSpec()
	q.Canonicalize()
	q.SetHash()
	must.NoError(t, state.UpsertQuotaSpecs(structs.MsgTypeTestSetup, 10, []*structs.QuotaSpec{q}))
	ns := mock.Namespace()
	ns.Quota = q.Name
	must.NoError(t, state.UpsertNamespaces(11, []*structs.Namespace{ns}))

	job := mock.Job()
	job.Namespace = ns.Name
	must.NoError(t, state.UpsertJob(structs.MsgTypeTestSetup, 12, nil, job))
	eval := mock.Eval()
	eval.Namespace = ns.Name
	eval.JobID = job.ID
	must.NoError(t, state.UpsertEvals(structs.MsgTypeTestSetup, 13, []*structs.Evaluation{eval}))
	alloc := mock.Alloc()
	alloc.Namespace = ns.Name
	alloc.Job = job
	alloc.JobID = job.ID
	alloc.EvalID = eval.ID
	must.NoError(t, state.UpsertAllocs(structs.MsgTypeTestSetup, 14, []*structs.Allocation{alloc}))

	// An evaluation of another job waits for the quota.
	waiting := mock.BlockedEval()
	waiting.Status = structs.EvalStatusBlocked
	waiting.QuotaLimitReached = q.Name
	fsm.blockedEvals.Block(waiting)
	must.Eq(t, 1, fsm.blockedEvals.Stats().TotalBlocked)

	buf, err := structs.Encode(structs.EvalDeleteRequestType, structs.EvalReapRequest{
		Evals:  []string{eval.ID},
		Allocs: []string{alloc.ID},
	})
	must.NoError(t, err)
	must.Nil(t, fsm.Apply(makeLog(buf)))

	out, err := state.AllocByID(nil, alloc.ID)
	must.NoError(t, err)
	must.Nil(t, out)

	testutil.WaitForResult(func() (bool, error) {
		if n := fsm.blockedEvals.Stats().TotalBlocked; n != 0 {
			return false, fmt.Errorf("blocked evaluations: %d", n)
		}
		return true, nil
	}, func(err error) { must.NoError(t, err) })
}
