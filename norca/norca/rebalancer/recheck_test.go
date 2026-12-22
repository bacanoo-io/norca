// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package rebalancer

import (
	"context"
	"errors"
	"testing"

	"github.com/bacanoo-io/norca/norca/ci"
	"github.com/bacanoo-io/norca/norca/norca/structs"
	"github.com/shoenig/test/must"
)

// recheckHarness is a harness with the fragmented unit n of default x dc1,
// whose candidate n-1 also runs n-a4, and the node o-1 of another pool. The
// controller is the leader's and change runs in the first check of the first
// simulation: after the state was read, before the drain starts.
func recheckHarness(t *testing.T, maxDrains int, change func(c *ctlHarness)) *ctlHarness {
	t.Helper()
	c := newCtlHarness(t)
	c.cfg.MaxConcurrentDrains = maxDrains
	job := c.fragmentedUnit("default", "dc1", "n", 1000)
	c.addAlloc("n-a4", "n-1", job, allocRes(10, 10))
	c.addNode("o-1", "other", "dc1")
	c.start()
	c.hookSimulation(func(check int32) {
		if check == 1 {
			change(c)
		}
	})
	c.r.SetLeader(true)
	return c
}

// storedJob returns the stored version of the job id.
func (c *ctlHarness) storedJob(id string) *structs.Job {
	c.t.Helper()
	job, err := c.store.JobByID(nil, structs.DefaultNamespace, id)
	must.NoError(c.t, err)
	must.NotNil(c.t, job)
	return job
}

// stopAlloc stops the allocation named name as its client reports it.
func (c *ctlHarness) stopAlloc(name string) {
	c.t.Helper()
	a, err := c.store.AllocByID(nil, uid(name))
	must.NoError(c.t, err)
	a = a.Copy()
	a.DesiredStatus, a.ClientStatus = structs.AllocDesiredStatusStop, structs.AllocClientStatusComplete
	must.NoError(c.t, c.store.UpsertAllocs(structs.MsgTypeTestSetup, c.next(), []*structs.Allocation{a}))
}

