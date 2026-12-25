// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package autoscaler

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/bacanoo-io/norca/norca/ci"
	"github.com/bacanoo-io/norca/norca/helper/uuid"
	"github.com/bacanoo-io/norca/norca/norca/mock"
	"github.com/bacanoo-io/norca/norca/norca/state"
	"github.com/bacanoo-io/norca/norca/norca/structs"
	"github.com/hashicorp/go-hclog"
	"github.com/shoenig/test/must"
)

// moveCluster is a state with nodes of 4000 MHz and 8192 MB in the group workers-a.
type moveCluster struct {
	t     testing.TB
	h     *harness
	nodes []*structs.Node
	index uint64
}

func newMoveCluster(t testing.TB, h *harness, nodes int) *moveCluster {
	c := &moveCluster{t: t, h: h, index: 6000}
	must.NoError(t, h.store.UpsertNodePools(structs.MsgTypeTestSetup, c.index, []*structs.NodePool{{Name: "workers"}}))
	for i := range nodes {
		node := mock.Node()
		node.Name, node.Datacenter, node.NodePool, node.NodeClass = fmt.Sprintf("n%d", i), "dc-a", "workers", ""
		node.Meta = map[string]string{structs.NodeMetaNodeGroup: "workers-a"}
		node.NodeResources.Cpu.CpuShares = 4000
		node.NodeResources.Memory.MemoryMB = 8192
		node.ReservedResources = nil
		must.NoError(t, node.ComputeClass())
		c.index++
		must.NoError(t, h.store.UpsertNode(structs.MsgTypeTestSetup, c.index, node))
		c.nodes = append(c.nodes, node)
	}
	return c
}

// run stores a service job whose allocations take memory (in MB) and run on the nodes
// with the numbers.
func (c *moveCluster) run(name string, memory int, setup func(*structs.Job), on ...int) *structs.Job {
	c.t.Helper()
	job := mock.Job()
	job.ID, job.Name, job.Datacenters, job.NodePool = name, name, []string{"dc-a"}, "workers"
	job.Constraints = nil
	tg := job.TaskGroups[0]
	tg.Name, tg.Count, tg.Networks, tg.Constraints, tg.Update = "g", len(on), nil, nil, nil
	tg.Tasks[0].Resources = &structs.Resources{CPU: 100, MemoryMB: memory}
	tg.Tasks[0].Services, tg.Services = nil, nil
	if setup != nil {
		setup(job)
	}
	c.index++
	must.NoError(c.t, c.h.store.UpsertJob(structs.MsgTypeTestSetup, c.index, nil, job))
	stored, err := c.h.store.JobByID(nil, job.Namespace, job.ID)
	must.NoError(c.t, err)
	var allocs []*structs.Allocation
	for i, n := range on {
		alloc := mock.Alloc()
		alloc.ID, alloc.Namespace, alloc.Job, alloc.JobID = uuid.Generate(), job.Namespace, stored, job.ID
		alloc.TaskGroup, alloc.Name = "g", structs.AllocName(job.ID, "g", uint(i))
		alloc.NodeID, alloc.NodeName, alloc.DeploymentID = c.nodes[n].ID, c.nodes[n].Name, ""
		alloc.ClientStatus = structs.AllocClientStatusPending
		alloc.AllocatedResources = &structs.AllocatedResources{
			Tasks: map[string]*structs.AllocatedTaskResources{tg.Tasks[0].Name: {
				Cpu: structs.AllocatedCpuResources{CpuShares: 100}, Memory: structs.AllocatedMemoryResources{MemoryMB: int64(memory)},
			}},
			Shared: structs.AllocatedSharedResources{DiskMB: int64(tg.EphemeralDisk.SizeMB)},
		}
		allocs = append(allocs, alloc)
	}
	c.index++
	must.NoError(c.t, c.h.store.UpsertAllocs(structs.MsgTypeTestSetup, c.index, allocs))
	return stored
}

// immovable says why the first node of the group stays, or with followsList all that one
// try looks at.
func (c *moveCluster) immovable(followsList bool) string {
	c.t.Helper()
	nodes, err := readGroupNodes(c.h.store)
	must.NoError(c.t, err)
	g := &demandGroup{name: "workers-a", members: nodes.of("workers-a", NodeGroupKey{}), followsList: followsList}
	d := &demandRun{r: c.h.runner, now: c.h.clock.Now()}
	_, held, err := d.mayLeave(g, &downCheck{stays: map[string]stay{}})
	must.NoError(c.t, err)
	if held == nil {
		return ""
	}
	return held.reason + "; refused for " + held.refused
}

