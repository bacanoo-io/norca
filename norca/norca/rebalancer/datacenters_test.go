// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package rebalancer

import (
	"context"
	"errors"
	"maps"
	"sync/atomic"
	"testing"
	"time"

	"github.com/bacanoo-io/norca/norca/ci"
	"github.com/bacanoo-io/norca/norca/helper/pointer"
	"github.com/bacanoo-io/norca/norca/norca/structs"
	memdb "github.com/hashicorp/go-memdb"
	"github.com/shoenig/test/must"
)

// replace stores the allocation name on the node named nodeName as the
// replacement of the allocation prev, created at the time of the clock.
func (c *ctlHarness) replace(prev, name, nodeName string, job *structs.Job) {
	c.t.Helper()
	c.addAlloc(name, nodeName, job, func(a *structs.Allocation) {
		a.PreviousAllocation = uid(prev)
		a.CreateTime = c.clock.Now().UnixNano()
	})
	old, err := c.store.AllocByID(nil, uid(prev))
	must.NoError(c.t, err)
	must.Eq(c.t, uid(name), old.NextAllocation)
}

// mark marks the allocation name for migration, as the drainer does.
func (c *ctlHarness) mark(name string) {
	c.t.Helper()
	must.NoError(c.t, c.store.UpdateAllocsDesiredTransitions(structs.MsgTypeTestSetup, c.next(),
		map[string]*structs.DesiredTransition{uid(name): {Migrate: pointer.Of(true)}}, nil))
}

// movedUnit stores the node d-1 of dc1 with the allocation d-a1, whose drain by
// the rebalancer started at the time of the clock and marked it, and the nodes
// d-2 of dc1 and e-1 of dc2. They are in a pool of their own.
func (c *ctlHarness) movedUnit() *structs.Job {
	c.t.Helper()
	c.addNode("d-1", "moved", "dc1")
	c.addNode("d-2", "moved", "dc1")
	c.addNode("e-1", "moved", "dc2")
	job := c.addJob("job-d", func(j *structs.Job) { j.NodePool, j.Datacenters = "moved", []string{"dc1", "dc2"} })
	c.addAlloc("d-a1", "d-1", job)
	c.operatorDrain("d-1", structs.RebalancerAccessorID, ownDrainMeta)
	c.mark("d-a1")
	return job
}

// changeOf returns the change of the allocation prev of d-1 to next on e-1.
func changeOf(prev, next string) DatacenterChange {
	return DatacenterChange{
		AllocID: uid(prev), Namespace: structs.DefaultNamespace, JobID: "job-d", Group: "web",
		NodeID: uid("d-1"), NodeName: "d-1", Datacenter: "dc1",
		ReplacementAllocID: uid(next), ReplacementNodeID: uid("e-1"), ReplacementNodeName: "e-1", ReplacementDatacenter: "dc2",
	}
}

