// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package autoscaler

import (
	"testing"

	"github.com/bacanoo-io/norca/norca/ci"
	"github.com/bacanoo-io/norca/norca/norca/structs"
	"github.com/shoenig/test/must"
)

// refusedCluster has blocked work of one node, a group whose provider refuses machines,
// and a second one that has them, all with one node.
func refusedCluster(t *testing.T, groups ...string) *raisedCluster {
	var list []testGroup
	for _, name := range groups {
		list = append(list, testGroup{name: name, dc: "dc-a", spec: map[string]any{"max": float64(20)}})
	}
	h, objects, _ := demandHarness(t, list, bigWork(1, "dc-a"))
	return &raisedCluster{t: t, h: h, objects: objects}
}

func provisioned(status, reason string) []any {
	return []any{map[string]any{"type": condProvisioned, "status": status, "reason": reason, "message": "no machine is left"}}
}

func (c *raisedCluster) scale(name string) int64 { return specReplicas(c.t, c.h, name) }

func (c *raisedCluster) setWork(work map[[2]string][]Unplaced) {
	c.h.deps.BlockedDemand = func() map[[2]string][]Unplaced { return work }
}

func (c *raisedCluster) setObserved(name string) {
	obj, err := c.h.store.CustomObjectByName(nil, structs.NodeScalingGroup, structs.NodeGroupKind, "", name)
	must.NoError(c.t, err)
	c.objects.setStatus(name, map[string]any{"observedGeneration": float64(obj.Generation)})
}

// One allocation waits. The scale is raised by one node, whatever keeps the machine
// away, and the condition that only the listing lacks a machine is none of these.
func TestRefused_ScaleDoesNotClimb(t *testing.T) {
	ci.Parallel(t)
	for _, reason := range []string{"Quota", "NoCapacity", "Invalid", "ProviderError"} {
		t.Run(reason, func(t *testing.T) {
			c := refusedCluster(t, "workers-a")
			must.Eq(t, int64(2), c.looks(1))
			c.objects.setStatus("workers-a", map[string]any{"joining": float64(0), "conditions": provisioned("False", reason)})
			must.Eq(t, int64(2), c.looks(60))

			// Three allocations wait now: three nodes are asked for, not one more
			// each time.
			c.setWork(bigWork(3, "dc-a"))
			must.Eq(t, int64(4), c.looks(60))

			// The provider has machines again.
			c.objects.setStatus("workers-a", map[string]any{"joining": float64(3), "conditions": provisioned("True", "Requested")})
			must.Eq(t, int64(4), c.looks(3))
		})
	}
}

func TestRefused_OperatorBehind(t *testing.T) {
	ci.Parallel(t)
	c := refusedCluster(t, "workers-a")
	c.setObserved("workers-a")
	must.Eq(t, int64(2), c.looks(60))

	// The operator has handled the scale, and its machine is slow: one more is asked
	// for, as for any slow node.
	c.setObserved("workers-a")
	must.Eq(t, int64(3), c.looks(1))
}

// Another group takes the work after two minutes. What the refused group asks for is
// taken back, so when its provider has machines again it makes none.
func TestRefused_AnotherGroupTakesTheWork(t *testing.T) {
	ci.Parallel(t)
	c := refusedCluster(t, "workers-a", "workers-b")
	c.objects.setStatus("workers-b", map[string]any{"replicas": float64(2)})
	c.setSpec("workers-b", "replicas", float64(2))
	must.Eq(t, int64(2), c.looks(1)) // a has the fewest nodes
	c.objects.setStatus("workers-a", map[string]any{"joining": float64(0), "conditions": provisioned("False", "NoCapacity")})
	must.Eq(t, int64(2), c.looks(3))
	must.Eq(t, int64(2), c.scale("workers-b"))

	c.looks(2)
	must.Eq(t, int64(3), c.scale("workers-b"))
	must.Eq(t, int64(1), c.scale("workers-a"))

	// The operator of a has nothing to ask for and says so. The group stays refused
	// for a while, so new work does not go back to it at once.
	c.objects.setStatus("workers-a", map[string]any{"conditions": provisioned("True", "Requested")})
	c.objects.setStatus("workers-b", map[string]any{"joining": float64(1)})
	c.setWork(bigWork(2, "dc-a"))
	c.looks(1)
	c.objects.setStatus("workers-b", map[string]any{"joining": float64(2)})
	c.looks(3)
	must.Eq(t, int64(1), c.scale("workers-a"))
	must.Eq(t, int64(4), c.scale("workers-b"))
}

