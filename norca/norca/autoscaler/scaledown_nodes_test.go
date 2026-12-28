// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package autoscaler

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"
	"testing"
	"time"

	"github.com/bacanoo-io/norca/norca/ci"
	"github.com/bacanoo-io/norca/norca/helper/uuid"
	"github.com/bacanoo-io/norca/norca/norca/mock"
	"github.com/bacanoo-io/norca/norca/norca/structs"
	"github.com/shoenig/test/must"
	"golang.org/x/time/rate"
)

// listScaler is an object scaler whose writes of a list can fail, and that keeps the list
// that was there when the scale was set.
type listScaler struct {
	*fakeObjectScaler
	err  error
	seen []any
}

func (s *listScaler) UpdateObjectStatus(args *structs.CustomObjectStatusRequest) error {
	if s.err != nil {
		return s.err
	}
	return s.fakeObjectScaler.UpdateObjectStatus(args)
}

func (s *listScaler) ScaleObject(args *structs.CustomObjectScaleRequest) (*structs.CustomObjectScaleResponse, error) {
	s.seen = append(s.seen, s.status(args.Name)[scaleDownNodesKey])
	return s.fakeObjectScaler.ScaleObject(args)
}

func (s *listScaler) status(name string) map[string]any {
	s.l.Lock()
	defer s.l.Unlock()
	_, obj := s.object(structs.NodeScalingGroup, structs.NodeGroupKind, "", name)
	return obj.Status
}

// heldCluster is a group of 12 nodes at 5 percent. Each of the first pinned ones has one
// allocation that is bound to it, the others have two that can run on any node.
func heldCluster(t *testing.T, pinned int, status map[string]any) (*moveCluster, *listScaler, *demandEvents) {
	g := sizedDownGroup("workers-a", "dc-a", 12)
	g.spec["max"] = float64(12)
	for k, v := range status {
		g.status[k] = v
	}
	h, objects, events := demandHarness(t, []testGroup{g}, nil)
	scaler := &listScaler{fakeObjectScaler: objects}
	h.deps.ObjectScaler = scaler
	h.newRunner()
	gaugesByDC(h, map[string]dcUse{"dc-a": {ready: 12, allocated: 5}})
	c := newMoveCluster(t, h, 12)
	for n := range c.nodes {
		if n < pinned {
			c.run("pinned-"+c.nodes[n].Name, 100, func(job *structs.Job) {
				job.Constraints = []*structs.Constraint{{LTarget: "${node.unique.name}", RTarget: c.nodes[n].Name, Operand: "="}}
			}, n)
		} else {
			c.run("web-"+c.nodes[n].Name, 100, nil, n, n)
		}
	}
	return c, scaler, events
}

func (c *moveCluster) look(looks int) {
	c.t.Helper()
	for range looks {
		must.NoError(c.t, c.h.runner.scaleForDemand(context.Background()))
		c.h.clock.Advance(30 * time.Second)
	}
}

func heldOf(s *listScaler) map[string]any {
	list, _ := s.status("workers-a")["conditions"].([]any)
	for _, raw := range list {
		if c := asMap(raw); c["type"] == condScaleDownHeld {
			return c
		}
	}
	return nil
}

var knowsList = map[string]any{supportsKey: []any{scaleDownNodesKey}}