func TestDatacenterChanges(t *testing.T) {
	ci.Parallel(t)

	changed := []DatacenterChange{changeOf("d-a1", "e-b1")}
	for _, tc := range []struct {
		name string
		run  func(c *ctlHarness, job *structs.Job)
		want []DatacenterChange
	}{
		{name: "no replacement yet", run: func(*ctlHarness, *structs.Job) {}},
		{name: "same datacenter", run: func(c *ctlHarness, job *structs.Job) {
			c.replace("d-a1", "d-b1", "d-2", job)
		}},
		{name: "another datacenter", want: changed, run: func(c *ctlHarness, job *structs.Job) {
			c.advance(time.Minute)
			c.replace("d-a1", "e-b1", "e-1", job)
		}},
		{name: "at the start of the drain", want: changed, run: func(c *ctlHarness, job *structs.Job) {
			c.replace("d-a1", "e-b1", "e-1", job)
		}},
		{name: "replaced before the drain", run: func(c *ctlHarness, job *structs.Job) {
			c.advance(-time.Second)
			c.replace("d-a1", "e-b1", "e-1", job)
			c.advance(time.Second)
		}},
		{name: "an operator took the drain over", run: func(c *ctlHarness, job *structs.Job) {
			c.replace("d-a1", "e-b1", "e-1", job)
			c.operatorDrain("d-1", "operator-1", nil)
		}},
		{name: "a running drain of two hours", want: changed, run: func(c *ctlHarness, job *structs.Job) {
			c.replace("d-a1", "e-b1", "e-1", job)
			c.advance(2 * time.Hour)
		}},
		{name: "ended 59 minutes ago", want: changed, run: func(c *ctlHarness, job *structs.Job) {
			c.advance(2 * time.Hour)
			c.replace("d-a1", "e-b1", "e-1", job)
			c.completeDrain("d-1")
			c.advance(59 * time.Minute)
		}},
		{name: "ended an hour ago", run: func(c *ctlHarness, job *structs.Job) {
			c.replace("d-a1", "e-b1", "e-1", job)
			c.completeDrain("d-1")
			c.advance(time.Hour)
		}},
		{name: "ended 61 minutes ago", run: func(c *ctlHarness, job *structs.Job) {
			c.replace("d-a1", "e-b1", "e-1", job)
			c.completeDrain("d-1")
			c.advance(61 * time.Minute)
		}},
		{name: "canceled drain", want: changed, run: func(c *ctlHarness, job *structs.Job) {
			c.replace("d-a1", "e-b1", "e-1", job)
			meta := maps.Clone(ownDrainMeta)
			meta[structs.DrainMetaRebalanceCancelReason] = "slow"
			must.NoError(c.t, c.applier.CancelDrain(uid("d-1"), meta))
			c.advance(59 * time.Minute)
		}},
		{name: "placed after the drain ended", run: func(c *ctlHarness, job *structs.Job) {
			c.completeDrain("d-1")
			c.setEligibility("d-1", structs.NodeSchedulingEligible)
			c.advance(10 * time.Minute)
			c.addAlloc("d-a2", "d-1", job)
			c.advance(10 * time.Minute)
			c.replace("d-a2", "e-b2", "e-1", job)
		}},
		{name: "not reached by a canceled drain", want: changed, run: func(c *ctlHarness, job *structs.Job) {
			c.addAlloc("d-a2", "d-1", job)
			c.replace("d-a1", "e-b1", "e-1", job)
			must.NoError(c.t, c.applier.CancelDrain(uid("d-1"), maps.Clone(ownDrainMeta)))
			c.advance(10 * time.Minute)
			c.replace("d-a2", "e-b2", "e-1", job)
		}},
		{name: "replacement collected", run: func(c *ctlHarness, job *structs.Job) {
			c.replace("d-a1", "e-b1", "e-1", job)
			must.NoError(c.t, c.store.DeleteEval(c.next(), nil, []string{uid("e-b1")}, false))
		}},
		{name: "node of the replacement collected", run: func(c *ctlHarness, job *structs.Job) {
			c.replace("d-a1", "e-b1", "e-1", job)
			must.NoError(c.t, c.store.DeleteNode(structs.MsgTypeTestSetup, c.next(), []string{uid("e-1")}))
		}},
		{name: "the replacement moved back later", want: changed, run: func(c *ctlHarness, job *structs.Job) {
			c.replace("d-a1", "e-b1", "e-1", job)
			c.advance(time.Minute)
			c.replace("e-b1", "d-c1", "d-2", job)
		}},
		{name: "the replacement left the datacenter later", run: func(c *ctlHarness, job *structs.Job) {
			c.replace("d-a1", "d-b1", "d-2", job)
			c.advance(time.Minute)
			c.replace("d-b1", "e-c1", "e-1", job)
		}},
		{
			name: "by allocation", want: []DatacenterChange{changeOf("d-a1", "e-b1"), changeOf("d-a2", "e-b2")},
			run: func(c *ctlHarness, job *structs.Job) {
				c.addAlloc("d-a2", "d-1", job)
				c.mark("d-a2")
				c.replace("d-a2", "e-b2", "e-1", job)
				c.replace("d-a1", "e-b1", "e-1", job)
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := newCtlHarness(t)
			job := c.movedUnit()
			tc.run(c, job)
			nodes, err := (&viewBuilder{s: c.store}).readNodes()
			must.NoError(t, err)

			got, err := datacenterChanges(c.store, nodes, c.clock.Now(), time.Hour)

			must.NoError(t, err)
			must.Eq(t, tc.want, got)
		})
	}
}

