// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package rebalancer

import (
	"context"
	"encoding/json"
	"errors"
	"testing"
	"time"

	"github.com/bacanoo-io/norca/norca/ci"
	"github.com/bacanoo-io/norca/norca/norca/structs"
	"github.com/hashicorp/go-hclog"
	memdb "github.com/hashicorp/go-memdb"
	"github.com/shoenig/test/must"
)

// failingNodes is a StateReader whose Nodes fails, so that BuildView does.
type failingNodes struct{ StateReader }

func (failingNodes) Nodes(memdb.WatchSet) (memdb.ResultIterator, error) {
	return nil, errors.New("nodes unavailable")
}

func TestReport_LiveConfig(t *testing.T) {
	ci.Parallel(t)

	c := newCtlHarness(t)
	c.fragmentedUnit("default", "dc1", "a", 1000)
	c.cfg.Enabled, c.cfg.DryRun = true, true
	r := c.start()
	c.pass()

	cfg := c.cfg.Copy()
	cfg.Enabled = false
	r.SetConfig(cfg)

	rep := r.Report("srv-1")
	must.Eq(t, "srv-1", rep.Server)
	must.Eq(t, 0.5, rep.Config.MaxScoreLoss)
	must.False(t, rep.Config.Enabled)
	must.False(t, rep.Running)
	must.Eq(t, structs.RebalancerModeOff, rep.Mode)
	must.NotNil(t, rep.LastPass)
	must.True(t, rep.LastPass.DryRun)
}

func TestReport_Modes(t *testing.T) {
	ci.Parallel(t)

	cases := []struct {
		enabled, dryRun, running bool
		mode                     string
	}{
		{false, false, false, structs.RebalancerModeOff},
		{false, true, false, structs.RebalancerModeOff},
		{false, false, true, structs.RebalancerModeSupervising},
		{false, true, true, structs.RebalancerModeSupervising},
		{true, true, false, structs.RebalancerModeDryRun},
		{true, true, true, structs.RebalancerModeDryRun},
		{true, false, false, structs.RebalancerModeActive},
		{true, false, true, structs.RebalancerModeActive},
	}
	for _, tc := range cases {
		cfg := DefaultConfig()
		cfg.Enabled, cfg.DryRun = tc.enabled, tc.dryRun
		must.Eq(t, tc.mode, reportMode(cfg, tc.running))
	}

	// Through Report: a running loop of an enabled rebalancer.
	cfg := DefaultConfig()
	cfg.Enabled = true
	c := newCtlHarness(t)
	c.cfg = cfg
	r := c.start()
	r.SetLeader(true)
	rep := r.Report("s")
	must.True(t, rep.Running)
	must.Eq(t, structs.RebalancerModeActive, rep.Mode)
}

func TestReport_ShapeBeforeFirstPass(t *testing.T) {
	ci.Parallel(t)

	c := newCtlHarness(t)
	r := c.start()
	rep := r.Report("s")
	must.Nil(t, rep.LastPass)
	must.NotNil(t, rep.Config.NodePools)

	// A pass that failed at BuildView.
	_, err := r.Reconcile(context.Background(), failingNodes{})
	must.Error(t, err)
	rep = r.Report("s")
	must.NotNil(t, rep.LastPass)
	must.NotEq(t, "", rep.LastPass.Error)
	assertPassSlices(t, rep.LastPass)
	b, err := json.Marshal(rep)
	must.NoError(t, err)
	must.StrContains(t, string(b), `"Plans":[]`)
	must.StrContains(t, string(b), `"DatacenterChanges":[]`)
	must.StrContains(t, string(b), `"BlockedWork":[]`)
	must.StrNotContains(t, string(b), "null")
}

func assertPassSlices(t *testing.T, p *structs.RebalancerPass) {
	t.Helper()
	must.NotNil(t, p.Fragmentation)
	must.NotNil(t, p.Plans)
	must.NotNil(t, p.Skips)
	must.NotNil(t, p.Drains)
	must.NotNil(t, p.Cooldowns)
	must.NotNil(t, p.DatacenterChanges)
	must.NotNil(t, p.BlockedWork)
	must.SliceEmpty(t, p.Plans)
}

