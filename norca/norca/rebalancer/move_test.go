// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package rebalancer

import (
	"context"
	"errors"
	"fmt"
	"regexp"
	"sync/atomic"
	"testing"
	"time"

	"github.com/bacanoo-io/norca/norca/ci"
	"github.com/bacanoo-io/norca/norca/norca/structs"
	"github.com/shoenig/test/must"
)

// leader builds the controller and makes it the leader's.
func (c *ctlHarness) leader() *Rebalancer {
	c.t.Helper()
	r := c.start()
	r.SetLeader(true)
	return r
}

// move asks for a manual move of the node named name by acc-1.
func (c *ctlHarness) move(name string, mut ...func(*MoveRequest)) *structs.RebalancerMoveResult {
	c.t.Helper()
	req := MoveRequest{NodeID: uid(name), RequestedBy: "acc-1"}
	for _, m := range mut {
		m(&req)
	}
	res, err := c.r.Move(context.Background(), req)
	must.NoError(c.t, err)
	must.NotNil(c.t, res)
	return res
}

func TestMove_Refusals(t *testing.T) {
	ci.Parallel(t)

	cases := []struct {
		name  string
		setup func(c *ctlHarness)
		kind  SkipKind
		text  func() string
	}{
		{
			name: "not ready",
			setup: func(c *ctlHarness) {
				c.addNode("d-1", "default", "dc1", func(n *structs.Node) { n.Status = structs.NodeStatusDown })
			},
			kind: KindNodeNotReady,
			text: func() string { return "node is down, not ready" },
		},
		{
			name:  "draining",
			setup: func(c *ctlHarness) { c.operatorDrain("n-1", "ops", nil) },
			kind:  KindNodeDraining,
			text:  func() string { return "node is draining" },
		},
		{
			name:  "ineligible",
			setup: func(c *ctlHarness) { c.setEligibility("n-1", structs.NodeSchedulingIneligible) },
			kind:  KindNodeIneligible,
			text:  func() string { return "node is ineligible" },
		},
		{
			name:  "dry_run in the configuration",
			setup: func(c *ctlHarness) { c.cfg.DryRun = true },
			kind:  KindDryRunConfig,
			text: func() string {
				return "the rebalancer runs with dry_run = true, so it would neither supervise nor restore the drain: use -dry-run"
			},
		},
		{
			name:  "protected",
			setup: func(c *ctlHarness) { c.protect("n-1", true) },
			kind:  KindProtected,
			text:  func() string { return "not a candidate: protected" },
		},
		{
			name: "pinned",
			setup: func(c *ctlHarness) {
				c.addAlloc("n-p", "n-1", c.addJob("job-p", hostVolume), allocRes(10, 10))
			},
			kind: KindPinned,
			text: func() string {
				return fmt.Sprintf("not a candidate: allocation %s of default/job-p group web is pinned: host volumes", uid("n-p"))
			},
		},
		{
			name: "not opted in",
			setup: func(c *ctlHarness) {
				job := c.addJob("job-o", func(j *structs.Job) {
					j.Datacenters = []string{"dc1"}
					j.TaskGroups[0].Migrate.Rebalance = false
				})
				c.addAlloc("n-o", "n-1", job, allocRes(10, 10))
			},
			kind: KindNotOptedIn,
			text: func() string {
				return fmt.Sprintf("not a candidate: allocation %s of default/job-o group web does not allow rebalancing", uid("n-o"))
			},
		},
		{
			name: "blocked group",
			setup: func(c *ctlHarness) {
				job := c.addJob("job-b")
				c.addAlloc("n-b", "n-1", job, allocRes(10, 10))
				c.blocked(job, "web")
			},
			kind: KindBlockedGroup,
			text: func() string {
				return "not a candidate: group default/job-b/web is blocked: its replacement would not be tried"
			},
		},
		{
			name: "max_concurrent_drains with an operator drain elsewhere",
			setup: func(c *ctlHarness) {
				c.addNode("o-1", "other", "dc2")
				c.operatorDrain("o-1", "ops", nil)
			},
			kind: KindMaxConcurrentDrains,
			text: func() string { return "max_concurrent_drains reached" },
		},
		{
			name: "unit draining",
			setup: func(c *ctlHarness) {
				c.cfg.MaxConcurrentDrains = 2
				c.operatorDrain("n-3", "ops", nil)
			},
			kind: KindUnitDraining,
			text: func() string { return fmt.Sprintf("node %s of the unit is draining", uid("n-3")) },
		},
		{
			name: "no fit",
			setup: func(c *ctlHarness) {
				// Two nodes only: min_pool_nodes is a unit skip, which a
				// move ignores. n-2 has no room for the allocation of n-1.
				c.addNode("n-1", "small", "dc3")
				c.addNode("n-2", "small", "dc3")
				job := c.addJob("job-f", func(j *structs.Job) { j.NodePool, j.Datacenters = "small", []string{"dc3"} })
				c.addAlloc("f-1", "n-1", job, allocRes(1000, 500))
				c.addAlloc("f-2", "n-2", job, allocRes(3000, 500))
			},
			kind: KindNoFit,
			text: func() string {
				return fmt.Sprintf("allocation %s fits no other node: 1 nodes checked, max_target_utilization (1)", uid("f-1"))
			},
		},
		{
			name:  "no allocation",
			setup: func(c *ctlHarness) { c.addNode("e-1", "default", "dc1") },
			kind:  KindNoAllocation,
			text:  func() string { return "no allocation to move" },
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			c := newCtlHarness(t)
			switch tc.name {
			case "no fit":
			default:
				c.fragmentedUnit("default", "dc1", "n", 1000)
			}
			tc.setup(c)
			c.leader()

			name := "n-1"
			switch tc.kind {
			case KindNodeNotReady:
				name = "d-1"
			case KindNoAllocation:
				name = "e-1"
			}
			res := c.move(name)

			must.Eq(t, string(tc.kind), res.RefusalKind)
			must.Eq(t, tc.text(), res.Refusal)
			must.False(t, res.Started)
			must.Eq(t, uid(name), res.NodeID)
			must.Eq(t, name, res.NodeName)
			must.Eq(t, "acc-1", res.RequestedBy)
			must.SliceEmpty(t, c.applier.Calls())

			events := c.pub.All()
			must.Len(t, 1, events)
			must.Eq(t, structs.TypeRebalanceSkipped, events[0].Type)
			ev := events[0].Event
			must.Eq(t, "acc-1", ev.RequestedBy)
			must.Eq(t, string(tc.kind), ev.ReasonKind)
			must.Eq(t, tc.text(), ev.Reason)
			must.Eq(t, uid(name), ev.NodeID)
			must.Eq(t, name, ev.NodeName)
			must.False(t, ev.DryRun)
		})
	}
}