// TestDatacenterChanges_OperatorDrain checks a drain an operator started.
func TestDatacenterChanges_OperatorDrain(t *testing.T) {
	ci.Parallel(t)

	c := newCtlHarness(t)
	c.addNode("d-1", "moved", "dc1")
	c.addNode("e-1", "moved", "dc2")
	job := c.addJob("job-d")
	c.addAlloc("d-a1", "d-1", job)
	c.operatorDrain("d-1", "operator-1", map[string]string{"why": "disk"})
	c.mark("d-a1")
	c.replace("d-a1", "e-b1", "e-1", job)

	got, err := datacenterChanges(c.store, []*structs.Node{c.node("d-1")}, c.clock.Now(), time.Hour)

	must.NoError(t, err)
	must.SliceEmpty(t, got)
}

// TestDatacenterChanges_LeavesOutMoves checks that an allocation an operator
// moved to another datacenter is not the doing of the drain of its node, also
// when the drain marked it after the move did.
func TestDatacenterChanges_LeavesOutMoves(t *testing.T) {
	ci.Parallel(t)

	c := newCtlHarness(t)
	job := c.movedUnit()
	c.addAlloc("d-a2", "d-1", job)
	moved, err := c.store.EvictAlloc(structs.MsgTypeTestSetup, c.next(), &structs.AllocEvictRequest{
		AllocID: uid("d-a2"),
		Move: &structs.AllocMoveTarget{
			Datacenter:     "dc2",
			JobCreateIndex: job.CreateIndex, JobModifyIndex: job.JobModifyIndex, JobVersion: job.Version,
		},
	})
	must.NoError(t, err)
	must.True(t, moved)
	c.mark("d-a2")
	c.replace("d-a1", "e-b1", "e-1", job)
	c.replace("d-a2", "e-b2", "e-1", job)

	got, err := datacenterChanges(c.store, []*structs.Node{c.node("d-1")}, c.clock.Now(), time.Hour)

	must.NoError(t, err)
	must.Eq(t, []DatacenterChange{changeOf("d-a1", "e-b1")}, got)
}

// failingAlloc is a StateReader whose AllocByID fails.
type failingAlloc struct{ StateReader }

func (failingAlloc) AllocByID(memdb.WatchSet, string) (*structs.Allocation, error) {
	return nil, errors.New("allocs unavailable")
}

func TestDatacenterChanges_ReadError(t *testing.T) {
	ci.Parallel(t)

	c := newCtlHarness(t)
	job := c.movedUnit()
	c.replace("d-a1", "e-b1", "e-1", job)

	_, err := datacenterChanges(failingAlloc{c.store}, []*structs.Node{c.node("d-1")}, c.clock.Now(), time.Hour)

	must.ErrorContains(t, err, "allocs unavailable")
}

