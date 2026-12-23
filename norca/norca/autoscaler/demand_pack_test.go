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
