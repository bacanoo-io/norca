// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package norca

import (
	"testing"
	"time"

	"github.com/bacanoo-io/norca/norca/ci"
	"github.com/bacanoo-io/norca/norca/helper/pointer"
	"github.com/bacanoo-io/norca/norca/norca/autoscaler"
	"github.com/bacanoo-io/norca/norca/norca/mock"
	"github.com/bacanoo-io/norca/norca/norca/structs"
	"github.com/shoenig/test/must"
	"github.com/shoenig/test/wait"
)

// setQuota writes the quota with a limit of the CPU, and a namespace with it.
func (w *waitServer) setQuota(name string, cpu int) {
	w.t.Helper()
	w.apply(structs.QuotaSpecUpsertRequestType, &structs.QuotaSpecUpsertRequest{Quotas: []*structs.QuotaSpec{{Name: name,
		Limits: []*structs.QuotaLimit{{Region: "global", RegionLimit: &structs.Resources{CPU: cpu}, Allocations: pointer.Of(50)}}}}})
	w.apply(structs.NamespaceUpsertRequestType, &structs.NamespaceUpsertRequest{Namespaces: []*structs.Namespace{{Name: name, Quota: name}}})
}

// cpuJob is a job in the namespace with one group for each CPU.
func cpuJob(name, namespace string, cpus ...int) *structs.Job {
	job := affJob(name)
	job.Namespace = namespace
	first := job.TaskGroups[0]
	job.TaskGroups = nil
	for i, cpu := range cpus {
		tg := first.Copy()
		tg.Name = string(rune('a' + i))
		tg.Tasks[0].Resources.CPU = cpu
		job.TaskGroups = append(job.TaskGroups, tg)
	}
	return job
}

// retried runs change and returns the evaluation once it was tried again and
// waits again.
func (w *waitServer) retried(change func()) *structs.Evaluation {
	w.t.Helper()
	w.blocked()
	before := w.s.blockedEvals.Evals()[0].SnapshotIndex
	change()
	var out *structs.Evaluation
	must.Wait(w.t, wait.InitialSuccess(
		wait.BoolFunc(func() bool {
			evals := w.s.blockedEvals.Evals()
			if len(evals) != 1 || evals[0].SnapshotIndex <= before {
				return false
			}
			out = evals[0]
			_, waiting := w.s.evalBroker.Outstanding(out.ID)
			return !waiting
		}),
		wait.Timeout(10*time.Second), wait.Gap(20*time.Millisecond)),
		must.Sprint("the evaluation was not tried again"))
	return out
}

// blockedCPU is the CPU that the blocked work asks new nodes for.
func (w *waitServer) blockedCPU() (cpu float64) {
	w.t.Helper()
	for _, u := range w.unplaced() {
		cpu += u.CPU * float64(u.Count)
	}
	return cpu
}

// unplaced is the blocked work that needs new nodes.
func (w *waitServer) unplaced() []autoscaler.Unplaced {
	w.t.Helper()
	snap, err := w.s.State().Snapshot()
	must.NoError(w.t, err)
	demand := collectBlocked(snap, w.s.blockedEvals.Evals())[[2]string{"dc1", "default"}]
	if demand == nil {
		return nil
	}
	return demand.unplaced
}

// A quota counts reserved cores with the MHz they have on a node. It can take a
// group on a slow node, which is full, and not on a fast one. The group waits for
// a node then, for the wake-up and for the demand of node scaling.
func TestBlockedEvals_CoresWaitForNode(t *testing.T) {
	ci.Parallel(t)

	w := newWaitServer(t)
	node := func(id, name string, cpu int64) {
		n := w.node.Copy()
		n.ID, n.Name = id, name
		n.NodeResources.Cpu = structs.NodeCpuResources{CpuShares: cpu, TotalCpuCores: 4, ReservableCpuCores: []uint16{0, 1, 2, 3}}
		n.ReservedResources = nil
		must.NoError(t, n.ComputeClass())
		testRegisterNode(t, w.s, n)
	}
	node(w.node.ID, "slow", 4000)
	node("11111111-0000-0000-0000-000000000000", "fast", 12000)
	w.setQuota("team", 5000)

	cores := func(name, namespace string, count int) *structs.Job {
		job := cpuJob(name, namespace, 0)
		job.TaskGroups[0].Tasks[0].Resources.Cores = count
		return job
	}
	filler := cores("filler", "default", 1)
	filler.Constraints = append(filler.Constraints, &structs.Constraint{LTarget: "${node.unique.name}", RTarget: "slow", Operand: "="})
	w.register(filler)
	w.placed(filler)
	w.register(cores("web", "team", 4))
	w.blocked()

	eval := w.s.blockedEvals.Evals()[0]
	must.SliceNotEmpty(t, eval.FailedTGAllocs["a"].QuotaExhausted)
	must.Eq(t, 1, eval.FailedTGAllocs["a"].NodesExhausted)
	must.True(t, waitsForNode(eval))
	unplaced := w.unplaced()
	must.Len(t, 1, unplaced)
	must.Eq(t, 4, unplaced[0].Cores)
}