// TestReconcile_DatacenterChangedOnce checks that a change is published once,
// with every field, stays in the status, and is published again by a new loop.
func TestReconcile_DatacenterChangedOnce(t *testing.T) {
	ci.Parallel(t)

	for name, dryRun := range map[string]bool{"active": false, "dry run": true} {
		t.Run(name, func(t *testing.T) {
			c := newCtlHarness(t)
			c.cfg.Interval = time.Hour
			c.cfg.DryRun = dryRun
			job := c.movedUnit()
			c.replace("d-a1", "e-b1", "e-1", job)
			r := c.leader()
			changed := func() []*structs.RebalanceEvent {
				defer c.pub.Reset()
				return c.pub.Of(structs.TypeRebalanceDatacenterChanged)
			}
			want := &structs.RebalanceEvent{
				Time: c.clock.Now(), NodePool: "moved", Datacenter: "dc1", NodeID: uid("d-1"), NodeName: "d-1",
				Scope:  ScopeDatacenter,
				Allocs: []string{uid("d-a1")}, ReplacementAllocID: uid("e-b1"),
				ReplacementNodeID: uid("e-1"), ReplacementDatacenter: "dc2",
				Reason: "the replacement of allocation " + uid("d-a1") + " runs in datacenter dc2, not dc1",
				DryRun: dryRun,
			}
			listed := []DatacenterChange{changeOf("d-a1", "e-b1")}

			st := c.pass()
			must.Eq(t, listed, st.DatacenterChanges)
			events := changed()
			must.Eq(t, []*structs.RebalanceEvent{want}, events)
			must.Eq(t, uid("d-1"), events[0].EventKey())
			for range 2 {
				must.Eq(t, listed, c.pass().DatacenterChanges)
				must.SliceEmpty(t, changed())
			}

			// Another allocation of the same node is new, the first is not.
			c.addAlloc("d-a2", "d-1", job)
			c.mark("d-a2")
			c.replace("d-a2", "e-b2", "e-1", job)
			must.Len(t, 2, c.pass().DatacenterChanges)
			events = changed()
			must.Len(t, 1, events)
			must.Eq(t, []string{uid("d-a2")}, events[0].Allocs)

			r.SetLeader(false)
			r.SetLeader(true)
			must.Len(t, 2, c.pass().DatacenterChanges)
			must.Len(t, 2, changed())
			must.Len(t, 2, r.Report("s").LastPass.DatacenterChanges)

			c.completeDrain("d-1")
			c.advance(2 * time.Hour)
			must.SliceEmpty(t, c.pass().DatacenterChanges)
			must.SliceEmpty(t, changed())
		})
	}
}

// TestReconcile_DatacenterChangedLongInterval checks that a change is reported
// by a pass that comes more than an hour after the drain ended, as the one
// before it could not see the change.
func TestReconcile_DatacenterChangedLongInterval(t *testing.T) {
	ci.Parallel(t)

	c := newCtlHarness(t)
	c.cfg.Interval = 2 * time.Hour
	job := c.movedUnit()
	c.start()
	must.SliceEmpty(t, c.pass().DatacenterChanges)
	c.advance(5 * time.Minute)
	c.replace("d-a1", "e-b1", "e-1", job)
	c.completeDrain("d-1")

	c.advance(115 * time.Minute)
	must.Eq(t, []DatacenterChange{changeOf("d-a1", "e-b1")}, c.pass().DatacenterChanges)
	must.Len(t, 1, c.pub.Of(structs.TypeRebalanceDatacenterChanged))

	c.advance(125 * time.Minute)
	must.SliceEmpty(t, c.pass().DatacenterChanges, must.Sprint("two intervals after the end"))
}

func TestDatacenterChangeWindow(t *testing.T) {
	ci.Parallel(t)

	for interval, want := range map[time.Duration]time.Duration{
		time.Minute:      time.Hour,
		30 * time.Minute: time.Hour,
		31 * time.Minute: 62 * time.Minute,
		2 * time.Hour:    4 * time.Hour,
	} {
		must.Eq(t, want, datacenterChangeWindow(interval), must.Sprint(interval))
	}
}

// TestReconcile_DatacenterChangedOfMove checks that the drain of a manual move
// is reported like one of the loop.
func TestReconcile_DatacenterChangedOfMove(t *testing.T) {
	ci.Parallel(t)

	c := offHarness(t, time.Hour)
	c.addNode("e-1", "default", "dc2")
	waitStopped(t, c.leader())
	must.True(t, c.move("n-1").Started)
	must.Eq(t, "acc-1", c.node("n-1").LastDrain.Meta[structs.DrainMetaRebalanceRequestedBy])
	c.mark("n-a1")
	c.replace("n-a1", "e-b1", "e-1", c.storedJob("job-n"))

	st := c.pass()

	must.Len(t, 1, st.DatacenterChanges)
	must.Eq(t, uid("n-a1"), st.DatacenterChanges[0].AllocID)
	events := c.pub.Of(structs.TypeRebalanceDatacenterChanged)
	must.Len(t, 1, events)
	must.Eq(t, uid("n-1"), events[0].NodeID)
}