func ownNode(job *structs.Job) {
	job.Constraints = []*structs.Constraint{{Operand: structs.ConstraintDistinctHosts}}
}

func TestImmovable(t *testing.T) {
	ci.Parallel(t)
	for _, tc := range []struct {
		name  string
		nodes int
		setup func(*moveCluster)
		want  string // a part of the reason, "" when the node may go
	}{
		{name: "no nodes are known"},
		{name: "an empty node goes", nodes: 2, setup: func(c *moveCluster) { c.run("web", 6000, nil, 0) }},
		{name: "there is room", nodes: 2, setup: func(c *moveCluster) { c.run("web", 2000, nil, 0, 1) }},
		{name: "there is none", nodes: 2, want: "work on its nodes has no other place (memory on 1 nodes)",
			setup: func(c *moveCluster) { c.run("web", 5000, nil, 0, 1) }},
		// Each of the two alone has a place, both together have not: 4000 MB are free.
		{name: "room for one of two", nodes: 2, want: "has no other place", setup: func(c *moveCluster) {
			c.run("web", 3000, nil, 0, 0)
			c.run("small", 1000, nil, 1, 1, 1, 1)
		}},
		{name: "each node has one of its own", nodes: 3, want: "has no other place; refused for distinct_hosts", setup: func(c *moveCluster) {
			c.run("own", 100, ownNode, 0, 1, 2)
		}},
		{name: "a protected node stays", nodes: 2, want: "has no other place", setup: func(c *moveCluster) {
			node := c.nodes[0].Copy()
			node.Meta[metaProtect] = "true"
			c.index++
			must.NoError(c.t, c.h.store.UpsertNode(structs.MsgTypeTestSetup, c.index, node))
			c.run("web", 5000, nil, 0, 1)
		}},
		{name: "a stopped job needs no place", nodes: 2, setup: func(c *moveCluster) {
			job := c.run("web", 5000, nil, 0, 1).Copy()
			job.Stop = true
			c.index++
			must.NoError(c.t, c.h.store.UpsertJob(structs.MsgTypeTestSetup, c.index, nil, job))
		}},
		{name: "system jobs need no place", nodes: 2, setup: func(c *moveCluster) {
			c.run("agent", 5000, func(job *structs.Job) { job.Type = structs.JobTypeSystem }, 0, 1)
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h, _, _ := demandHarness(t, []testGroup{{name: "workers-a", dc: "dc-a"}}, nil)
			c := newMoveCluster(t, h, tc.nodes)
			if tc.setup != nil {
				tc.setup(c)
			}
			if tc.want == "" {
				must.Eq(t, "", c.immovable(false))
			} else {
				must.StrContains(t, c.immovable(false), tc.want)
			}
		})
	}
}

// whyStays asks for the node with the number, with the time for the check.
func (c *moveCluster) whyStays(n int, limit time.Duration) string {
	c.t.Helper()
	d := &demandRun{r: c.h.runner, now: c.h.clock.Now()}
	m, err := d.placeFinder()
	must.NoError(c.t, err)
	m.time = limit
	allocs, err := m.plan.Allocs(c.nodes[n].ID)
	must.NoError(c.t, err)
	held, err := m.whyStays(leaver{node: c.nodes[n], allocs: allocs})
	must.NoError(c.t, err)
	if held == nil {
		return ""
	}
	return held.reason
}

// The work of a node that drains already needs a place too.
func TestImmovable_OtherNodeDrains(t *testing.T) {
	ci.Parallel(t)
	h, _, _ := demandHarness(t, []testGroup{{name: "workers-a", dc: "dc-a"}}, nil)
	c := newMoveCluster(t, h, 3)
	c.run("web", 5000, nil, 0, 1)
	must.Eq(t, "", c.whyStays(0, placesTime))
	c.index++
	must.NoError(t, h.store.UpdateNodeDrain(structs.MsgTypeTestSetup, c.index, c.nodes[1].ID,
		&structs.DrainStrategy{DrainSpec: structs.DrainSpec{Deadline: time.Hour}}, false, 1, nil, nil, ""))
	must.StrContains(t, c.whyStays(0, placesTime), "has no other place (memory on 1 nodes)")
}

