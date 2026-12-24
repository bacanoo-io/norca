// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package autoscaler

import (
	"context"
	"sync"
	"testing"
	"time"

	"github.com/bacanoo-io/norca/norca/ci"
	"github.com/bacanoo-io/norca/norca/norca/metricsstore"
	"github.com/bacanoo-io/norca/norca/norca/mock"
	"github.com/bacanoo-io/norca/norca/norca/structs"
	"github.com/shoenig/test/must"
)

type demandEvents struct {
	l      sync.Mutex
	events []structs.ScalingDecisionEvent
	types  []string
}

func (d *demandEvents) publish(typ string, ev *structs.ScalingDecisionEvent) {
	d.l.Lock()
	defer d.l.Unlock()
	d.types = append(d.types, typ)
	d.events = append(d.events, *ev)
}

func (d *demandEvents) count(typ string) int {
	d.l.Lock()
	defer d.l.Unlock()
	n := 0
	for _, t := range d.types {
		if t == typ {
			n++
		}
	}
	return n
}

// countFor counts the events of a type that name a node group.
func (d *demandEvents) countFor(typ, group string) int {
	d.l.Lock()
	defer d.l.Unlock()
	n := 0
	for i, t := range d.types {
		if t == typ && d.events[i].Group == group {
			n++
		}
	}
	return n
}

type testGroup struct {
	name, dc string
	spec     map[string]any // overrides of the spec
	status   map[string]any
}

// demandHarness has node groups of the pool "workers", a node of 8000 MB
// and 4000 MHz, and the given blocked work. A group that reports ready nodes has one in the
// state, until a test adds nodes that name the group.
func demandHarness(t *testing.T, groups []testGroup, work map[[2]string][]Unplaced) (*harness, *fakeObjectScaler, *demandEvents) {
	h := newHarness(t, structs.ScalingPolicyEngineExternal, targetValuePolicy(nil), nil)
	objects := &fakeObjectScaler{t: t, store: h.store, clock: h.clock, index: 5000}
	h.deps.ObjectScaler = objects
	events := &demandEvents{}
	h.deps.PublishEvent = events.publish
	h.deps.BlockedDemand = func() map[[2]string][]Unplaced { return work }

	must.NoError(t, h.store.UpsertObjectKind(structs.MsgTypeTestSetup, 4000, &structs.ObjectKind{
		Group: structs.NodeScalingGroup, Kind: structs.NodeGroupKind, Schema: `{"type":"object"}`,
		Scale: &structs.ObjectKindScale{SpecPath: "spec.replicas", StatusPath: "status.replicas"},
	}))
	for i, g := range groups {
		spec := map[string]any{
			"pool": "workers", "datacenter": g.dc, "min": float64(1), "max": float64(10),
			"replicas": float64(1), "provider": "lab", "engine": "builtin", "enforce": true,
		}
		for k, v := range g.spec {
			spec[k] = v
		}
		status := map[string]any{
			"replicas": float64(1), "joining": float64(0),
			"allocatable": map[string]any{"cpu": float64(4000), "memory": float64(8000), "disk": float64(20000)},
		}
		for k, v := range g.status {
			if v == nil {
				delete(status, k)
				continue
			}
			status[k] = v
		}
		must.NoError(t, h.store.UpsertCustomObject(structs.MsgTypeTestSetup, uint64(4001+i), &structs.CustomObject{
			ID: "ng-" + g.name, Group: structs.NodeScalingGroup, Kind: structs.NodeGroupKind, Name: g.name,
			Generation: 1, Spec: spec, Status: status,
		}, 0))
		if asInt(status["replicas"]) > 0 {
			node := mock.Node()
			node.Datacenter, node.NodePool, node.NodeClass = g.dc, asString(spec["pool"]), asString(spec["node_class"])
			node.SchedulingEligibility = structs.NodeSchedulingIneligible // it takes no work of the tests
			must.NoError(t, h.store.UpsertNode(structs.MsgTypeTestSetup, uint64(3000+i), node))
		}
	}
	h.newRunner()
	return h, objects, events
}

func bigWork(count int, dcs ...string) map[[2]string][]Unplaced {
	work := map[[2]string][]Unplaced{}
	for _, dc := range dcs {
		work[[2]string{dc, "workers"}] = []Unplaced{{
			Namespace: "default", Job: "web", Group: "g", Count: count, CPU: 100, Memory: 6000,
		}}
	}
	return work
}

