// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package norca

import (
	"context"
	"fmt"
	"math/rand"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/shoenig/test/must"

	"github.com/bacanoo-io/norca/norca/ci"
	"github.com/bacanoo-io/norca/norca/helper/uuid"
	"github.com/bacanoo-io/norca/norca/norca/mock"
	"github.com/bacanoo-io/norca/norca/norca/state"
	"github.com/bacanoo-io/norca/norca/norca/structs"
)

// planLoad is a load for the plan applier: schedulers that plan at the same time,
// and other entries of the log between their plans.
type planLoad struct {
	nodes      int
	capacity   int64 // MHz of a node; an allocation takes 600
	schedulers int
	idle       time.Duration // at most, before a scheduler starts again
	think      time.Duration // from the snapshot of a scheduler to its plan
	perPlan    int           // nodes that get an allocation from one plan
	writers    int           // others that write into the log all the time
	replace    bool          // each plan frees what the one before it of the scheduler took
	plans      int64
}

// planLoadResult is what a load gave.
type planLoadResult struct {
	perSecond  float64
	refused    int64 // nodes of plans that were refused
	overbooked int64 // plans after which one of their nodes had more than its capacity
	stale      int64 // refusals whose index did not show the scheduler a reason
	failed     int64 // plans that ended with an error
}

// run brings the load on the plan applier of the rig. Each round of its Raft takes
// the given time.
func (l planLoad) run(t *testing.T, round time.Duration) planLoadResult {
	r := newOverlapRig(t)
	nodes := make([]string, l.nodes)
	for i := range nodes {
		node := mock.Node()
		node.NodeResources.Cpu.CpuShares = l.capacity
		node.NodeResources.Memory.MemoryMB = 1 << 20
		node.ReservedResources = nil
		nodes[i] = node.ID
		r.write(structs.NodeRegisterRequestType, &structs.NodeRegisterRequest{Node: node})
	}
	r.slow.l.Lock()
	r.slow.round = round
	r.slow.l.Unlock()

	used := func(snap *state.StateSnapshot, nodeID string) (mhz int64) {
		allocs, err := snap.AllocsByNode(nil, nodeID)
		must.NoError(t, err)
		for _, a := range allocs {
			if !a.ClientTerminalStatus() {
				mhz += a.AllocatedResources.Comparable().Flattened.Cpu.CpuShares
			}
		}
		return mhz
	}

	var result planLoadResult
	var started, refused, overbooked, stale, failed atomic.Int64
	schedule := func(rng *rand.Rand) {
		first, eval := r.alloc()
		var placed []*structs.Allocation
		refresh := uint64(0)
		for started.Add(1) <= l.plans {
			time.Sleep(time.Duration(rng.Int63n(int64(l.idle) + 1)))
			ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			snap, err := r.srv.State().SnapshotMinIndex(ctx, refresh)
			cancel()
			if err != nil {
				t.Errorf("no snapshot of index %d: %v", refresh, err)
				return
			}
			index, _ := snap.LatestIndex()
			time.Sleep(l.think)

			plan := r.plan(first, eval.ID, index)
			plan.NodeAllocation = map[string][]*structs.Allocation{}
			if l.replace {
				for _, a := range placed {
					// "lost": the room is free without a report of the client
					plan.AppendStoppedAlloc(a, "replaced", structs.AllocClientStatusLost, "")
				}
			}
			for _, i := range rng.Perm(len(nodes)) {
				if len(plan.NodeAllocation) == l.perPlan {
					break
				}
				if used(snap, nodes[i])+600 > l.capacity {
					continue
				}
				a := first.Copy()
				a.ID, a.Name, a.NodeID = uuid.Generate(), fmt.Sprintf("%s.g[%d]", a.JobID, len(plan.NodeAllocation)), nodes[i]
				plan.NodeAllocation[nodes[i]] = []*structs.Allocation{a}
			}
			if plan.IsNoOp() {
				refresh = index + 1
				continue
			}
			res, err := r.enqueue(plan).Wait()
			if err != nil {
				failed.Add(1)
				continue
			}
			refresh = res.RefreshIndex
			for nodeID := range res.NodeUpdate {
				placed = slices.DeleteFunc(placed, func(a *structs.Allocation) bool { return a.NodeID == nodeID })
			}
			for _, allocs := range res.NodeAllocation {
				placed = append(placed, allocs...)
			}

			// What the scheduler sees next, and whether that is allowed
			ctx, cancel = context.WithTimeout(context.Background(), 10*time.Second)
			snap, err = r.srv.State().SnapshotMinIndex(ctx, max(refresh, res.AllocIndex))
			cancel()
			if err != nil {
				t.Errorf("no snapshot of the answer: %v", err)
				return
			}
			over := false
			for nodeID := range res.NodeAllocation {
				over = over || used(snap, nodeID) > l.capacity
			}
			if over {
				overbooked.Add(1)
			}
			for _, nodeID := range res.RejectedNodes {
				refused.Add(1)
				if used(snap, nodeID)+600 <= l.capacity {
					stale.Add(1)
				}
			}
		}
	}

	stop := make(chan struct{})
	var writers, schedulers sync.WaitGroup
	for range l.writers {
		_, eval := r.alloc()
		writers.Go(func() {
			for {
				select {
				case <-stop:
					return
				default:
				}
				_, _, _ = r.srv.raftApply(structs.EvalUpdateRequestType, &structs.EvalUpdateRequest{Evals: []*structs.Evaluation{eval}})
			}
		})
	}
	start := time.Now()
	for i := range l.schedulers {
		schedulers.Go(func() { schedule(rand.New(rand.NewSource(int64(i)))) })
	}
	schedulers.Wait()
	result.perSecond = float64(l.plans) / time.Since(start).Seconds()
	close(stop)
	writers.Wait()
	result.refused, result.overbooked, result.stale, result.failed = refused.Load(), overbooked.Load(), stale.Load(), failed.Load()
	return result
}

// TestPlanApply_Load runs many plans while others write into the log too. Whatever the
// order: no node gets more than it has, no plan ends with an error, and a scheduler
// whose plan was refused finds the reason in the state that it is told to refresh to.
// The log has the plans per second.
func TestPlanApply_Load(t *testing.T) {
	ci.Parallel(t)
	const round = 5 * time.Millisecond
	cases := []struct {
		name string
		load planLoad
	}{
		// Hardly any conflict: how fast the applier is
		{"plans only", planLoad{nodes: 300, capacity: 1 << 30, schedulers: 8, think: 20 * time.Millisecond, perPlan: 10, plans: 200}},
		{"other writes", planLoad{nodes: 300, capacity: 1 << 30, schedulers: 8, perPlan: 10, writers: 8, plans: 200}},
		// Few places for many schedulers
		{"few nodes", planLoad{nodes: 6, capacity: 1000, schedulers: 6, idle: 40 * time.Millisecond, perPlan: 1, writers: 8, plans: 500, replace: true}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			res := tc.load.run(t, round)
			t.Logf("LOAD %-14s %6.0f plans/s, %d nodes refused, %d of them without a reason in the state, %d plans overbooked a node, %d errors",
				tc.name, res.perSecond, res.refused, res.stale, res.overbooked, res.failed)
			must.Eq(t, 0, res.overbooked, must.Sprint("plans that overbooked a node"))
			must.Eq(t, 0, res.stale, must.Sprint("refusals without a reason in the state"))
			must.Eq(t, 0, res.failed, must.Sprint("plans with an error"))
		})
	}
}