// A node whose places were not found in time stays.
func TestImmovable_NoTime(t *testing.T) {
	ci.Parallel(t)
	h, _, _ := demandHarness(t, []testGroup{{name: "workers-a", dc: "dc-a"}}, nil)
	c := newMoveCluster(t, h, 2)
	c.run("web", 10, nil, 0)
	must.StrContains(t, c.whyStays(0, -time.Second), "the places for the work of a node were not found in")
}

// The first node that runs out of time ends the checks of a look, also those of the other
// groups: the work of the nodes that drain would take as long for each. A group that was
// not checked for this is the first one at the next look.
func TestScaleDown_NoTime(t *testing.T) {
	ci.Parallel(t)
	h, _, _ := demandHarness(t, []testGroup{{name: "workers-a", dc: "dc-a"}, {name: "workers-b", dc: "dc-a"}}, nil)
	c := newMoveCluster(t, h, 3)
	c.run("web", 10, nil, 0, 1, 2)
	groups := []*demandGroup{}
	for _, name := range []string{"workers-a", "workers-b"} {
		groups = append(groups, &demandGroup{name: name, members: c.nodes, followsList: true, waits: readWaits(&structs.CustomObject{}, h.clock.Now())})
	}
	look := func(limit time.Duration) (stays []bool, checked []int) {
		d := &demandRun{r: h.runner, now: h.clock.Now()}
		m, err := d.placeFinder()
		must.NoError(t, err)
		m.time = limit
		for _, g := range groups {
			stays = append(stays, d.staysFor(g))
			checked = append(checked, len(h.runner.downCheckOf(g).stays))
		}
		h.clock.Advance(30 * time.Second)
		return stays, checked
	}
	stays, checked := look(-time.Second)
	must.Eq(t, []bool{true, true}, stays)
	must.Eq(t, []int{1, 0}, checked)
	stays, _ = look(placesTime)
	must.Eq(t, []bool{true, false}, stays)
}

// Groups whose checks always take too long hold the others for a few looks only. The nodes
// of the others are empty, and every group has a pool of its own; the slow ones come first
// by name.
func TestScaleDown_LateGroups(t *testing.T) {
	ci.Parallel(t)
	const others = 2
	for _, tc := range []struct {
		name        string
		slow        int
		unneededFor string
		isAbove     bool // the slow groups are above the maximum of their window
	}{
		{name: "one", slow: 1, unneededFor: "10m"},
		{name: "one that is due at each look", slow: 1, unneededFor: "30s"},
		{name: "one above its window", slow: 1, unneededFor: "10m", isAbove: true},
		{name: "one above its window that is due at each look", slow: 1, unneededFor: "30s", isAbove: true},
		{name: "more than there are looks in unneeded_for", slow: 30, unneededFor: "10m"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var groups []testGroup
			use := map[string]dcUse{}
			for i := range tc.slow + others {
				name, dc := fmt.Sprintf("g%02d", i), fmt.Sprintf("dc-%02d", i)
				g := sizedDownGroup(name, dc, 2)
				g.spec["pool"] = name
				g.spec["policy"] = map[string]any{"scale_down": map[string]any{"unneeded_for": tc.unneededFor}}
				if tc.isAbove && i < tc.slow {
					g.spec["schedule"] = map[string]any{"low": map[string]any{"start": "* * * * *", "duration": "1h", "max": 1.0}}
				}
				groups = append(groups, g)
				use[dc] = dcUse{ready: 2, allocated: 5}
			}
			h, objects, _ := demandHarness(t, groups, nil)
			gaugesByDC(h, use)
			c := newMoveCluster(t, h, 2*len(groups))
			for i, node := range c.nodes {
				g := groups[i/2]
				n := node.Copy()
				n.Datacenter, n.NodePool, n.Meta = g.dc, g.name, map[string]string{structs.NodeMetaNodeGroup: g.name}
				must.NoError(t, n.ComputeClass())
				c.index++
				must.NoError(t, h.store.UpsertNode(structs.MsgTypeTestSetup, c.index, n))
				if i/2 < tc.slow {
					c.run("web-"+n.Name, 10, nil, i)
				}
			}
			unneededFor, err := time.ParseDuration(tc.unneededFor)
			must.NoError(t, err)
			looks := int(unneededFor/(30*time.Second)) + 1 + tc.slow + 1
			late := 0
			for range looks {
				groups, err := h.runner.readDemandGroups(h.clock.Now())
				must.NoError(t, err)
				d := &demandRun{r: h.runner, now: h.clock.Now(), groups: groups, cfg: h.runner.cfg.NodeScaling, unhelped: map[targetKey]string{},
					empty: map[string]bool{}, poolTotal: map[string]int64{}}
				for _, g := range groups {
					d.poolTotal[g.pool] += d.cfg.pool(g.pool).counted(g)
				}
				d.setReserves()
				m, err := d.placeFinder()
				must.NoError(t, err)
				m.time = -time.Second // no time for a node with work
				d.scaleDown()
				if m.isLate {
					late++
				}
				h.clock.Advance(30 * time.Second)
			}
			must.Positive(t, late)
			lowered := scaledTo(objects)
			t.Logf("%d of %d looks were late, lowered %v", late, looks, lowered)
			must.MapLen(t, others, lowered)
		})
	}
}