func TestMove_Errors(t *testing.T) {
	ci.Parallel(t)

	c := newCtlHarness(t)
	c.fragmentedUnit("default", "dc1", "n", 1000)
	r := c.start()

	_, err := r.Move(context.Background(), MoveRequest{NodeID: uid("n-1")})
	must.EqError(t, err, "not the leader")

	r.SetLeader(true)
	_, err = r.Move(context.Background(), MoveRequest{NodeID: uid("x-1")})
	must.ErrorIs(t, err, ErrNodeNotFound)
	must.RegexMatch(t, regexp.MustCompile(`^node .* not found$`), err.Error())
	must.StrContains(t, err.Error(), uid("x-1"))

	_, err = r.Move(context.Background(), MoveRequest{NodeID: uid("n-1"), Scope: "zone"})
	must.EqError(t, err, `scope must be "datacenter" or "region", not "zone"`)

	must.SliceEmpty(t, c.applier.Calls())
	must.SliceEmpty(t, c.pub.All(), must.Sprint("an error is no decision"))
}

func TestMove_IgnoresCooldownAndThreshold(t *testing.T) {
	ci.Parallel(t)

	cases := []struct {
		name  string
		setup func(c *ctlHarness)
	}{
		{
			name: "cooldown",
			setup: func(c *ctlHarness) {
				c.fragmentedUnit("default", "dc1", "n", 1000)
				c.clock.Set(viewNow.Add(-time.Hour))
				c.operatorDrain("n-1", "ops", nil)
				c.advance(10 * time.Minute)
				c.completeDrain("n-1")
				c.setEligibility("n-1", structs.NodeSchedulingEligible)
				c.clock.Set(viewNow)
				v, err := BuildView(t.Context(), c.store, c.cfg, viewNow)
				must.NoError(c.t, err)
				must.Eq(c.t, KindCooldown, viewNode(c.t, v, "n-1").NotCandidateKind, must.Sprint("a pass sees the cooldown"))
			},
		},
		{
			name: "below fragmentation_threshold",
			setup: func(c *ctlHarness) {
				c.cfg.FragmentationThreshold = 0.9
				c.fragmentedUnit("default", "dc1", "n", 1000)
			},
		},
		{
			name: "above max_candidate_utilization",
			setup: func(c *ctlHarness) {
				// n-1 is at 0.6 (2340 of 3900 MHz).
				c.addNodes("n", "default", "dc1", 3)
				job := c.addJob("job-u", func(j *structs.Job) { j.Datacenters = []string{"dc1"} })
				c.addAlloc("u-1", "n-1", job, allocRes(2340, 500))
				c.addAlloc("u-2", "n-2", job, allocRes(500, 500))
			},
		},
		{
			name: "below min_improvement",
			setup: func(c *ctlHarness) {
				c.cfg.MinImprovement = 0.5
				c.fragmentedUnit("default", "dc1", "n", 1000)
			},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			c := newCtlHarness(t)
			tc.setup(c)
			c.leader()

			res := c.move("n-1")

			must.Eq(t, "", res.RefusalKind, must.Sprint(res.Refusal))
			must.True(t, res.Started)
			calls := c.applier.CallsOf("StartDrain")
			must.Len(t, 1, calls)
			must.Eq(t, uid("n-1"), calls[0].NodeID)
			must.NotNil(t, c.node("n-1").DrainStrategy)
		})
	}
}