func scaledTo(objects *fakeObjectScaler) map[string]int64 {
	out := map[string]int64{}
	for _, r := range objects.requests() {
		out[r.Name] = r.Replicas
	}
	return out
}

func TestDemand_Spread(t *testing.T) {
	ci.Parallel(t)
	// Four allocations of 6 GB on nodes of 8 GB need four nodes; the work
	// can go to either datacenter and is split between the groups.
	h, objects, _ := demandHarness(t,
		[]testGroup{{name: "workers-a", dc: "dc-a"}, {name: "workers-b", dc: "dc-b"}},
		bigWork(4, "dc-a", "dc-b"))

	must.NoError(t, h.runner.scaleForDemand(context.Background()))
	must.Eq(t, map[string]int64{"workers-a": 3, "workers-b": 3}, scaledTo(objects))
}

func TestDemand_Netting(t *testing.T) {
	ci.Parallel(t)
	// Two nodes are already on their way for two of the four nodes.
	h, objects, _ := demandHarness(t,
		[]testGroup{{name: "workers-a", dc: "dc-a", spec: map[string]any{"replicas": float64(3)},
			status: map[string]any{"replicas": float64(1), "joining": float64(2)}}},
		bigWork(4, "dc-a"))
	must.NoError(t, h.runner.scaleForDemand(context.Background()))
	// Four nodes needed, two asked for: two more.
	must.Eq(t, map[string]int64{"workers-a": 5}, scaledTo(objects))

	// Everything asked for: nothing more.
	h2, objects2, _ := demandHarness(t,
		[]testGroup{{name: "workers-a", dc: "dc-a", spec: map[string]any{"replicas": float64(5)},
			status: map[string]any{"replicas": float64(1), "joining": float64(4)}}},
		bigWork(4, "dc-a"))
	must.NoError(t, h2.runner.scaleForDemand(context.Background()))
	must.Len(t, 0, objects2.requests())
}

func TestDemand_DryRun(t *testing.T) {
	ci.Parallel(t)
	h, objects, _ := demandHarness(t,
		[]testGroup{{name: "workers-a", dc: "dc-a", spec: map[string]any{"enforce": false}}},
		bigWork(2, "dc-a"))
	must.NoError(t, h.runner.scaleForDemand(context.Background()))
	must.NoError(t, h.runner.scaleForDemand(context.Background()))
	must.Len(t, 0, objects.requests())

	log, err := h.store.ObjectEventLog(nil, structs.NodeScalingGroup, structs.NodeGroupKind, "", "workers-a")
	must.NoError(t, err)
	var dry int
	for _, e := range log.Events {
		if e.Reason == objectReasonDryRun {
			dry++
		}
	}
	must.Eq(t, 1, dry) // said once
}

func TestDemand_Limits(t *testing.T) {
	ci.Parallel(t)
	// A group at its maximum cannot grow.
	h, objects, events := demandHarness(t,
		[]testGroup{{name: "workers-a", dc: "dc-a", spec: map[string]any{"max": float64(1)}}},
		bigWork(2, "dc-a"))
	must.NoError(t, h.runner.scaleForDemand(context.Background()))
	must.Len(t, 0, objects.requests())
	must.Eq(t, 1, events.count(structs.TypeScalingNodeBlocked))
	// ... and says so once.
	must.NoError(t, h.runner.scaleForDemand(context.Background()))
	must.Eq(t, 1, events.count(structs.TypeScalingNodeBlocked))

	// The step and the maximum of the pool.
	h, objects, events = demandHarness(t,
		[]testGroup{{name: "workers-a", dc: "dc-a"}},
		bigWork(4, "dc-a"))
	h.cfg.NodeScaling = &NodeScalingConfig{Pools: map[string]*NodePoolScaling{"workers": {MaxStep: 2}}}
	h.deps.BlockedDemand = func() map[[2]string][]Unplaced { return bigWork(4, "dc-a") }
	h.newRunner()
	must.NoError(t, h.runner.scaleForDemand(context.Background()))
	must.Eq(t, map[string]int64{"workers-a": 3}, scaledTo(objects))
	must.Eq(t, 1, events.count(structs.TypeScalingNodeBlocked))

	h, objects, _ = demandHarness(t,
		[]testGroup{{name: "workers-a", dc: "dc-a"}, {name: "workers-b", dc: "dc-b"}},
		bigWork(4, "dc-a", "dc-b"))
	h.cfg.NodeScaling = &NodeScalingConfig{Pools: map[string]*NodePoolScaling{"workers": {MaxNodes: 5}}}
	h.newRunner()
	must.NoError(t, h.runner.scaleForDemand(context.Background()))
	total := int64(0)
	for _, n := range scaledTo(objects) {
		total += n
	}
	// Two nodes exist (one each); the pool may have five.
	must.Eq(t, int64(5)-1, total-1) // the unscaled group keeps its 1
}