// The nodes that stay do not hold the group for longer than it takes to look past them,
// and one try looks at a few nodes only.
func TestScaleDown_NodesLetGo(t *testing.T) {
	ci.Parallel(t)
	c, scaler, _ := heldCluster(t, 7, knowsList)

	c.look(15)
	must.MapEmpty(t, scaledTo(scaler.fakeObjectScaler))
	must.MapLen(t, maxStays, c.h.runner.downChecks["workers-a"].stays)
	held := heldOf(scaler)
	must.Eq(t, any("True"), held["status"])
	must.Eq(t, any(reasonNoOtherPlace), held["reason"])
	// Who reads the group may not have the right to read the nodes and the jobs.
	must.Eq(t, any("work on its nodes has no other place"), held["message"])
	must.Eq(t, []string{"lastTransitionTime", "message", "reason", "status", "type"}, slices.Sorted(maps.Keys(held)))

	c.look(15)
	must.Eq(t, map[string]int64{"workers-a": 11}, scaledTo(scaler.fakeObjectScaler))
	must.Len(t, 1, scaler.seen)
	list := asMap(scaler.seen[0])
	must.Eq(t, int64(11), asInt(list["replicas"]))
	var names []string
	for _, raw := range list["nodes"].([]any) {
		names = append(names, asString(asMap(raw)["name"]))
	}
	must.Eq(t, []string{"n7", "n8", "n9"}, names)
	must.Eq(t, any("False"), heldOf(scaler)["status"])
}

// A node whose machine was deleted looks ready until its heartbeat is missed. The operator can't
// take it again, so it is no node that may go.
func TestScaleDown_NodesLetGo_MachineIsGone(t *testing.T) {
	ci.Parallel(t)
	c, scaler, _ := heldCluster(t, 12, knowsList)
	records := make([]any, len(c.nodes))
	for i, node := range c.nodes {
		records[i] = map[string]any{"instance": "i-" + node.Name, "node": node.ID, "ready": true, "state": "running"}
	}
	scaler.setStatus("workers-a", map[string]any{"nodes": records})

	gone := c.nodes[0].Copy()
	gone.ID, gone.Name, gone.SecretID = uuid.Generate(), "gone", uuid.Generate()
	gone.SchedulingEligibility = structs.NodeSchedulingIneligible
	c.index++
	must.NoError(t, c.h.store.UpsertNode(structs.MsgTypeTestSetup, c.index, gone))

	c.look(40)
	must.MapEmpty(t, scaledTo(scaler.fakeObjectScaler))
	must.Eq(t, any("True"), heldOf(scaler)["status"])

	// The operator has not seen yet which nodes its machines are.
	for _, raw := range records {
		delete(asMap(raw), "node")
	}
	scaler.setStatus("workers-a", map[string]any{"nodes": records})
	c.look(40)
	must.MapEmpty(t, scaledTo(scaler.fakeObjectScaler))
}

// An operator that does not know the list takes the first node, so that one counts.
func TestScaleDown_NodesLetGo_OldOperator(t *testing.T) {
	ci.Parallel(t)
	c, scaler, _ := heldCluster(t, 1, nil)
	c.look(100)
	must.MapEmpty(t, scaledTo(scaler.fakeObjectScaler))
	must.Eq(t, any("True"), heldOf(scaler)["status"])

	c, scaler, _ = heldCluster(t, 0, nil)
	c.look(22)
	must.Eq(t, map[string]int64{"workers-a": 11}, scaledTo(scaler.fakeObjectScaler))
	must.Eq(t, []any{nil}, scaler.seen)
}

// The operator must not see a lower scale without the list.
func TestScaleDown_NodesLetGo_NotWritten(t *testing.T) {
	ci.Parallel(t)
	c, scaler, _ := heldCluster(t, 1, knowsList)
	scaler.err = errors.New("no leader")
	c.look(30)
	must.MapEmpty(t, scaledTo(scaler.fakeObjectScaler))
	scaler.err = nil
	c.look(1)
	must.Eq(t, map[string]int64{"workers-a": 11}, scaledTo(scaler.fakeObjectScaler))
}