// The pool is at its maximum with the node that the provider refuses. That node is
// taken back first, and the other group gets it at the next look. The scales of the pool
// never go above the maximum.
func TestRefused_PoolAtItsMaximum(t *testing.T) {
	ci.Parallel(t)
	c := refusedCluster(t, "workers-a", "workers-b")
	c.h.cfg.NodeScaling = &NodeScalingConfig{Pools: map[string]*NodePoolScaling{"workers": {MaxNodes: 3}}}
	c.h.newRunner()
	c.looks(1)
	must.Eq(t, int64(2), c.scale("workers-a"))
	c.objects.setStatus("workers-a", map[string]any{"joining": float64(0), "conditions": provisioned("False", "NoCapacity")})
	for range 10 {
		c.looks(1)
		must.LessEq(t, int64(3), c.scale("workers-a")+c.scale("workers-b"))
		if c.scale("workers-b") == 2 {
			c.objects.setStatus("workers-b", map[string]any{"joining": float64(1)})
		}
	}
	must.Eq(t, int64(1), c.scale("workers-a"))
	must.Eq(t, int64(2), c.scale("workers-b"))
}

// The other group is at its maximum: the work stays with the refused group.
func TestRefused_NoOtherGroupHasRoom(t *testing.T) {
	ci.Parallel(t)
	c := refusedCluster(t, "workers-a", "workers-b")
	c.setSpec("workers-b", "max", float64(1))
	c.setWork(bigWork(3, "dc-a"))
	c.looks(1)
	c.objects.setStatus("workers-a", map[string]any{"joining": float64(0), "conditions": provisioned("False", "NoCapacity")})
	for range 60 {
		must.Eq(t, int64(4), c.looks(1))
	}
	must.Eq(t, int64(1), c.scale("workers-b"))
}

// The job is gone: the nodes that were asked for in two raises are taken back, down to
// the scale of before. A scale that a person set stays.
func TestRefused_WorkIsGone(t *testing.T) {
	ci.Parallel(t)
	for _, byPerson := range []bool{false, true} {
		c := refusedCluster(t, "workers-a")
		c.looks(1)
		c.objects.setStatus("workers-a", map[string]any{"joining": float64(0), "conditions": provisioned("False", "Quota")})
		c.looks(1)
		c.setWork(bigWork(3, "dc-a"))
		must.Eq(t, int64(4), c.looks(6))
		if byPerson {
			c.setSpec("workers-a", "replicas", float64(6))
		}
		c.setWork(bigWork(2, "dc-a"))
		want := int64(3)
		if byPerson {
			want = 6
		}
		must.Eq(t, want, c.looks(2))
		c.setWork(nil)
		if !byPerson {
			want = 1
		}
		must.Eq(t, want, c.looks(2))
	}
}

// The pool is at its maximum with the nodes that are there, and most nodes of the refused
// group have been missing for long, so they do not count in the pool. To give them up leaves
// no room for the other group: the work stays, and nothing is taken back.
func TestRefused_MissingNodesLeaveNoRoom(t *testing.T) {
	ci.Parallel(t)
	c := refusedCluster(t, "workers-a", "workers-b")
	c.setSpec("workers-b", "max", float64(1))
	c.setWork(bigWork(3, "dc-a"))
	must.Eq(t, int64(4), c.looks(1))
	c.setObserved("workers-a")
	c.objects.setStatus("workers-a", map[string]any{"joining": float64(0), "conditions": provisioned("False", "Quota")})
	c.looks(6)
	c.h.runner.cfg.NodeScaling = &NodeScalingConfig{Pools: map[string]*NodePoolScaling{"workers": {MaxNodes: 2}}}
	c.setSpec("workers-b", "max", float64(20))
	for range 10 {
		must.Eq(t, int64(4), c.looks(1))
	}
	must.Eq(t, int64(1), c.scale("workers-b"))
}