func TestDemand_Expanders(t *testing.T) {
	ci.Parallel(t)
	groups := []testGroup{
		{name: "workers-a", dc: "dc-a", spec: map[string]any{"priority": float64(1), "weight": float64(1)}},
		{name: "workers-b", dc: "dc-b", spec: map[string]any{"priority": float64(0), "weight": float64(3)}},
	}
	run := func(expander string) map[string]int64 {
		h, objects, _ := demandHarness(t, groups, bigWork(2, "dc-a", "dc-b"))
		h.cfg.NodeScaling = &NodeScalingConfig{Expander: expander}
		h.newRunner()
		must.NoError(t, h.runner.scaleForDemand(context.Background()))
		return scaledTo(objects)
	}
	// priority: the lower number takes it all.
	must.Eq(t, map[string]int64{"workers-b": 3}, run(ExpanderPriority))
	// spread: one each.
	must.Eq(t, map[string]int64{"workers-a": 2, "workers-b": 2}, run(ExpanderSpread))
	// weighted: the group with the larger weight takes both here.
	must.Eq(t, map[string]int64{"workers-b": 3}, run(ExpanderWeighted))
}

func TestDemand_Rules(t *testing.T) {
	ci.Parallel(t)

	// A distinct_property that used up the datacenter of one group: the
	// node goes to the group of the other.
	work := map[[2]string][]Unplaced{}
	for _, dc := range []string{"dc-a", "dc-b"} {
		work[[2]string{dc, "workers"}] = []Unplaced{{
			Namespace: "default", Job: "ha", Group: "g", Count: 1, CPU: 100, Memory: 1000,
			Distinct: []DistinctProperty{{Target: "${node.datacenter}", Limit: 1, Used: map[string]int{"dc-a": 1}}},
		}}
	}
	h, objects, _ := demandHarness(t,
		[]testGroup{{name: "workers-a", dc: "dc-a"}, {name: "workers-b", dc: "dc-b"}}, work)
	must.NoError(t, h.runner.scaleForDemand(context.Background()))
	must.Eq(t, map[string]int64{"workers-b": 2}, scaledTo(objects))

	// A static port: one node per allocation, however small.
	h, objects, _ = demandHarness(t, []testGroup{{name: "workers-a", dc: "dc-a"}}, map[[2]string][]Unplaced{
		{"dc-a", "workers"}: {{Namespace: "default", Job: "proxy", Group: "g", Count: 3, CPU: 50, Memory: 32, Exclusive: []string{"own"}}},
	})
	must.NoError(t, h.runner.scaleForDemand(context.Background()))
	must.Eq(t, map[string]int64{"workers-a": 4}, scaledTo(objects))

	// A constraint that can't be checked, an allocation that does not fit
	// a node, and a group whose node size is unknown.
	h, objects, events := demandHarness(t,
		[]testGroup{{name: "workers-a", dc: "dc-a"}, {name: "nosize", dc: "dc-c", status: map[string]any{"allocatable": nil}}},
		map[[2]string][]Unplaced{
			{"dc-a", "workers"}: {
				{Namespace: "default", Job: "odd", Group: "g", Count: 1, CPU: 1, Memory: 1, Unverifiable: "${meta.rack} distinct_property"},
				{Namespace: "default", Job: "huge", Group: "g", Count: 1, CPU: 1, Memory: 9000},
			},
			{"dc-c", "workers"}: {{Namespace: "default", Job: "lost", Group: "g", Count: 1, CPU: 1, Memory: 1}},
		})
	must.NoError(t, h.runner.scaleForDemand(context.Background()))
	must.Len(t, 0, objects.requests())
	must.Eq(t, 1, events.count(structs.TypeScalingNodeUnverifiable))
	must.Eq(t, 1, events.count(structs.TypeScalingNodeAllocationTooLarge))
	must.Eq(t, 2, events.count(structs.TypeScalingNodeBlocked)) // huge: no group fits; lost: size unknown
}