// TestStart_ChecksAgainBeforeTheWrite checks that a pass and a move look at the
// node, its allocations and the running drains once more right before the write:
// the checks of the scheduler take seconds, and the state goes on meanwhile.
func TestStart_ChecksAgainBeforeTheWrite(t *testing.T) {
	ci.Parallel(t)

	cases := []struct {
		name      string
		maxDrains int // 1 when not set
		change    func(c *ctlHarness)
		kind      SkipKind // "" when the drain starts
		reason    string
	}{
		{
			name: "a pinned allocation landed on the node",
			change: func(c *ctlHarness) {
				c.addAlloc("n-p", "n-1", c.addJob("job-p", hostVolume), allocRes(10, 10))
			},
			kind: KindStartChanged, reason: reasonStartChanged,
		},
		{
			name: "an allocation that could move landed on the node",
			change: func(c *ctlHarness) {
				c.addAlloc("n-p", "n-1", c.storedJob("job-n"), allocRes(10, 10))
			},
			kind: KindStartChanged, reason: reasonStartChanged,
		},
		{
			name:   "an allocation of the node stopped",
			change: func(c *ctlHarness) { c.stopAlloc("n-a4") },
			kind:   KindStartChanged, reason: reasonStartChanged,
		},
		{
			name: "a new version of the job",
			change: func(c *ctlHarness) {
				c.updateJob(c.storedJob("job-n"), func(j *structs.Job) { j.Priority++ })
			},
			kind: KindStartChanged, reason: reasonStartChanged,
		},
		{
			name:   "the node was protected",
			change: func(c *ctlHarness) { c.protect("n-1", true) },
			kind:   KindStartChanged, reason: reasonStartChanged,
		},
		{
			name:   "the node became ineligible",
			change: func(c *ctlHarness) { c.setEligibility("n-1", structs.NodeSchedulingIneligible) },
			kind:   KindStartChanged, reason: reasonStartChanged,
		},
		{
			name:   "the node started draining",
			change: func(c *ctlHarness) { c.operatorDrain("n-1", "ops", nil) },
			kind:   KindStartChanged, reason: reasonStartChanged,
		},
		{
			name: "the node is gone",
			change: func(c *ctlHarness) {
				must.NoError(c.t, c.store.DeleteNode(structs.MsgTypeTestSetup, c.next(), []string{uid("n-1")}))
			},
			kind: KindStartChanged, reason: reasonStartChanged,
		},
		{
			name:   "a node of another pool took the last slot",
			change: func(c *ctlHarness) { c.operatorDrain("o-1", "ops", nil) },
			kind:   KindMaxConcurrentDrains, reason: reasonMaxConcurrent,
		},
		{
			name:      "a node of the unit started draining",
			maxDrains: 2,
			change:    func(c *ctlHarness) { c.operatorDrain("n-2", "ops", nil) },
			kind:      KindUnitDraining, reason: unitDrainingReason(uid("n-2")),
		},
		{
			name: "changes elsewhere",
			change: func(c *ctlHarness) {
				c.stopAlloc("n-a3")
				c.addAlloc("o-a1", "o-1", c.addJob("job-o", hostVolume))
			},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name+"/pass", func(t *testing.T) {
			c := recheckHarness(t, max(tc.maxDrains, 1), tc.change)

			st := c.pass()

			must.Eq(t, "", st.LastError)
			must.Len(t, 1, st.Plans)
			if tc.kind == "" {
				must.Len(t, 1, c.applier.CallsOf("StartDrain"), must.Sprintf("skips: %+v", st.Skips))
				return
			}
			must.SliceEmpty(t, c.applier.Calls())
			must.SliceEmpty(t, c.pub.Of(structs.TypeRebalanceStarted))
			skip := skipNode(st, "n-1")
			must.Eq(t, tc.kind, skip.Kind)
			must.Eq(t, tc.reason, skip.Reason)
		})
		t.Run(tc.name+"/move", func(t *testing.T) {
			c := recheckHarness(t, max(tc.maxDrains, 1), tc.change)

			res := c.move("n-1")

			if tc.kind == "" {
				must.True(t, res.Started, must.Sprint(res.Refusal))
				must.Len(t, 1, c.applier.CallsOf("StartDrain"))
				return
			}
			must.SliceEmpty(t, c.applier.Calls())
			must.False(t, res.Started)
			must.Eq(t, string(tc.kind), res.RefusalKind)
			must.Eq(t, tc.reason, res.Refusal)
			must.SliceEmpty(t, c.pub.Of(structs.TypeRebalanceStarted))
			must.Len(t, 1, c.pub.Of(structs.TypeRebalanceSkipped))
		})
	}
}

// TestStart_MoveSkipsTheCooldownAgain checks that the check before the write of
// a move leaves out what a move skips: the cooldown and
// max_candidate_utilization.
func TestStart_MoveSkipsTheCooldownAgain(t *testing.T) {
	ci.Parallel(t)

	c := newCtlHarness(t)
	c.cfg.MaxCandidateUtilization = 0.01
	c.fragmentedUnit("default", "dc1", "n", 1000)
	c.operatorDrain("n-1", "ops", nil)
	c.completeDrain("n-1")
	c.setEligibility("n-1", structs.NodeSchedulingEligible)
	c.leader()

	res := c.move("n-1")

	must.True(t, res.Started, must.Sprint(res.Refusal))
}

// TestStart_SnapshotFails checks that a drain whose last check cannot read the
// state does not start.
func TestStart_SnapshotFails(t *testing.T) {
	ci.Parallel(t)

	unavailable := errors.New("snapshot unavailable")
	fail := func(c *ctlHarness) { c.snapshotErr.Store(&unavailable) }

	t.Run("pass", func(t *testing.T) {
		c := recheckHarness(t, 1, fail)
		snap, err := c.store.Snapshot()
		must.NoError(t, err)

		st, err := c.r.Reconcile(context.Background(), snap)

		must.ErrorIs(t, err, unavailable)
		must.SliceEmpty(t, c.applier.Calls())
		must.Len(t, 1, st.Plans)
		must.StrContains(t, st.LastError, "snapshot unavailable")
	})

	t.Run("move", func(t *testing.T) {
		c := recheckHarness(t, 1, fail)

		_, err := c.r.Move(context.Background(), MoveRequest{NodeID: uid("n-1"), RequestedBy: "acc-1"})

		must.ErrorIs(t, err, unavailable)
		must.SliceEmpty(t, c.applier.Calls())
	})
}