func TestReport_ShapeLoopErrorBeforeFirstPass(t *testing.T) {
	ci.Parallel(t)

	c := newCtlHarness(t)
	c.cfg.Enabled = true
	c.cfg.Interval = 10 * time.Millisecond
	c.snapshotErr.Store(ptrTo(errors.New("no state")))
	r := c.start()
	r.SetLeader(true)

	must.Wait(t, waitUntil(func() bool { return r.Status() != nil }))
	rep := r.Report("s")
	must.NotNil(t, rep.LastPass)
	must.Eq(t, "rebalancer: taking a state snapshot: no state", rep.LastPass.Error)
	must.True(t, rep.LastPass.Time.IsZero())
	assertPassSlices(t, rep.LastPass)
	must.SliceEmpty(t, rep.LastPass.Fragmentation)
	must.SliceEmpty(t, rep.LastPass.Skips)
	must.SliceEmpty(t, rep.LastPass.Drains)
	must.SliceEmpty(t, rep.LastPass.Cooldowns)
}

func ptrTo[T any](v T) *T { return &v }

func TestReport_Conversion(t *testing.T) {
	ci.Parallel(t)

	now := time.Unix(1_800_000_000, 0).UTC()
	r, err := New(hclog.NewNullLogger(), DefaultConfig(), &Deps{
		Snapshot: func() (StateReader, error) { return nil, errors.New("unused") },
		Applier:  &fakeApplier{},
	})
	must.NoError(t, err)

	plan := &Plan{
		NodeID: "n1", NodeName: "node-1", NodePool: "default", Datacenter: "dc1", Scope: ScopeRegion,
		Before: Frag{CPU: 0.3, Memory: 0.6}, After: Frag{CPU: 0.2, Memory: 0.1},
		Improvement: 0.3, Utilization: 0.25,
		Moves: []Move{{AllocID: "a1", TargetNodeID: "n2"}, {AllocID: "a2", TargetNodeID: "n3"}},
		Hints: map[string]string{"a1": "dc2"},
	}
	r.status = &Status{
		Enabled: true, DryRun: true, Scope: ScopeRegion, Supervising: true,
		LastPass: now, LastPassDuration: time.Second, LastError: "boom",
		Fragmentation: []UnitFragmentation{{NodePool: "default", Datacenter: "dc1", Frag: Frag{CPU: 0.1, Memory: 0.4}}},
		Plans:         []*Plan{plan},
		Skips: []Skip{
			{NodePool: "default", Datacenter: "dc1", NodeID: "n9", NodeName: "node-9", Kind: KindCooldown, Reason: "cooling"},
			{NodePool: "p2", Datacenter: "dc1", Kind: KindBelowThreshold, Reason: "below"},
		},
		SkipsDropped: 3,
		Drains: []DrainStatus{{
			NodeID: "n4", NodeName: "node-4", StartedAt: now,
			Meta: map[string]string{structs.DrainMetaRebalance: "true", structs.DrainMetaRebalanceRequestedBy: "acc-1"},
		}, {NodeID: "n5", NodeName: "node-5", StartedAt: now}},
		Cooldowns: []Cooldown{{
			NodeID: "n6", NodeName: "node-6", Until: now.Add(time.Hour), DrainBy: "rebalancer",
			BackedOff: true, CancelReason: "slow",
		}},
		DatacenterChanges: []DatacenterChange{{
			AllocID: "a1", Namespace: "ns", JobID: "j", Group: "g",
			NodeID: "n1", NodeName: "node-1", Datacenter: "dc1",
			ReplacementAllocID: "b1", ReplacementNodeID: "n7", ReplacementNodeName: "node-7", ReplacementDatacenter: "dc2",
		}},
	}

	p := r.Report("s").LastPass
	must.Eq(t, now, p.Time)
	must.Eq(t, time.Second, p.Duration)
	must.Eq(t, "boom", p.Error)
	must.True(t, p.Supervising)
	must.True(t, p.DryRun)
	must.Eq(t, ScopeRegion, p.Scope)
	must.Eq(t, 3, p.SkipsDropped)

	must.Len(t, 1, p.Fragmentation)
	must.Eq(t, 0.4, p.Fragmentation[0].Max)
	must.Eq(t, "dc1", p.Fragmentation[0].Datacenter)

	must.Len(t, 1, p.Plans)
	wp := p.Plans[0]
	must.Eq(t, "node-1", wp.NodeName)
	must.Eq(t, ScopeRegion, wp.Scope)
	must.Eq(t, plan.Before.Max(), wp.Before.Max)
	must.Eq(t, plan.After.Max(), wp.After.Max)
	must.Eq(t, 0.3, wp.Improvement)
	must.Eq(t, 0.25, wp.Utilization)
	must.Len(t, 2, wp.Moves)
	must.Eq(t, structs.RebalancerPlannedMove{AllocID: "a1", TargetNodeID: "n2", HintDatacenter: "dc2"}, *wp.Moves[0])
	must.Eq(t, structs.RebalancerPlannedMove{AllocID: "a2", TargetNodeID: "n3"}, *wp.Moves[1])

	must.Len(t, 2, p.Skips)
	must.Eq(t, structs.RebalancerSkip{
		NodePool: "default", Datacenter: "dc1", NodeID: "n9", NodeName: "node-9", Kind: "cooldown", Reason: "cooling",
	}, *p.Skips[0])
	must.Eq(t, "below_threshold", p.Skips[1].Kind)

	must.Len(t, 2, p.Drains)
	must.Eq(t, "acc-1", p.Drains[0].RequestedBy)
	must.Eq(t, "", p.Drains[1].RequestedBy)
	must.NotNil(t, p.Drains[1].Meta)

	must.Len(t, 1, p.Cooldowns)
	must.Eq(t, structs.RebalancerCooldown{
		NodeID: "n6", NodeName: "node-6", Until: now.Add(time.Hour), DrainBy: "rebalancer",
		BackedOff: true, CancelReason: "slow",
	}, *p.Cooldowns[0])

	must.Eq(t, []*structs.RebalancerDatacenterChange{{
		AllocID: "a1", Namespace: "ns", JobID: "j", Group: "g",
		NodeID: "n1", NodeName: "node-1", Datacenter: "dc1",
		ReplacementAllocID: "b1", ReplacementNodeID: "n7", ReplacementNodeName: "node-7", ReplacementDatacenter: "dc2",
	}}, p.DatacenterChanges)
}

