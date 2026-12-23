// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package autoscaler

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/bacanoo-io/norca/norca/ci"
	"github.com/bacanoo-io/norca/norca/norca/structs"
	"github.com/shoenig/test/must"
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
	must.Eq(t, any(c.nodes[0].ID), held["node"])
	must.StrContains(t, held["message"].(string), "of job pinned-n0 on the node n0 has no other place")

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
	writes := scaler.statusWrites
	c.h.newRunner()
	c.look(100)
	must.Eq(t, 1, events.count(structs.TypeScalingNodeBlocked))
	must.Eq(t, writes, scaler.statusWrites)
	must.Eq(t, any("True"), heldOf(scaler)["status"])

	// The nodes are in use again.
	gaugesByDC(c.h, map[string]dcUse{"dc-a": {ready: 12, allocated: 90}})
	c.look(25)
	must.Eq(t, any("False"), heldOf(scaler)["status"])
	must.MapEmpty(t, scaledTo(scaler.fakeObjectScaler))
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
