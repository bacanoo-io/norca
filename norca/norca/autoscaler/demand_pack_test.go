// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package autoscaler

import (
	"context"
	"testing"
	"time"

	"github.com/bacanoo-io/norca/norca/ci"
	"github.com/bacanoo-io/norca/norca/norca/structs"
	"github.com/shoenig/test/must"
)

func dryRun(g testGroup) testGroup {
	if g.spec == nil {
		g.spec = map[string]any{}
	}
	g.spec["enforce"] = false
	return g
}

// Four nodes are needed. The dry run would get two of them, and says so; the enforced
// group gets all four.
func TestPack_DryRunTakesNoWork(t *testing.T) {
	ci.Parallel(t)
	h, objects, _ := demandHarness(t,
		[]testGroup{
			dryRun(testGroup{name: "workers-a", dc: "dc-a", spec: map[string]any{"replicas": float64(2)}, status: map[string]any{"replicas": float64(2)}}),
			{name: "workers-b", dc: "dc-b"},
		}, bigWork(4, "dc-a", "dc-b"))
	must.NoError(t, h.runner.scaleForDemand(context.Background()))
	must.Eq(t, map[string]int64{"workers-b": 5}, scaledTo(objects))

	// With both, each group gets two of the four allocations.
	log, err := h.store.ObjectEventLog(nil, structs.NodeScalingGroup, structs.NodeGroupKind, "", "workers-a")
	must.NoError(t, err)
	must.Len(t, 1, log.Events)
	must.Eq(t, objectReasonDryRun, log.Events[0].Reason)
	must.StrContains(t, log.Events[0].Message, "would scale to 4")
	must.Eq(t, "", h.runner.capacity.unhelped(targetKey{namespace: "default", job: "web", group: "g"}))
}

// What a dry run would add leaves the step and the maximum of the pool to the others.
func TestPack_DryRunUsesNoLimitOfThePool(t *testing.T) {
	ci.Parallel(t)
	for _, limits := range []NodePoolScaling{{MaxStep: 2}, {MaxNodes: 4}} {
		h, objects, _ := demandHarness(t,
			[]testGroup{dryRun(testGroup{name: "workers-a", dc: "dc-a"}), {name: "workers-b", dc: "dc-b"}},
			bigWork(4, "dc-a", "dc-b"))
		h.cfg.NodeScaling = &NodeScalingConfig{Pools: map[string]*NodePoolScaling{"workers": &limits}}
		h.newRunner()
		must.NoError(t, h.runner.scaleForDemand(context.Background()))
		must.Eq(t, map[string]int64{"workers-b": 3}, scaledTo(objects))
	}
}

// Both groups are unneeded, and the dry run has the most nodes: the other one goes.
func TestPack_DryRunDoesNotHoldTheScaleDown(t *testing.T) {
	ci.Parallel(t)
	ctx := context.Background()
	h, objects, _ := demandHarness(t,
		[]testGroup{dryRun(sizedDownGroup("workers-a", "dc-a", 8)), sizedDownGroup("workers-b", "dc-b", 5)}, nil)
	gaugesByDC(h, map[string]dcUse{"dc-a": {ready: 8, allocated: 0}, "dc-b": {ready: 5, allocated: 0}})
	must.NoError(t, h.runner.scaleForDemand(ctx))
	h.clock.Advance(6 * time.Minute)
	must.NoError(t, h.runner.scaleForDemand(ctx))
	must.Eq(t, map[string]int64{"workers-b": 4}, scaledTo(objects))
}

// The share of the resource that an allocation takes the most of decides, also when that
// is reserved cores or the disk.
func TestNodeMeasure(t *testing.T) {
	ci.Parallel(t)
	n := largestNode([]*demandGroup{
		{sizeKnown: true, room: NodeSize{CPU: 4000, Memory: 2000, Disk: 10000}, coreMHz: 1000},
		{sizeKnown: true, room: NodeSize{CPU: 2000, Memory: 8000}},
		{room: NodeSize{CPU: 90000}},
	})
	must.Eq(t, nodeMeasure{NodeSize{CPU: 4000, Memory: 8000, Disk: 10000}, 1000}, n)
	must.Eq(t, 0.75, n.share(Unplaced{Cores: 3, Memory: 100}))
	must.Eq(t, 0.5, n.share(Unplaced{CPU: 1000, Memory: 4000}))
	must.Eq(t, 0.9, n.share(Unplaced{CPU: 1000, Disk: 9000}))
	must.Eq(t, 0.0, nodeMeasure{}.share(Unplaced{CPU: 1000}))
}

// The limit of a distinct_property is shared by the node groups with the same value of
// the property, and that of a job by all its task groups.
func TestPack_DistinctPropertyIsShared(t *testing.T) {
	ci.Parallel(t)
	work := func(group string, ofJob bool) Unplaced {
		return Unplaced{Namespace: "default", Job: "web", Group: group, Count: 4, CPU: 3000, Memory: 100,
			Distinct: []DistinctProperty{{Target: "${node.datacenter}", Limit: 3, Used: map[string]int{"dc-a": 1}, OfJob: ofJob}}}
	}
	for _, tc := range []struct {
		name string
		work []Unplaced
		want int64 // the nodes added in both groups
	}{
		{"one task group", []Unplaced{work("g", false)}, 2},
		{"two task groups", []Unplaced{work("g", false), work("h", false)}, 4},
		{"two task groups under the limit of the job", []Unplaced{work("g", true), work("h", true)}, 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h, objects, _ := demandHarness(t,
				[]testGroup{{name: "workers-a", dc: "dc-a"}, {name: "workers-b", dc: "dc-a"}},
				map[[2]string][]Unplaced{{"dc-a", "workers"}: tc.work})
			must.NoError(t, h.runner.scaleForDemand(context.Background()))
			added := int64(0)
			for _, scale := range scaledTo(objects) {
				added += scale - 1
			}
			must.Eq(t, tc.want, added)
		})
	}
}