func TestMove_DryRun(t *testing.T) {
	ci.Parallel(t)

	c := newCtlHarness(t)
	c.fragmentedUnit("default", "dc1", "n", 1000)
	c.leader()

	res := c.move("n-1", func(r *MoveRequest) { r.DryRun = true })

	must.SliceEmpty(t, c.applier.Calls())
	must.Nil(t, c.node("n-1").DrainStrategy)
	must.False(t, res.Started)
	must.True(t, res.DryRun)
	must.Eq(t, "", res.RefusalKind)
	must.NotNil(t, res.Plan)
	must.Eq(t, []*structs.RebalancerPlannedMove{{
		AllocID: uid("n-a1"), TargetNodeID: uid("n-2"), HintDatacenter: "dc1", Scored: true, ScoreAfter: -0.2,
	}}, res.Plan.Moves)
	must.Eq(t, "0.603", fmt.Sprintf("%.3f", res.Plan.Before.Max))
	must.Eq(t, "0.519", fmt.Sprintf("%.3f", res.Plan.After.Max))

	events := c.pub.All()
	must.Len(t, 1, events)
	must.Eq(t, structs.TypeRebalancePlanned, events[0].Type)
	must.True(t, events[0].Event.DryRun)
	must.Eq(t, "acc-1", events[0].Event.RequestedBy)
	must.Eq(t, []string{uid("n-a1")}, events[0].Event.Allocs)
}

func TestMove_Starts(t *testing.T) {
	ci.Parallel(t)

	for _, tc := range []struct{ requestedBy, want string }{
		{requestedBy: "acc-1", want: "acc-1"},
		{requestedBy: "", want: structs.RebalanceRequesterAnonymous},
	} {
		t.Run(tc.want, func(t *testing.T) {
			c := newCtlHarness(t)
			c.cfg.Enabled = false
			c.fragmentedUnit("default", "dc1", "n", 1000)
			r := c.leader()

			res := c.move("n-1", func(r *MoveRequest) { r.RequestedBy = tc.requestedBy })

			must.True(t, res.Started)
			must.Eq(t, tc.want, res.RequestedBy)
			must.Eq(t, ScopeDatacenter, res.Scope)
			calls := c.applier.Calls()
			must.Len(t, 1, calls)
			must.Eq(t, "StartDrain", calls[0].Method)
			must.Eq(t, uid("n-1"), calls[0].NodeID)
			must.Eq(t, map[string]string{
				structs.DrainMetaRebalance:              "true",
				structs.DrainMetaRebalanceScope:         ScopeDatacenter,
				structs.DrainMetaRebalanceFragmentation: "0.603->0.519",
				structs.DrainMetaRebalanceReason:        "pool default, datacenter dc1, fragmentation 0.603 -> 0.519, improvement 0.26, utilization 0.26, 1 allocations, score -0.20",
				structs.DrainMetaRebalanceRequestedBy:   tc.want,
			}, calls[0].Meta)

			events := c.pub.All()
			must.Len(t, 2, events)
			must.Eq(t, structs.TypeRebalancePlanned, events[0].Type)
			must.Eq(t, structs.TypeRebalanceStarted, events[1].Type)
			for _, e := range events {
				must.Eq(t, tc.want, e.Event.RequestedBy)
				must.False(t, e.Event.DryRun)
				must.Eq(t, uid("n-1"), e.Event.NodeID)
				must.Eq(t, "dc1", e.Event.Datacenter)
			}
			must.True(t, r.Running(), must.Sprint("the loop supervises the drain"))
		})
	}
}