// What holds the group is told once, also by the next leader, and ends with the work.
func TestScaleDown_Held(t *testing.T) {
	ci.Parallel(t)
	c, scaler, events := heldCluster(t, 12, knowsList)
	c.look(100)
	must.Eq(t, 1, events.count(structs.TypeScalingNodeBlocked))
	writes := scaler.fieldWrites["conditions"]
	c.h.newRunner()
	c.look(100)
	must.Eq(t, 1, events.count(structs.TypeScalingNodeBlocked))
	must.Eq(t, writes, scaler.fieldWrites["conditions"])
	must.Eq(t, any("True"), heldOf(scaler)["status"])

	// The nodes are in use again.
	gaugesByDC(c.h, map[string]dcUse{"dc-a": {ready: 12, allocated: 90}})
	c.look(25)
	must.Eq(t, any("False"), heldOf(scaler)["status"])
	must.MapEmpty(t, scaledTo(scaler.fakeObjectScaler))
}

// A group that is switched to a dry run is held by nothing, also for a new leader. The
// condition comes back with enforce.
func TestScaleDown_Held_DryRun(t *testing.T) {
	ci.Parallel(t)
	for _, isRestarted := range []bool{false, true} {
		c, scaler, _ := heldCluster(t, 12, knowsList)
		c.look(30)
		must.Eq(t, any("True"), heldOf(scaler)["status"])
		if isRestarted {
			c.h.newRunner()
		}
		for i, isEnforced := range []bool{false, true} {
			_, obj := scaler.object(structs.NodeScalingGroup, structs.NodeGroupKind, "", "workers-a")
			next := obj.Copy()
			next.Spec = structs.CopyObjectMap(obj.Spec)
			next.Spec["enforce"] = isEnforced
			must.NoError(t, c.h.store.UpsertCustomObject(structs.MsgTypeTestSetup, 4900+uint64(i), next, obj.ModifyIndex))
			c.look(1)
			writes := scaler.fieldWrites["conditions"]
			c.look(100)
			want := map[bool]string{false: "False", true: "True"}[isEnforced]
			must.Eq(t, any(want), heldOf(scaler)["status"])
			if !isEnforced {
				must.Eq(t, writes, scaler.fieldWrites["conditions"])
			}
		}
	}
}

// Above the maximum of its window a group is lowered whatever its use, but not by a node
// whose work has no other place.
func TestScaleDown_NodesLetGo_AboveTheMaximum(t *testing.T) {
	ci.Parallel(t)
	for pinned, want := range map[int]map[string]int64{1: {"workers-a": 11}, 12: {}} {
		c, scaler, events := heldCluster(t, pinned, knowsList)
		_, obj := scaler.object(structs.NodeScalingGroup, structs.NodeGroupKind, "", "workers-a")
		next := obj.Copy()
		next.Spec = structs.CopyObjectMap(obj.Spec)
		next.Spec["max"] = float64(8)
		must.NoError(t, c.h.store.UpsertCustomObject(structs.MsgTypeTestSetup, 4900, next, obj.ModifyIndex))
		c.look(100)
		must.Eq(t, want, scaledTo(scaler.fakeObjectScaler))
		for _, list := range scaler.seen {
			must.SliceNotEmpty(t, asMap(list)["nodes"].([]any))
		}
		if pinned == 12 {
			must.Eq(t, any("True"), heldOf(scaler)["status"])
			must.SliceContains(t, events.types, structs.TypeScalingNodeBlocked)
		}
	}
}