// A blocked evaluation that is tried again waits for what stopped it this time,
// not for what stopped it first.
func TestBlockedEvals_TriedAgain(t *testing.T) {
	ci.Parallel(t)

	t.Run("quota, then a node", func(t *testing.T) {
		w := newWaitServer(t)
		w.setQuota("team", 100)
		filler := cpuJob("filler", "default", 3700)
		w.register(filler)
		w.placed(filler)
		w.register(cpuJob("web", "team", 500))
		w.blocked()
		must.Eq(t, 0, w.blockedCPU())

		eval := w.retried(func() { w.setQuota("team", 1000) })
		must.Eq(t, "", eval.QuotaLimitReached)
		must.Eq(t, 500, w.blockedCPU())
	})

	t.Run("a node, then the quota", func(t *testing.T) {
		w := newWaitServer(t)
		w.setQuota("team", 1000)
		filler := cpuJob("filler", "default", 3700)
		w.register(filler)
		w.placed(filler)
		w.register(cpuJob("web", "team", 500))
		w.blocked()
		must.Eq(t, 500, w.blockedCPU())

		w.setQuota("team", 100)
		eval := w.retried(func() {
			node := w.node.Copy()
			node.ID, node.Name = "11111111-0000-0000-0000-000000000000", "second"
			testRegisterNode(t, w.s, node)
		})
		must.Eq(t, "team", eval.QuotaLimitReached)
		must.Eq(t, 0, w.blockedCPU())
	})

	t.Run("two groups at the quota, then one at a node", func(t *testing.T) {
		w := newWaitServer(t)
		w.setQuota("team", 100)
		w.setQuota("other", 3800)
		filler := cpuJob("filler", "other", 3700)
		w.register(filler)
		w.placed(filler)
		web := cpuJob("web", "team", 500, 3000)
		w.register(web)
		eval := w.retried(func() { w.setQuota("team", 1000) })
		must.Eq(t, "team", eval.QuotaLimitReached)
		must.Eq(t, 500, w.blockedCPU())

		alloc := affLiveAllocs(t, w.s, filler)[0].Copy()
		must.NoError(t, w.s.RPC("Job.Deregister", &structs.JobDeregisterRequest{JobID: filler.ID,
			WriteRequest: structs.WriteRequest{Region: "global", Namespace: "other"}}, &structs.JobDeregisterResponse{}))
		alloc.ClientStatus = structs.AllocClientStatusComplete
		must.NoError(t, w.s.RPC("Node.UpdateAlloc", &structs.AllocUpdateRequest{Alloc: []*structs.Allocation{alloc},
			WriteRequest: structs.WriteRequest{Region: "global"}}, &structs.GenericResponse{}))
		w.placed(web)
	})
}

// An evaluation that is written while it is tried again is tracked by the write and
// then by the scheduler worker. It is no duplicate of itself, which the leader would
// cancel.
func TestBlockedEvals_NotItsOwnDuplicate(t *testing.T) {
	ci.Parallel(t)

	for _, escaped := range []bool{false, true} {
		blocked, _ := testBlockedEvals(t)
		eval := mock.BlockedEval()
		eval.EscapedComputedClass = escaped
		blocked.Block(eval)
		again := eval.Copy()
		blocked.Reblock(again, "token")

		must.SliceEmpty(t, blocked.GetDuplicates(time.Millisecond))
		stats := blocked.Stats()
		must.Eq(t, 1, stats.TotalBlocked)
		must.Eq(t, map[bool]int{true: 1}[escaped], stats.TotalEscaped)
		tracked := blocked.captured
		if escaped {
			tracked = blocked.escaped
		}
		must.Eq(t, "token", tracked[eval.ID].token)
		must.True(t, tracked[eval.ID].eval == again)
	}
}

// What a blocked evaluation waits for is stored when it changes, so a new leader
// knows it, and is not written while it stays.
func TestBlockedEvals_TriedAgainStored(t *testing.T) {
	ci.Parallel(t)

	w := newWaitServer(t)
	w.setQuota("team", 100)
	filler := cpuJob("filler", "default", 3700)
	w.register(filler)
	w.placed(filler)
	w.register(cpuJob("web", "team", 500))
	eval := w.retried(func() { w.setQuota("team", 1000) })

	stored := func() *structs.Evaluation {
		out, err := w.s.State().EvalByID(nil, eval.ID)
		must.NoError(t, err)
		return out
	}
	// The evaluation is not taken for a duplicate of itself.
	time.Sleep(300 * time.Millisecond)
	first := stored()
	must.Eq(t, structs.EvalStatusBlocked, first.Status, must.Sprint(first.StatusDescription))
	must.Eq(t, "", first.QuotaLimitReached)
	must.SliceEmpty(t, first.FailedTGAllocs["a"].QuotaExhausted)

	for i := range 3 {
		w.retried(func() {
			node := w.node.Copy()
			node.ID = "2222222" + string(rune('0'+i)) + "-0000-0000-0000-000000000000"
			node.NodeResources.Memory.MemoryMB = 300 // of which 256 are reserved
			must.NoError(t, node.ComputeClass())
			testRegisterNode(t, w.s, node)
		})
	}
	must.Eq(t, first.ModifyIndex, stored().ModifyIndex)
	must.Eq(t, structs.EvalStatusBlocked, stored().Status)
}