// gauges makes the cluster gauges of the harness answer: ready nodes and the
// allocated share of CPU and memory.
func gauges(h *harness, ready, allocated float64) {
	h.deps.GaugeHistory = func(metric string, _ map[string]string, _, _ time.Time) (float64, float64, int, error) {
		switch metric {
		case metricsstore.MetricClusterNodesReady:
			return ready, ready, 1, nil
		case metricsstore.MetricClusterCPUAllocated, metricsstore.MetricClusterMemoryAllocated:
			return allocated, allocated, 1, nil
		}
		return 0, 0, 0, nil
	}
	h.newRunner()
}

func TestDemand_Headroom(t *testing.T) {
	ci.Parallel(t)
	ctx := context.Background()

	// Four nodes, 75% allocated: one node free; two wanted.
	h, objects, _ := demandHarness(t,
		[]testGroup{{name: "workers-a", dc: "dc-a", spec: map[string]any{"headroom_nodes": float64(2)}}}, nil)
	gauges(h, 4, 75)
	must.NoError(t, h.runner.scaleForDemand(ctx))
	must.Eq(t, map[string]int64{"workers-a": 2}, scaledTo(objects))

	// The cooldown of the group holds the headroom (the nodes asked for do
	// not show in the gauges yet, so it would ask again) until it is over.
	h.clock.Advance(time.Minute)
	must.NoError(t, h.runner.scaleForDemand(ctx))
	must.Len(t, 1, objects.requests())
	h.clock.Advance(10 * time.Minute)
	must.NoError(t, h.runner.scaleForDemand(ctx))
	must.Len(t, 2, objects.requests())

	// A share of the nodes of the group: half of four is two.
	h, objects, _ = demandHarness(t,
		[]testGroup{{name: "workers-a", dc: "dc-a", spec: map[string]any{"headroom_percent": float64(50)}}}, nil)
	gauges(h, 4, 75)
	must.NoError(t, h.runner.scaleForDemand(ctx))
	must.Eq(t, map[string]int64{"workers-a": 2}, scaledTo(objects))

	// The larger of the two applies.
	h, objects, _ = demandHarness(t,
		[]testGroup{{name: "workers-a", dc: "dc-a", spec: map[string]any{"headroom_percent": float64(50), "headroom_nodes": float64(3)}}}, nil)
	gauges(h, 4, 75)
	must.NoError(t, h.runner.scaleForDemand(ctx))
	must.Eq(t, map[string]int64{"workers-a": 3}, scaledTo(objects)) // 3 wanted, 1 free: 2 more

	// Nodes on their way count as free capacity.
	h, objects, _ = demandHarness(t,
		[]testGroup{{name: "workers-a", dc: "dc-a", spec: map[string]any{"headroom_nodes": float64(2), "replicas": float64(2)},
			status: map[string]any{"joining": float64(1)}}}, nil)
	gauges(h, 4, 75)
	must.NoError(t, h.runner.scaleForDemand(ctx))
	must.Len(t, 0, objects.requests())

	// Enough free capacity, and gauges that can't be read: nothing.
	h, objects, _ = demandHarness(t,
		[]testGroup{{name: "workers-a", dc: "dc-a", spec: map[string]any{"headroom_nodes": float64(2)}}}, nil)
	gauges(h, 4, 25)
	must.NoError(t, h.runner.scaleForDemand(ctx))
	must.Len(t, 0, objects.requests())
	h.deps.GaugeHistory = func(string, map[string]string, time.Time, time.Time) (float64, float64, int, error) {
		return 0, 0, 0, nil
	}
	h.newRunner()
	must.NoError(t, h.runner.scaleForDemand(ctx))
	must.Len(t, 0, objects.requests())

	// A group with no node at all (min = 0) gets the headroom.
	h, objects, _ = demandHarness(t,
		[]testGroup{{name: "workers-a", dc: "dc-a", spec: map[string]any{"headroom_nodes": float64(1), "replicas": float64(0)},
			status: map[string]any{"replicas": float64(0)}}}, nil)
	gauges(h, 0, 0)
	must.NoError(t, h.runner.scaleForDemand(ctx))
	must.Eq(t, map[string]int64{"workers-a": 1}, scaledTo(objects))
}