// TestMove_ScoreLossReported checks a move that a pass refuses with score_loss:
// it starts, and its result and events show the loss.
func TestMove_ScoreLossReported(t *testing.T) {
	ci.Parallel(t)

	c := scoredUnit(t, prefersNode("n-1"))
	c.leader()

	res := c.move("n-1")

	must.True(t, res.Started, must.Sprint(res.Refusal))
	must.Eq(t, 1.0, res.Plan.MaxScoreLoss)
	must.Eq(t, -1.0, res.Plan.ScoreChange)
	must.Eq(t, []*structs.RebalancerPlannedMove{{
		AllocID: uid("a-1"), TargetNodeID: uid("n-2"), HintDatacenter: "dc1", Scored: true, ScoreBefore: 1,
	}}, res.Plan.Moves)
	must.StrHasSuffix(t, ", score -1.00", c.applier.CallsOf("StartDrain")[0].Meta[structs.DrainMetaRebalanceReason])

	events := c.pub.All()
	must.Len(t, 2, events)
	for _, e := range events {
		must.Eq(t, -1.0, e.Event.ExpectedScoreChange)
		must.Eq(t, 1.0, e.Event.MaxScoreLoss)
		must.Eq(t, res.Plan.Improvement, e.Event.ExpectedImprovement)
		must.Greater(t, 0.0, e.Event.ExpectedImprovement)
	}
}

// TestMove_ScoreOfTwoTogether checks two allocations of a group that go from one
// node to another together: the first gains what the second loses.
func TestMove_ScoreOfTwoTogether(t *testing.T) {
	ci.Parallel(t)

	c := twoTogether(t)
	c.leader()

	res := c.move("n-1", func(r *MoveRequest) { r.DryRun = true })

	must.NotNil(t, res.Plan, must.Sprint(res.Refusal))
	must.Eq(t, []*structs.RebalancerPlannedMove{
		{AllocID: uid("a-1"), TargetNodeID: uid("n-2"), HintDatacenter: "dc1", Scored: true, ScoreBefore: -1},
		{AllocID: uid("a-2"), TargetNodeID: uid("n-2"), HintDatacenter: "dc1", Scored: true, ScoreAfter: -1},
	}, res.Plan.Moves)
	must.Eq(t, 0.0, res.Plan.ScoreChange)
	must.Eq(t, 1.0, res.Plan.MaxScoreLoss)
}

func TestMove_ScopeRegion(t *testing.T) {
	ci.Parallel(t)

	c := newCtlHarness(t)
	c.cfg.Scope = ScopeDatacenter
	c.addNode("n-1", "default", "dc1")
	c.addNode("n-2", "default", "dc1")
	c.addNode("m-1", "default", "dc2")
	wide := c.addJob("job-w", func(j *structs.Job) { j.Datacenters = []string{"dc1", "dc2"} })
	narrow := c.addJob("job-z", func(j *structs.Job) {
		j.Datacenters = []string{"dc1", "dc2"}
		j.TaskGroups[0].Migrate.RebalanceScope = structs.RebalanceScopeDatacenter
	})
	c.addAlloc("a-1", "n-1", wide, allocRes(500, 256))
	c.addAlloc("b-1", "n-1", narrow, allocRes(500, 256))
	c.addAlloc("a-2", "n-2", wide, allocRes(1500, 2000))
	// m-1 has the least memory left: the allocation that may leave dc1
	// goes there.
	c.addAlloc("a-3", "m-1", wide, allocRes(2000, 5000))
	c.leader()

	res := c.move("n-1", func(r *MoveRequest) { r.Scope = ScopeRegion })

	must.True(t, res.Started, must.Sprint(res.Refusal))
	must.Eq(t, ScopeRegion, res.Scope)
	must.Eq(t, ScopeRegion, res.Plan.Scope)
	must.Eq(t, "*", res.Plan.Datacenter)
	must.Eq(t, []*structs.RebalancerPlannedMove{
		{AllocID: uid("a-1"), TargetNodeID: uid("m-1"), Scored: true, ScoreAfter: -0.2},
		{AllocID: uid("b-1"), TargetNodeID: uid("n-2"), HintDatacenter: "dc1", Scored: true},
	}, res.Plan.Moves)
	calls := c.applier.CallsOf("StartDrain")
	must.Len(t, 1, calls)
	must.Eq(t, ScopeRegion, calls[0].Meta[structs.DrainMetaRebalanceScope])
}