func TestReport_Plan(t *testing.T) {
	ci.Parallel(t)

	plan := &Plan{
		NodeID: "n1", NodeName: "node-1", NodePool: "default", Datacenter: "dc1", Scope: ScopeDatacenter,
		ScoreChange: -0.75, MaxScoreLoss: 1,
		Moves: []Move{
			{AllocID: "a1", TargetNodeID: "n2", Scored: true, ScoreBefore: 1, ScoreAfter: 0},
			{AllocID: "a2", TargetNodeID: "n2", Scored: true, ScoreBefore: -0.5, ScoreAfter: -0.25},
			{AllocID: "a3", TargetNodeID: "n2"},
		},
	}

	wp := reportPlan(plan)

	must.Eq(t, &structs.RebalancerPlan{
		NodeID: "n1", NodeName: "node-1", NodePool: "default", Datacenter: "dc1", Scope: ScopeDatacenter,
		ScoreChange: -0.75, MaxScoreLoss: 1,
		Moves: []*structs.RebalancerPlannedMove{
			{AllocID: "a1", TargetNodeID: "n2", Scored: true, ScoreBefore: 1, ScoreAfter: 0},
			{AllocID: "a2", TargetNodeID: "n2", Scored: true, ScoreBefore: -0.5, ScoreAfter: -0.25},
			{AllocID: "a3", TargetNodeID: "n2"},
		},
	}, wp)
}

func TestReport_IsCopy(t *testing.T) {
	ci.Parallel(t)

	c := newCtlHarness(t)
	c.fragmentedUnit("default", "dc1", "a", 1000)
	c.cfg.NodePools = []string{"default"}
	r := c.start()
	c.pass()
	r.l.Lock()
	r.status.Drains = []DrainStatus{{NodeID: "n", Meta: map[string]string{"k": "v"}}}
	r.l.Unlock()

	first := r.Report("s")
	must.SliceNotEmpty(t, first.LastPass.Plans)
	first.LastPass.Plans[0].NodeName = "changed"
	first.LastPass.Plans[0].Moves[0].AllocID = "changed"
	first.LastPass.Drains[0].Meta["k"] = "changed"
	first.Config.NodePools[0] = "changed"
	first.LastPass.Fragmentation[0].CPU = 99

	second := r.Report("s")
	must.NotEq(t, "changed", second.LastPass.Plans[0].NodeName)
	must.NotEq(t, "changed", second.LastPass.Plans[0].Moves[0].AllocID)
	must.Eq(t, "v", second.LastPass.Drains[0].Meta["k"])
	must.Eq(t, "default", second.Config.NodePools[0])
	must.NotEq(t, 99.0, second.LastPass.Fragmentation[0].CPU)
}