// The check of the places is not cheap: it is made at most once in unneeded_for (5
// minutes here), also for the group that gives its node for the balance, and while the
// executor holds the scale.
func TestScaleDown_FewChecks(t *testing.T) {
	ci.Parallel(t)
	for _, tc := range []struct {
		name            string
		isDryRun, isOne bool // isOne is a pool with the unneeded group alone
		checks          int
	}{
		{name: "dry run of the balance", isDryRun: true, checks: 1},
		{name: "dry run", isDryRun: true, isOne: true, checks: 1},
		{name: "balance held by the executor", checks: 4},
		{name: "held by the executor", isOne: true, checks: 4},
	} {
		t.Run(tc.name, func(t *testing.T) {
			groups := []testGroup{sizedDownGroup("workers-b", "dc-b", 5), sizedDownGroup("workers-a", "dc-a", 8)}
			lowered := "workers-a"
			if tc.isOne {
				groups, lowered = groups[:1], "workers-b"
			}
			for _, g := range groups {
				g.spec["enforce"] = !tc.isDryRun
			}
			h, objects, _ := demandHarness(t, groups, nil)
			gaugesByDC(h, map[string]dcUse{"dc-a": {ready: 8, allocated: 90}, "dc-b": {ready: 5, allocated: 0}})
			if !tc.isDryRun {
				h.runner.exec.limiter = rate.NewLimiter(0, 0) // every action is dropped
			}
			checks, last := 0, time.Time{}
			for range 48 {
				must.NoError(t, h.runner.scaleForDemand(context.Background()))
				if c := h.runner.downChecks[lowered]; c != nil && !c.checked.Equal(last) {
					checks, last = checks+1, c.checked
				}
				h.clock.Advance(30 * time.Second)
			}
			must.MapEmpty(t, scaledTo(objects))
			must.Between(t, 1, checks, tc.checks)

			log, err := h.store.ObjectEventLog(nil, structs.NodeScalingGroup, structs.NodeGroupKind, "", lowered)
			must.NoError(t, err)
			told := 0
			if log != nil {
				for _, e := range log.Events {
					if e.Reason == objectReasonDryRun {
						told += int(e.Count)
					}
				}
			}
			if tc.isDryRun {
				must.Eq(t, 1, told)
			}
		})
	}
}

// setUnheard lets the leader have heard of all nodes but these.
func (c *raisedCluster) setUnheard(nodes ...*structs.Node) {
	c.h.deps.UnheardNodes = func() func(string) bool {
		return func(id string) bool {
			return slices.ContainsFunc(nodes, func(n *structs.Node) bool { return n.ID == id })
		}
	}
}

// busy puts a small allocation on each of the nodes, which may run anywhere in the pool.
func (c *raisedCluster) busy(nodes ...*structs.Node) {
	c.t.Helper()
	for _, node := range nodes {
		alloc := mock.Alloc()
		alloc.NodeID, alloc.ClientStatus = node.ID, structs.AllocClientStatusRunning
		alloc.Job.Datacenters, alloc.Job.NodePool = []string{"*"}, node.NodePool
		alloc.Job.TaskGroups[0].Networks, alloc.Job.TaskGroups[0].Tasks[0].Resources.Networks = nil, nil
		c.objects.index++
		must.NoError(c.t, c.h.store.UpsertJobSummary(c.objects.index, mock.JobSummary(alloc.JobID)))
		c.objects.index++
		must.NoError(c.t, c.h.store.UpsertAllocs(structs.MsgTypeTestSetup, c.objects.index, []*structs.Allocation{alloc}))
	}
}