// TestReconcile_DatacenterChangedCanceled checks that a pass whose context is
// canceled while it publishes publishes no further change.
func TestReconcile_DatacenterChangedCanceled(t *testing.T) {
	ci.Parallel(t)

	c := newCtlHarness(t)
	job := c.movedUnit()
	c.addAlloc("d-a2", "d-1", job)
	c.mark("d-a2")
	c.replace("d-a1", "e-b1", "e-1", job)
	c.replace("d-a2", "e-b2", "e-1", job)
	c.start()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	c.pub.hook = func(string, *structs.RebalanceEvent) { cancel() }
	snap, err := c.store.Snapshot()
	must.NoError(t, err)

	_, err = c.r.Reconcile(ctx, snap)

	must.NoError(t, err)
	must.Len(t, 1, c.pub.All())
}

// TestReconcile_DatacenterChangedSupervising checks that the rebalancer off
// reports a change in the pass that restores its last drain, after which its
// loop stops.
func TestReconcile_DatacenterChangedSupervising(t *testing.T) {
	ci.Parallel(t)

	c := newCtlHarness(t)
	c.cfg.Enabled = false
	job := c.movedUnit()
	c.advance(time.Minute)
	c.replace("d-a1", "e-b1", "e-1", job)
	c.completeDrain("d-1")
	c.start()
	snap, err := c.store.Snapshot()
	must.NoError(t, err)

	st, work, err := c.r.reconcilePass(context.Background(), snap, true)

	must.NoError(t, err)
	must.False(t, work, must.Sprint("the loop stops after this pass"))
	must.True(t, st.Supervising)
	must.Len(t, 1, c.pub.Of(structs.TypeRebalanceRestored))
	must.Len(t, 1, c.pub.Of(structs.TypeRebalanceDatacenterChanged))
	must.Eq(t, []DatacenterChange{changeOf("d-a1", "e-b1")}, st.DatacenterChanges)
}

// TestLoopPass_StoppedReportsNoDatacenterChange checks that a pass a move
// stopped while it planned publishes no change and remembers none, and that the
// pass that follows publishes it once.
func TestLoopPass_StoppedReportsNoDatacenterChange(t *testing.T) {
	ci.Parallel(t)

	c := loopHarness(t, nil)
	c.protect("a-1", true)
	c.protect("b-1", true)
	job := c.movedUnit()
	c.start()
	before := c.pass()
	must.SliceEmpty(t, before.DatacenterChanges)
	c.protect("a-1", false)
	c.protect("b-1", false)
	c.replace("d-a1", "e-b1", "e-1", job)
	c.pub.Reset()

	var done <-chan moveResult
	c.hookSimulation(func(int32) {
		if done == nil {
			done = c.moveWaits(context.Background(), "a-2")
		}
	})
	var atMove atomic.Bool
	c.afterSnapshot = func(int32) {
		// Only the snapshot of the move, the first one after the stop: the move
		// holds the lock.
		if done == nil || atMove.Swap(true) {
			return
		}
		must.SliceEmpty(t, c.pub.Of(structs.TypeRebalanceDatacenterChanged))
		must.MapEmpty(t, c.r.prevChanges)
		must.Eq(t, before, c.r.Status())
	}
	c.r.l.Lock()
	c.r.leader = true
	c.r.l.Unlock()

	c.r.loopPass(context.Background())

	must.NoError(t, c.ended(done).err)
	must.True(t, atMove.Load())
	must.Len(t, 1, c.pub.Of(structs.TypeRebalanceDatacenterChanged))
	must.Eq(t, []DatacenterChange{changeOf("d-a1", "e-b1")}, c.r.Status().DatacenterChanges)

	c.r.loopPass(context.Background())
	must.Len(t, 1, c.pub.Of(structs.TypeRebalanceDatacenterChanged))
}
