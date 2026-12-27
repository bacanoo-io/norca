// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package rebalancer

import (
	"testing"
	"time"

	"github.com/shoenig/test/must"

	"github.com/bacanoo-io/norca/norca/ci"
	"github.com/bacanoo-io/norca/norca/norca/state"
	"github.com/bacanoo-io/norca/norca/norca/structs"
)

// clientStops drains the node named name as its client does when it shuts down.
func (c *ctlHarness) clientStops(name string) {
	c.t.Helper()
	c.operatorDrain(name, structs.SelfDrainAccessor(uid(name)), map[string]string{"message": "shutting down"})
}

// clientStarts registers the node named name as its client does when it starts.
func (c *ctlHarness) clientStarts(name string) {
	c.t.Helper()
	must.NoError(c.t, c.store.UpsertNode(structs.MsgTypeTestSetup, c.next(), c.node(name).Copy(), state.NodeUpsertWithClientStarted()))
}

// TestReconcile_ClientShutsDown checks the restore of a node whose client drains
// it for its own shutdown while the rebalance drain runs, or before its restore.
func TestReconcile_ClientShutsDown(t *testing.T) {
	ci.Parallel(t)

	stopsAfter := func(c *ctlHarness) {
		c.completeDrain("n-1")
		c.clientStops("n-1")
		c.completeDrain("n-1")
	}
	stopsDuring := func(c *ctlHarness) {
		c.clientStops("n-1")
		c.completeDrain("n-1")
	}
	setStatus := func(c *ctlHarness, status string) {
		must.NoError(c.t, c.store.UpdateNodeStatus(structs.MsgTypeTestSetup, c.next(), uid("n-1"), status, c.clock.Now().Unix(), nil))
	}

	for _, tc := range []struct {
		name       string
		afterDrain string
		stops      func(c *ctlHarness)
		away       func(c *ctlHarness) // while the client is away
		want       string              // the eligibility after the client is back
	}{
		{name: "after the drain", stops: stopsAfter, want: structs.NodeSchedulingEligible},
		{name: "during the drain", stops: stopsDuring, want: structs.NodeSchedulingEligible},
		{name: "again before the restore", stops: func(c *ctlHarness) {
			stopsAfter(c)
			c.clientStarts("n-1")
			c.clientStops("n-1")
			c.completeDrain("n-1")
		}, want: structs.NodeSchedulingEligible},
		{name: "again during its own drain", stops: func(c *ctlHarness) {
			c.clientStops("n-1")
			c.clientStarts("n-1")
			c.clientStops("n-1")
			c.completeDrain("n-1")
		}, want: structs.NodeSchedulingEligible},
		{name: "the node goes down", stops: stopsAfter, away: func(c *ctlHarness) {
			setStatus(c, structs.NodeStatusDown)
		}, want: structs.NodeSchedulingEligible},
		{name: "after_drain is ineligible", afterDrain: AfterDrainIneligible, stops: stopsAfter,
			want: structs.NodeSchedulingIneligible},
		{name: "an operator marks the node ineligible", stops: stopsAfter, away: func(c *ctlHarness) {
			c.setEligibility("n-1", structs.NodeSchedulingIneligible)
		}, want: structs.NodeSchedulingIneligible},
		{name: "an operator drains the node", stops: stopsAfter, away: func(c *ctlHarness) {
			c.operatorDrain("n-1", "ops", nil)
			c.completeDrain("n-1")
		}, want: structs.NodeSchedulingIneligible},
		{name: "an operator takes the drain of the client over", stops: func(c *ctlHarness) {
			c.clientStops("n-1")
			c.operatorDrain("n-1", "ops", nil)
			c.completeDrain("n-1")
		}, want: structs.NodeSchedulingIneligible},
		{name: "an operator took the rebalance drain over", stops: func(c *ctlHarness) {
			c.operatorDrain("n-1", "ops", nil)
			c.clientStops("n-1")
			c.completeDrain("n-1")
		}, want: structs.NodeSchedulingIneligible},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := newCtlHarness(t)
			c.cfg.AfterDrain = AfterDrainEligible
			if tc.afterDrain != "" {
				c.cfg.AfterDrain = tc.afterDrain
			}
			c.fragmentedUnit("default", "dc1", "n", 1000)
			c.start()
			c.pass()
			must.Len(t, 1, c.applier.CallsOf("StartDrain"))

			tc.stops(c)
			if tc.away != nil {
				tc.away(c)
			}
			for range 3 {
				c.advance(time.Minute)
				c.pass()
				must.Eq(t, structs.NodeSchedulingIneligible, c.node("n-1").SchedulingEligibility, must.Sprint("the client is away"))
			}

			c.clientStarts("n-1")
			setStatus(c, structs.NodeStatusReady)
			c.pass()

			must.Eq(t, tc.want, c.node("n-1").SchedulingEligibility)
			restored := c.pub.Of(structs.TypeRebalanceRestored)
			if tc.want == structs.NodeSchedulingIneligible {
				must.SliceEmpty(t, restored)
				return
			}
			must.Len(t, 1, restored)
			must.Eq(t, uid("n-1"), restored[0].NodeID)
			must.Eq(t, c.cfg.Scope, restored[0].Scope)
			st := c.pass()
			must.Len(t, 1, c.applier.CallsOf("MarkEligible"))
			must.Eq(t, []Cooldown{{NodeID: uid("n-1"), NodeName: "n-1", Until: viewNow.Add(c.cfg.NodeCooldown),
				DrainBy: structs.SelfDrainAccessor(uid("n-1"))}}, st.Cooldowns, must.Sprint("counts from the rebalance drain"))
		})
	}
}

// TestReconcile_ClientBackDuringItsDrain checks that a node whose client is back
// is restored only when the drain of the shutdown is over.
func TestReconcile_ClientBackDuringItsDrain(t *testing.T) {
	ci.Parallel(t)

	c := newCtlHarness(t)
	c.fragmentedUnit("default", "dc1", "n", 1000)
	c.start()
	c.pass()
	c.clientStops("n-1")
	c.clientStarts("n-1")

	c.pass()
	must.SliceEmpty(t, c.applier.CallsOf("MarkEligible"))

	c.completeDrain("n-1")
	c.pass()
	must.Eq(t, structs.NodeSchedulingEligible, c.node("n-1").SchedulingEligibility)
}

// TestReconcile_ClientAwaySkip checks what the status says while the restore of
// a node waits for its client, and that a disabled rebalancer waits too.
func TestReconcile_ClientAwaySkip(t *testing.T) {
	ci.Parallel(t)

	c := newCtlHarness(t)
	c.fragmentedUnit("default", "dc1", "n", 1000)
	c.start()
	c.pass()
	c.clientStops("n-1")
	work, err := OwnWork(c.store, c.cfg)
	must.NoError(t, err)
	must.True(t, work, must.Sprint("the drain of the client runs"))
	c.completeDrain("n-1")

	st := c.pass()

	must.Eq(t, KindRestoreClientAway, skipNode(st, "n-1").Kind)
	must.Eq(t, structs.RebalanceRestoreReasonClientAway, skipNode(st, "n-1").Reason)
	work, err = OwnWork(c.store, c.cfg)
	must.NoError(t, err)
	must.True(t, work, must.Sprint("the client is away"))
}