// nowhere is a constraint of a job that no node meets.
func nowhere(j *structs.Job) {
	j.Constraints = append(j.Constraints, &structs.Constraint{LTarget: "${meta.rack}", RTarget: "none", Operand: "="})
}

// TestMove_FeasibilityRefusal checks that a move is refused when the
// scheduler could place an allocation nowhere, however much room there is.
func TestMove_FeasibilityRefusal(t *testing.T) {
	ci.Parallel(t)

	c := newCtlHarness(t)
	c.updateJob(c.fragmentedUnit("default", "dc1", "n", 1000), nowhere)
	c.leader()

	res := c.move("n-1")

	want := fmt.Sprintf("allocation %s fits no other node: 2 nodes checked, ${meta.rack} = none (2)", uid("n-a1"))
	must.Eq(t, string(KindNoFit), res.RefusalKind)
	must.Eq(t, want, res.Refusal)
	must.False(t, res.Started)
	must.Nil(t, res.Plan)
	must.SliceEmpty(t, c.applier.Calls())
	must.Nil(t, c.node("n-1").DrainStrategy)
	events := c.pub.All()
	must.Len(t, 1, events)
	must.Eq(t, structs.TypeRebalanceSkipped, events[0].Type)
	must.Eq(t, want, events[0].Event.Reason)
}

// TestMove_LeadershipLostDuringSimulation checks that the loss of leadership
// does not wait for the simulation of a move: the move stops at its next
// allocation, writes and publishes nothing, and fails as one refused at its
// entry.
func TestMove_LeadershipLostDuringSimulation(t *testing.T) {
	ci.Parallel(t)

	c := newCtlHarness(t)
	job := c.fragmentedUnit("default", "dc1", "n", 1000)
	c.addAlloc("n-a4", "n-1", job, allocRes(10, 10))
	r := c.start()
	stepped := make(chan struct{})
	sim := c.hookSimulation(func(check int32) {
		if check > 1 {
			return
		}
		go func() {
			defer close(stepped)
			r.SetLeader(false)
		}()
		must.Wait(t, waitUntil(func() bool { return !r.Leader() }))
	})
	r.SetLeader(true)

	res, err := r.Move(context.Background(), MoveRequest{NodeID: uid("n-1"), RequestedBy: "acc-1"})

	must.ErrorIs(t, err, ErrNotLeader)
	must.Nil(t, res)
	must.Eq(t, int32(1), sim.begun.Load(), must.Sprint("the second allocation is not checked"))
	must.SliceEmpty(t, c.applier.Calls())
	must.SliceEmpty(t, c.pub.All())
	select {
	case <-stepped:
	case <-time.After(10 * time.Second):
		t.Fatal("SetLeader(false) did not return after the move ended")
	}
}

// TestMove_WaitEndsWithContext checks that a move that waits for a pass gives
// up when its context ends.
func TestMove_WaitEndsWithContext(t *testing.T) {
	ci.Parallel(t)

	c := newCtlHarness(t)
	c.fragmentedUnit("default", "dc1", "n", 1000)
	r := c.leader()
	r.pass.Lock()
	defer r.pass.Unlock()
	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()

	_, err := r.Move(ctx, MoveRequest{NodeID: uid("n-1"), RequestedBy: "acc-1"})

	must.ErrorIs(t, err, context.DeadlineExceeded)
	must.SliceEmpty(t, c.pub.All())
}