// One node of the group is free and one is wanted: nothing is asked for, whatever the
// rounding of the shares in the gauges makes of it.
func TestDemand_HeadroomIsExact(t *testing.T) {
	ci.Parallel(t)
	for nodes := 2.0; nodes <= 100; nodes++ {
		h, objects, _ := demandHarness(t,
			[]testGroup{{name: "workers-a", dc: "dc-a", spec: map[string]any{"headroom_nodes": float64(1)}}}, nil)
		gauges(h, nodes, (nodes-1)/nodes*100)
		must.NoError(t, h.runner.scaleForDemand(context.Background()))
		must.Len(t, 0, objects.requests(), must.Sprintf("%.0f nodes", nodes))
	}
}

func TestDemand_HeadroomOnTopOfBlockedWork(t *testing.T) {
	ci.Parallel(t)
	// The work needs two nodes (4 x 6 GB split over... one group: four
	// nodes); the nodes it uses are not free capacity, so the headroom of
	// one node comes on top.
	h, objects, _ := demandHarness(t,
		[]testGroup{{name: "workers-a", dc: "dc-a", spec: map[string]any{"headroom_nodes": float64(1)}}},
		bigWork(2, "dc-a"))
	gauges(h, 1, 100)
	must.NoError(t, h.runner.scaleForDemand(context.Background()))
	must.Eq(t, map[string]int64{"workers-a": 4}, scaledTo(objects)) // 1 + 2 for the work + 1 free
}

// TestDemand_ResplitKeepsPendingNodes checks that work which the expander
// would split in another way than it did the last time does not ask for more
// nodes: the nodes on their way are empty room, filled first.
func TestDemand_ResplitKeepsPendingNodes(t *testing.T) {
	ci.Parallel(t)
	work := map[[2]string][]Unplaced{}
	for _, dc := range []string{"dc-a", "dc-b"} {
		work[[2]string{dc, "workers"}] = []Unplaced{{
			Namespace: "default", Job: "proxy", Group: "g", Count: 3, CPU: 50, Memory: 32, Exclusive: []string{"own"},
		}}
	}
	// Three nodes were asked for before: two for a, one for b. The spread
	// would give the work two to b and one to a.
	h, objects, _ := demandHarness(t, []testGroup{
		{name: "workers-a", dc: "dc-a", spec: map[string]any{"replicas": float64(3)}, status: map[string]any{"joining": float64(2)}},
		{name: "workers-b", dc: "dc-b", spec: map[string]any{"replicas": float64(2)}, status: map[string]any{"joining": float64(1)}},
	}, work)
	must.NoError(t, h.runner.scaleForDemand(context.Background()))
	must.Len(t, 0, objects.requests())

	// A fourth instance needs one node more, in either group.
	for dc := range work {
		work[dc][0].Count = 4
	}
	must.NoError(t, h.runner.scaleForDemand(context.Background()))
	must.Eq(t, 1, len(objects.requests()))
	// One group is raised by one: a from 3 to 4, or b from 2 to 3.
	got := scaledTo(objects)
	must.True(t, got["workers-a"] == 4 || got["workers-b"] == 3, must.Sprint(got))
}