// A group that is unneeded is not lowered while the work of its node has no place. That
// is told once, and looked at again after unneeded_for.
func TestScaleDown_WorkWithoutAPlace(t *testing.T) {
	ci.Parallel(t)
	ctx := context.Background()
	h, objects, events := demandHarness(t, []testGroup{sizedDownGroup("workers-a", "dc-a", 2)}, nil)
	gaugesByDC(h, map[string]dcUse{"dc-a": {ready: 2, allocated: 5}})
	c := newMoveCluster(t, h, 2)
	c.run("web", 5000, nil, 0, 1)
	for range 100 {
		must.NoError(t, h.runner.scaleForDemand(ctx))
		h.clock.Advance(30 * time.Second)
	}
	must.MapEmpty(t, scaledTo(objects))
	told := 0
	for _, ev := range events.events {
		if ev.Direction == "down" {
			told++
			must.StrContains(t, ev.Reason, "workers-a is not lowered: work on its nodes has no other place (memory on 1 nodes)")
		}
	}
	must.Eq(t, 1, told)

	// The job is gone, and the node may go.
	c.index = 9000
	must.NoError(t, h.store.DeleteJob(c.index, structs.DefaultNamespace, "web"))
	for range 25 {
		must.NoError(t, h.runner.scaleForDemand(ctx))
		h.clock.Advance(30 * time.Second)
	}
	must.Eq(t, map[string]int64{"workers-a": 1}, scaledTo(objects))
}

// BenchmarkImmovable measures the check of one group in a region of 10000 nodes that
// are all 90 % full. The node that would go has 20 allocations. "none" is the worst
// case: no node has a place, and each is asked. With the list a few nodes are checked.
func BenchmarkImmovable(b *testing.B) {
	for _, tc := range []struct {
		name  string
		setup func(*structs.Job)
		moves bool
		list  bool
	}{
		{name: "place", moves: true},
		{name: "none", setup: func(job *structs.Job) { job.TaskGroups[0].Tasks[0].Resources.MemoryMB = 900 }},
		{name: "list", moves: true, list: true},
		{name: "none of the list", list: true},
	} {
		b.Run(tc.name, func(b *testing.B) {
			h := newBenchHarness(b)
			c := newMoveCluster(b, h, 10_000)
			for n := range c.nodes {
				if n > 0 {
					memory, count := 360, 21
					if tc.list && !tc.moves {
						memory, count = 860, 9 // no allocation of any node has another place
					}
					c.run(fmt.Sprintf("j%d", n), memory, nil, repeated(n, count)...)
				}
			}
			c.run("web", 20, tc.setup, repeated(0, 20)...)
			b.ReportAllocs()
			for b.Loop() {
				must.Eq(b, tc.moves, c.immovable(tc.list) == "")
			}
		})
	}
}

func repeated(n, times int) []int {
	out := make([]int, times)
	for i := range out {
		out[i] = n
	}
	return out
}

func newBenchHarness(b *testing.B) *harness {
	h := &harness{store: state.TestStateStore(b), clock: &fakeClock{now: time.Unix(1_700_000_000, 0)}, cfg: DefaultConfig()}
	h.deps = &Deps{State: func() *state.StateStore { return h.store }}
	host, err := newPluginHost(hclog.NewNullLogger(), h.cfg, h.deps, nil)
	must.NoError(b, err)
	h.runner = newRunner(hclog.NewNullLogger(), h.cfg, h.deps, h.clock.Now, host)
	return h
}