// A new leader has not heard of a node that looks ready. It counts as missing, so no group is
// lowered that is unneeded, balanced or above its maximum only with it, that it stands by for, or
// whose work has no other place. The group is lowered at the next look after the leader heard of
// the node. One that does not need the node is lowered without a sign of it.
func TestScaleDown_UnheardNodes(t *testing.T) {
	ci.Parallel(t)
	t.Run("its own node", func(t *testing.T) {
		c := unneededCluster(t)
		nodes, err := readGroupNodes(c.h.store)
		must.NoError(t, err)
		c.busy(nodes.marked["workers-a"]...) // 0.6 nodes: too much for one of two
		c.setUnheard(nodes.marked["workers-a"][0])
		c.lookEach(40, 0)
		must.Eq(t, int64(3), c.scale("workers-a"))
		c.setUnheard()
		c.lookEach(1, 0)
		must.Eq(t, int64(2), c.scale("workers-a"))
	})
	t.Run("above the maximum of a window", func(t *testing.T) {
		c := unneededCluster(t)
		nodes, err := readGroupNodes(c.h.store)
		must.NoError(t, err)
		c.setSpec("workers-a", "max", float64(2))
		c.setUnheard(nodes.marked["workers-a"][0])
		c.lookEach(4, 0)
		must.Eq(t, int64(3), c.scale("workers-a"))
		c.setUnheard()
		c.lookEach(1, 0)
		must.Eq(t, int64(2), c.scale("workers-a"))
	})
	t.Run("a node that stands by", func(t *testing.T) {
		c := standbyCluster(t)
		c.lookEach(110, 0)
		must.Eq(t, int64(1), c.scale("workers-a"))
		nodes, err := readStandby(c.h.store)
		must.NoError(t, err)
		c.setUnheard(nodes["workers-a"]...)
		c.lookEach(60, 0)
		must.Eq(t, int64(1), c.scale("workers-a"))
		c.setUnheard()
		c.lookEach(1, 0)
		must.Eq(t, int64(0), c.scale("workers-a"))
	})
	t.Run("a node of the headroom", func(t *testing.T) {
		g := sizedDownGroup("workers-a", "dc-a", 4)
		g.spec["headroom_nodes"] = float64(2)
		h, objects, _ := demandHarness(t, []testGroup{g}, nil)
		gauges(h, 4, 10)
		c := &raisedCluster{t: t, h: h, objects: objects}
		c.join(4)
		nodes, err := readGroupNodes(h.store)
		must.NoError(t, err)
		c.busy(nodes.marked["workers-a"][0])
		c.setUnheard(nodes.marked["workers-a"][1])
		c.lookEach(60, 0)
		must.Eq(t, int64(4), c.scale("workers-a"))
		c.setUnheard()
		c.lookEach(1, 0)
		must.Eq(t, int64(3), c.scale("workers-a"))
	})
	t.Run("a node of the headroom, and nodes that were not made", func(t *testing.T) {
		c := refusedCluster(t, "workers-a")
		c.setSpec("workers-a", "headroom_nodes", float64(1))
		c.looks(1)
		must.Eq(t, int64(3), c.scale("workers-a")) // one for the work and one for the headroom
		c.objects.setStatus("workers-a", map[string]any{"joining": float64(0), "conditions": provisioned("False", "Quota")})
		c.setWork(nil)
		c.setUnheard(c.standBy(1)...)
		c.looks(10)
		must.Eq(t, int64(2), c.scale("workers-a"))
		c.setUnheard()
		c.looks(1)
		must.Eq(t, int64(1), c.scale("workers-a"))
	})
	t.Run("one of many", func(t *testing.T) {
		h, objects, _ := demandHarness(t, []testGroup{sizedDownGroup("workers-a", "dc-a", 10)}, nil)
		objects.setStatus("workers-a", map[string]any{supportsKey: []any{scaleDownNodesKey}})
		gauges(h, 10, 20)
		c := &raisedCluster{t: t, h: h, objects: objects}
		c.join(10)
		nodes, err := readGroupNodes(h.store)
		must.NoError(t, err)
		// The operator would take the oldest one first, which is not heard of.
		oldest := slices.MinFunc(nodes.marked["workers-a"], func(a, b *structs.Node) int { return cmp.Compare(a.CreateIndex, b.CreateIndex) })
		c.setUnheard(oldest)
		c.lookEach(40, 0)
		must.Eq(t, int64(9), c.scale("workers-a"))
		_, obj := objects.object(structs.NodeScalingGroup, structs.NodeGroupKind, "", "workers-a")
		list := fmt.Sprint(obj.Status[scaleDownNodesKey])
		must.StrContains(t, list, "id:")
		must.StrNotContains(t, list, oldest.ID)
	})
	t.Run("the unneeded nodes of another group of the pool", func(t *testing.T) {
		// b is empty, so a is lowered for the balance: but not when the nodes of b may be gone.
		h, objects, _ := demandHarness(t, []testGroup{sizedDownGroup("workers-a", "dc-a", 8), sizedDownGroup("workers-b", "dc-b", 5)}, nil)
		gaugesByDC(h, map[string]dcUse{"dc-a": {ready: 8, allocated: 90}, "dc-b": {ready: 5, allocated: 0}})
		c := &raisedCluster{t: t, h: h, objects: objects}
		c.join(8)
		nodes, err := readGroupNodes(h.store)
		must.NoError(t, err)
		c.busy(nodes.marked["workers-a"]...)
		var other []*structs.Node
		for range 5 {
			node := mock.Node()
			node.Datacenter, node.NodePool, node.NodeClass = "dc-b", "workers", ""
			node.Meta = map[string]string{structs.NodeMetaNodeGroup: "workers-b"}
			c.objects.index++
			must.NoError(t, h.store.UpsertNode(structs.MsgTypeTestSetup, c.objects.index, node))
			other = append(other, node)
		}
		c.setUnheard(other...)
		c.lookEach(60, 0)
		must.Eq(t, int64(8), c.scale("workers-a"))
		must.Eq(t, int64(5), c.scale("workers-b"))
		c.setUnheard()
		c.lookEach(1, 0)
		must.Eq(t, int64(7), c.scale("workers-a"))
		must.Eq(t, int64(5), c.scale("workers-b"))
	})
	// All of a are in use and all of b are empty, five each. Without some nodes of b
	// a looks too large, but no node of a goes for that.
	for _, silent := range []int{0, 1, 2, 3, 5} {
		t.Run(fmt.Sprintf("the balance with %d of 5 nodes of the empty group", silent), func(t *testing.T) {
			h, objects, _ := demandHarness(t, []testGroup{sizedDownGroup("workers-a", "dc-a", 5), sizedDownGroup("workers-b", "dc-b", 5)}, nil)
			gaugesByDC(h, map[string]dcUse{"dc-a": {ready: 5, allocated: 90}, "dc-b": {ready: 5, allocated: 0}})
			c := &raisedCluster{t: t, h: h, objects: objects}
			c.join(5)
			nodes, err := readGroupNodes(h.store)
			must.NoError(t, err)
			c.busy(nodes.marked["workers-a"]...)
			var other []*structs.Node
			for range 5 {
				node := mock.Node()
				node.Datacenter, node.NodePool, node.NodeClass = "dc-b", "workers", ""
				node.Meta = map[string]string{structs.NodeMetaNodeGroup: "workers-b"}
				c.objects.index++
				must.NoError(t, h.store.UpsertNode(structs.MsgTypeTestSetup, c.objects.index, node))
				other = append(other, node)
			}
			c.setUnheard(other[:silent]...)
			for look := 0; look < 60 && c.scale("workers-a")+c.scale("workers-b") == 10; look++ {
				c.lookEach(1, 0)
			}
			must.Eq(t, int64(5), c.scale("workers-a"))
			if silent == 5 {
				must.Eq(t, int64(5), c.scale("workers-b"))
			} else {
				must.Eq(t, int64(4), c.scale("workers-b"))
			}
		})
	}
	t.Run("the nodes that would take its work", func(t *testing.T) {
		m, scaler, _ := heldCluster(t, 12, knowsList)
		c := &raisedCluster{t: t, h: m.h, objects: scaler.fakeObjectScaler}
		other := mock.Node() // the work of n0 can run there, as it has the name
		other.Name, other.Datacenter, other.NodePool, other.NodeClass = "n0", "dc-a", "workers", ""
		must.NoError(t, other.ComputeClass())
		c.objects.index++
		must.NoError(t, m.h.store.UpsertNode(structs.MsgTypeTestSetup, c.objects.index, other))
		c.setUnheard(other)
		c.lookEach(60, 0)
		must.Eq(t, int64(12), c.scale("workers-a"))
		must.Nil(t, heldOf(scaler)) // that is not known
		c.setUnheard()
		c.lookEach(1, 0)
		must.Eq(t, int64(11), c.scale("workers-a"))
		must.StrContains(t, fmt.Sprint(scaler.status("workers-a")[scaleDownNodesKey]), "name:n0")
	})
}