// A job that names its datacenters by a pattern (the default is "*") can
// make the node group of a datacenter grow that the work is not reported in,
// once the group has a node. One without a node gets its minimum.
func TestDemand_DatacenterPatterns(t *testing.T) {
	ci.Parallel(t)

	// work is four allocations of 6 GB, each needing a node of its own,
	// reported under the given datacenters for a job with the given
	// datacenter names and patterns.
	work := func(patterns []string, reported ...string) map[[2]string][]Unplaced {
		out := map[[2]string][]Unplaced{}
		for _, dc := range reported {
			out[[2]string{dc, "workers"}] = []Unplaced{{
				Namespace: "default", Job: "web", Group: "g", Count: 4, CPU: 100, Memory: 6000,
				Datacenters: patterns,
			}}
		}
		return out
	}
	// empty is a group without nodes.
	empty := func(name, dc string) testGroup {
		return testGroup{name: name, dc: dc,
			spec: map[string]any{"replicas": float64(0)}, status: map[string]any{"replicas": float64(0)}}
	}

	tests := []struct {
		name     string
		groups   []testGroup
		work     map[[2]string][]Unplaced
		expected map[string]int64
	}{
		{
			name:     "a wildcard job grows the other datacenter too",
			groups:   []testGroup{{name: "workers-a", dc: "dc-a"}, {name: "workers-b", dc: "dc-b"}},
			work:     work([]string{"*"}, "dc-a"),
			expected: map[string]int64{"workers-a": 3, "workers-b": 3},
		},
		{
			name:     "no datacenter has a node",
			groups:   []testGroup{empty("workers-a", "dc-a"), empty("workers-b", "dc-b")},
			work:     work([]string{"*"}, ""),
			expected: map[string]int64{"workers-a": 1, "workers-b": 1},
		},
		{
			name:     "a pattern that leaves a datacenter out",
			groups:   []testGroup{{name: "workers-a", dc: "dc-a"}, {name: "workers-b", dc: "eu-b"}},
			work:     work([]string{"dc-*"}, ""),
			expected: map[string]int64{"workers-a": 5},
		},
		{
			name:     "names only: the datacenters the work is reported in",
			groups:   []testGroup{{name: "workers-a", dc: "dc-a"}, {name: "workers-b", dc: "dc-b"}},
			work:     work([]string{"dc-a"}, "dc-a"),
			expected: map[string]int64{"workers-a": 5},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			h, objects, _ := demandHarness(t, tt.groups, tt.work)
			must.NoError(t, h.runner.scaleForDemand(context.Background()))
			must.Eq(t, tt.expected, scaledTo(objects))
		})
	}
}

// setStatus changes fields of the status of a node group, as its operator
// would report them.
func (f *fakeObjectScaler) setStatus(name string, fields map[string]any) {
	f.l.Lock()
	defer f.l.Unlock()
	_, obj := f.object(structs.NodeScalingGroup, structs.NodeGroupKind, "", name)
	must.NotNil(f.t, obj)
	next := obj.Copy()
	next.Status = structs.CopyObjectMap(obj.Status)
	for k, v := range fields {
		next.Status[k] = v
	}
	f.index++
	must.NoError(f.t, f.store.UpsertCustomObject(structs.MsgTypeTestSetup, f.index, next, obj.ModifyIndex))
}

// The nodes of a lost datacenter do not keep the other datacenters of the
// pool from growing into their place: of a group that is not healthy only
// the nodes it has count against the maximum of the pool, unless the pool
// counts the scale of every group.
func TestDemand_PoolMaximumDuringALoss(t *testing.T) {
	ci.Parallel(t)
	ctx := context.Background()

	tests := []struct {
		name     string
		counts   string
		expected map[string]int64
	}{
		// 12 at most; dc-a has 5, the 5 of dc-b are gone: room for 7, 4 needed.
		{name: "the missing nodes do not count", counts: "", expected: map[string]int64{"workers-a": 9}},
		// With the scale of both groups counted: 10 of 12, room for 2.
		{name: "a strict maximum counts them", counts: MaxNodesCountsSpec, expected: map[string]int64{"workers-a": 7}},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			work := map[[2]string][]Unplaced{}
			h, objects, _ := demandHarness(t, []testGroup{
				{name: "workers-a", dc: "dc-a", spec: map[string]any{"replicas": float64(5)}, status: map[string]any{"replicas": float64(5)}},
				{name: "workers-b", dc: "dc-b", spec: map[string]any{"replicas": float64(5)}, status: map[string]any{"replicas": float64(0)}},
			}, work)
			h.cfg.NodeScaling = &NodeScalingConfig{Pools: map[string]*NodePoolScaling{
				"workers": {MaxNodes: 12, MaxNodesCounts: tt.counts},
			}}
			h.newRunner()

			// The nodes of dc-b have been missing for two minutes when the
			// work they ran is blocked.
			must.NoError(t, h.runner.scaleForDemand(ctx))
			h.clock.Advance(unreadyAfter)
			for k, v := range bigWork(4, "dc-a", "dc-b") {
				work[k] = v
			}

			must.NoError(t, h.runner.scaleForDemand(ctx))
			must.Eq(t, tt.expected, scaledTo(objects))
		})
	}
}