// TestMove_SerializedWithPass checks R7 for a move and a pass that compete
// for the last drain slot: each takes its snapshot under the lock of the
// passes, so the second sees the drain of the first.
func TestMove_SerializedWithPass(t *testing.T) {
	ci.Parallel(t)

	const interval = 50 * time.Millisecond
	setup := func(t *testing.T) *ctlHarness {
		c := newCtlHarness(t)
		c.cfg.Interval = interval
		c.cfg.MaxConcurrentDrains = 1
		c.fragmentedUnit("default", "dc1", "a", 1000)
		c.fragmentedUnit("default", "dc2", "b", 1200)
		c.applier.block = true
		c.applier.blockWrite = true
		c.applier.entered = make(chan struct{})
		c.applier.release = make(chan struct{})
		return c
	}
	entered := func(t *testing.T, c *ctlHarness) {
		select {
		case <-c.applier.entered:
		case <-time.After(10 * time.Second):
			t.Fatal("no StartDrain call")
		}
	}

	t.Run("pass first", func(t *testing.T) {
		c := setup(t)
		// Every snapshot after the first two, those of the pass and of its
		// check before the write, is taken under the lock of the passes: it
		// must come after the pass ended, which set the status with the drain
		// of b-1 before it released the lock.
		var snapshotsBeforePassEnd atomic.Int32
		c.afterSnapshot = func(call int32) {
			if call <= 2 {
				return
			}
			if st := c.r.Status(); st == nil || len(st.Drains) == 0 {
				snapshotsBeforePassEnd.Add(1)
			}
		}
		c.leader()
		// The pass of the loop starts b-1, the better plan, and blocks.
		entered(t, c)

		type result struct {
			res *structs.RebalancerMoveResult
			err error
		}
		moved := make(chan result, 1)
		moving := make(chan struct{})
		go func() {
			close(moving)
			res, err := c.r.Move(context.Background(), MoveRequest{NodeID: uid("a-1"), RequestedBy: "acc-1"})
			moved <- result{res, err}
		}()
		<-moving
		close(c.applier.release)

		var got result
		select {
		case got = <-moved:
		case <-time.After(10 * time.Second):
			t.Fatal("the move did not end")
		}
		must.NoError(t, got.err)
		must.Eq(t, string(KindMaxConcurrentDrains), got.res.RefusalKind)
		must.Eq(t, "max_concurrent_drains reached", got.res.Refusal)
		calls := c.applier.CallsOf("StartDrain")
		must.Len(t, 1, calls)
		must.Eq(t, uid("b-1"), calls[0].NodeID)
		must.Greater(t, 2, c.snapshots.Load(), must.Sprint("the move took a snapshot"))
		must.Eq(t, int32(0), snapshotsBeforePassEnd.Load(), must.Sprint("a snapshot before the pass released the lock"))
	})

	t.Run("move first", func(t *testing.T) {
		c := setup(t)
		// The loop is off until the move holds the lock, so that no pass
		// comes first.
		on := c.cfg.Copy()
		c.cfg.Enabled = false
		r := c.leader()

		moved := make(chan error, 1)
		go func() {
			_, err := r.Move(context.Background(), MoveRequest{NodeID: uid("a-1"), RequestedBy: "acc-1"})
			moved <- err
		}()
		entered(t, c)
		r.SetConfig(on)
		must.True(t, r.Running())
		// Ticks of the loop come while the move holds the lock.
		time.Sleep(4 * interval)
		close(c.applier.release)
		select {
		case err := <-moved:
			must.NoError(t, err)
		case <-time.After(10 * time.Second):
			t.Fatal("the move did not end")
		}

		must.Wait(t, waitUntil(func() bool {
			st := r.Status()
			return st != nil && len(skipOf(st, "b-1")) > 0
		}))
		st := r.Status()
		must.Eq(t, []string{reasonMaxConcurrent}, skipOf(st, "b-1"))
		calls := c.applier.CallsOf("StartDrain")
		must.Len(t, 1, calls)
		must.Eq(t, uid("a-1"), calls[0].NodeID)
	})
}

// TestMove_RefusalTextsShared checks that a move and a pass give the same
// text for the same refusal.
func TestMove_RefusalTextsShared(t *testing.T) {
	ci.Parallel(t)

	must.Eq(t, fmt.Sprintf("node %s of the unit is draining", "x"), unitDrainingReason("x"))
	kind, text := notCandidateRefusal(&Node{NotCandidate: "protected"})
	must.Eq(t, KindProtected, kind)
	must.Eq(t, "not a candidate: protected", text)
	must.True(t, errors.Is(&nodeNotFoundError{id: "x"}, ErrNodeNotFound))
}