// The use of a node group is read from the gauges of its own nodes; the
// gauges of its datacenter, pool and class, which other groups and nodes no
// group made share, are for a group none of whose nodes is marked.
func TestRunner_GroupUsage(t *testing.T) {
	ci.Parallel(t)

	// own are the gauges of the nodes of workers-a, shared those of its
	// datacenter and pool.
	own := map[string]float64{
		metricsstore.MetricNodeGroupNodesReady:      3,
		metricsstore.MetricNodeGroupCPUAllocated:    10,
		metricsstore.MetricNodeGroupMemoryAllocated: 20,
	}
	shared := map[string]float64{
		metricsstore.MetricClusterNodesReady:      8,
		metricsstore.MetricClusterCPUAllocated:    90,
		metricsstore.MetricClusterMemoryAllocated: 70,
	}

	tests := []struct {
		name           string
		hasOwn         bool
		hasShared      bool
		expectedNodes  float64
		expectedShare  float64
		expectedIsRead bool
	}{
		{name: "the group's own nodes", hasOwn: true, hasShared: true, expectedNodes: 3, expectedShare: 0.2, expectedIsRead: true},
		{name: "no node of the group is marked", hasShared: true, expectedNodes: 8, expectedShare: 0.9, expectedIsRead: true},
		{name: "nothing can be read", expectedIsRead: false},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			h, _, _ := demandHarness(t, []testGroup{{name: "workers-a", dc: "dc-a"}}, nil)
			h.deps.GaugeHistory = func(metric string, labels map[string]string, _, _ time.Time) (float64, float64, int, error) {
				if v, ok := own[metric]; ok && tt.hasOwn && labels["group"] == "workers-a" {
					return v, v, 1, nil
				}
				if v, ok := shared[metric]; ok && tt.hasShared && labels["dc"] == "dc-a" && labels["pool"] == "workers" {
					return v, v, 1, nil
				}
				return 0, 0, 0, nil
			}
			h.newRunner()

			groups, err := h.runner.readDemandGroups(h.clock.Now())
			must.NoError(t, err)
			must.Len(t, 1, groups)

			nodes, share, ok := h.runner.groupUsage(groups[0].policy, h.clock.Now())
			must.Eq(t, tt.expectedIsRead, ok)
			must.Eq(t, tt.expectedNodes, nodes)
			must.InDelta(t, tt.expectedShare, share, 1e-9)
		})
	}
}

// The room that is left in a pool is for the blocked work of all its groups before it is
// for the headroom of any, whatever their names are.
func TestDemand_HeadroomAfterTheWorkOfOthers(t *testing.T) {
	ci.Parallel(t)
	for _, tc := range []struct {
		name     string
		pool     NodePoolScaling
		expected map[string]int64
	}{
		{"no limit", NodePoolScaling{}, map[string]int64{"workers-a": 3, "workers-b": 3}},
		{"room for the work", NodePoolScaling{MaxNodes: 4}, map[string]int64{"workers-b": 3}},
		{"room for one more", NodePoolScaling{MaxNodes: 5}, map[string]int64{"workers-a": 2, "workers-b": 3}},
		{"too little room", NodePoolScaling{MaxNodes: 3}, map[string]int64{"workers-b": 2}},
		{"step", NodePoolScaling{MaxStep: 3}, map[string]int64{"workers-a": 2, "workers-b": 3}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h, objects, _ := demandHarness(t, []testGroup{
				{name: "workers-a", dc: "dc-a", spec: map[string]any{"headroom_nodes": float64(2)}},
				{name: "workers-b", dc: "dc-b"},
			}, bigWork(2, "dc-b"))
			h.cfg.NodeScaling = &NodeScalingConfig{Pools: map[string]*NodePoolScaling{"workers": &tc.pool}}
			gaugesByDC(h, map[string]dcUse{"dc-a": {ready: 1, allocated: 100}, "dc-b": {ready: 1, allocated: 100}})
			must.NoError(t, h.runner.scaleForDemand(context.Background()))
			must.Eq(t, tc.expected, scaledTo(objects))
		})
	}
}
