// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package autoscaler

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/bacanoo-io/norca/norca/ci"
	"github.com/bacanoo-io/norca/norca/norca/mock"
	"github.com/bacanoo-io/norca/norca/norca/structs"
	"github.com/shoenig/test/must"
)

// raisedCluster is a node group whose nodes are in the state, and blocked work of 2
// allocations that fill a node each.
type raisedCluster struct {
	t       *testing.T
	h       *harness
	objects *fakeObjectScaler
	made    int
	looked  int // by lookEach
	// broken says that the driver of the nodes that join is unhealthy.
	broken bool
}

func newRaisedCluster(t *testing.T) *raisedCluster {
	h, objects, _ := demandHarness(t, []testGroup{{name: "workers-a", dc: "dc-a", spec: map[string]any{"max": float64(20)}}},
		bigWork(2, "dc-a"))
	c := &raisedCluster{t: t, h: h, objects: objects}
	c.join(1)
	c.place("other", c.made)
	return c
}

// join lets n nodes of the group join, and the operator report them.
func (c *raisedCluster) join(n int) {
	c.t.Helper()
	for range n {
		c.made++
		node := mock.Node()
		node.Name, node.Datacenter, node.NodePool, node.NodeClass = fmt.Sprintf("n%d", c.made), "dc-a", "workers", ""
		node.Meta = map[string]string{structs.NodeMetaNodeGroup: "workers-a"}
		if c.broken {
			for _, driver := range node.Drivers {
				driver.Healthy = false
			}
		}
		c.objects.index++
		must.NoError(c.t, c.h.store.UpsertNode(structs.MsgTypeTestSetup, c.objects.index, node))
	}
	c.objects.setStatus("workers-a", map[string]any{"replicas": float64(c.made), "joining": float64(0)})
}

// place puts an allocation of the group g of a job on the node with the number.
func (c *raisedCluster) place(job string, number int) {
	c.t.Helper()
	nodes, err := c.h.store.Nodes(nil)
	must.NoError(c.t, err)
	for raw := nodes.Next(); raw != nil; raw = nodes.Next() {
		node := raw.(*structs.Node)
		if node.Name != fmt.Sprintf("n%d", number) {
			continue
		}
		alloc := mock.Alloc()
		alloc.NodeID, alloc.JobID, alloc.TaskGroup, alloc.Namespace = node.ID, job, "g", "default"
		alloc.ClientStatus = structs.AllocClientStatusPending
		c.objects.index++
		must.NoError(c.t, c.h.store.UpsertAllocs(structs.MsgTypeTestSetup, c.objects.index, []*structs.Allocation{alloc}))
		return
	}
	c.t.Fatalf("no node %d", number)
}

// looks looks at the blocked work n times, 30 seconds apart, and returns the scale.
func (c *raisedCluster) looks(n int) int64 {
	c.t.Helper()
	for range n {
		must.NoError(c.t, c.h.runner.scaleForDemand(context.Background()))
		c.h.clock.Advance(30 * time.Second)
	}
	return specReplicas(c.t, c.h, "workers-a")
}

// joinAll lets the nodes join that are missing.
func (c *raisedCluster) joinAll() {
	c.t.Helper()
	c.join(int(specReplicas(c.t, c.h, "workers-a")) - c.made)
}

func (c *raisedCluster) givenUp() bool {
	byGroup := c.h.runner.raisedFor[blockedWork{"default", "web", "g"}]
	return byGroup["workers-a"] != nil && byGroup["workers-a"].isStuck || len(c.h.runner.noPlaceFor["workers-a"]) > 0
}

// A node that joined for blocked work and gets none for two minutes is the evidence
// that more of them do not help. The operator of the test reports the nodes that it
// asked for as joined at once.
func TestRaised_IdleNodeEndsTheGrowth(t *testing.T) {
	ci.Parallel(t)
	for _, broken := range []bool{false, true} {
		t.Run(fmt.Sprintf("broken driver %t", broken), func(t *testing.T) {
			c := newRaisedCluster(t)
			c.broken = broken
			must.Eq(t, int64(3), c.looks(1)) // 1 and a node for each allocation
			c.joinAll()
			must.Eq(t, int64(3), c.looks(3))
			must.False(t, c.givenUp()) // the scheduler has 2 minutes
			must.Eq(t, int64(3), c.looks(20))
			must.True(t, c.givenUp())
		})
	}
}

// The nodes that joined are taken by other work: that is no evidence against the group,
// so more is asked for, but not without an end.
func TestRaised_NodesTakenByOthers(t *testing.T) {
	ci.Parallel(t)
	c := newRaisedCluster(t)
	rounds := 0
	for ; rounds < 20; rounds++ {
		if c.looks(1); int64(c.made) == specReplicas(t, c.h, "workers-a") {
			break
		}
		for n := c.made + 1; n <= int(specReplicas(t, c.h, "workers-a")); n++ {
			c.join(1)
			c.place("other", n)
		}
	}
	must.Eq(t, maxVain, rounds)
	must.True(t, c.givenUp())
	// 2 in the first round and in the second, one at a time after the nodes of a round
	// were followed by more and took none.
	must.Eq(t, 1+2+2+maxVain-2, c.made)

	// An allocation of the work gets a place on the oldest node, which was not added for it.
	c.place("web", 1)
	must.Eq(t, int64(c.made), c.looks(1))

	// The others leave a node of the first round, and an allocation of the work gets a place
	// there: the group is tried again with one node, and with all that are needed once that
	// one took some of the work. A new leader knows which nodes were added for it.
	c.h.newRunner()
	c.place("web", 2)
	must.Eq(t, int64(c.made+1), c.looks(1))
	c.joinAll()
	c.place("web", c.made)
	must.Eq(t, int64(c.made+2), c.looks(1))
}

// The nodes that join are broken, and the allocation that runs on the older node fails and is
// placed there again and again. That says nothing of the nodes that are made now, also to a
// new leader.
func TestRaised_OlderNodeSaysNothing(t *testing.T) {
	ci.Parallel(t)
	c := newRaisedCluster(t)
	c.broken = true
	must.Eq(t, int64(3), c.looks(1))
	c.joinAll()
	for round := range 20 {
		if round%5 == 4 {
			c.h.newRunner()
		}
		c.place("web", 1)
		must.Eq(t, int64(3), c.looks(5), must.Sprint("round ", round))
	}
	must.True(t, c.givenUp())
}

// One of the two allocations got a place on the nodes that joined, which are full: the
// other needs a node still.
func TestRaised_ProgressAsksForTheRest(t *testing.T) {
	ci.Parallel(t)
	c := newRaisedCluster(t)
	must.Eq(t, int64(3), c.looks(1))
	c.joinAll()
	c.place("web", 2)
	c.place("other", 3)
	c.h.deps.BlockedDemand = func() map[[2]string][]Unplaced { return bigWork(1, "dc-a") }
	must.Eq(t, int64(4), c.looks(1))
}

// What is given up is kept in the status of the group: a new leader does not buy the
// nodes again.
func TestRaised_NewLeader(t *testing.T) {
	ci.Parallel(t)
	c := newRaisedCluster(t)
	c.looks(1)

	// The leader changes before the nodes join.
	c.h.newRunner()
	c.joinAll()
	must.Eq(t, int64(3), c.looks(20))
	must.True(t, c.givenUp())

	// It changes when the group was given up, and the idle nodes are gone.
	nodes, err := c.h.store.Nodes(nil)
	must.NoError(t, err)
	var idle []string
	for raw := nodes.Next(); raw != nil; raw = nodes.Next() {
		if node := raw.(*structs.Node); node.Name != "n1" {
			idle = append(idle, node.ID)
		}
	}
	c.objects.index++
	must.NoError(t, c.h.store.DeleteNode(structs.MsgTypeTestSetup, c.objects.index, idle))
	c.objects.setStatus("workers-a", map[string]any{"replicas": float64(3)})
	c.h.newRunner()
	must.Eq(t, int64(3), c.looks(20))

	// The maximum says nothing of the place on a node.
	c.setSpec("workers-a", "max", float64(30))
	must.Eq(t, int64(3), c.looks(20))
}

// Work that cannot be shown to fit a new node for a while, or that is not blocked for a
// while, is still the same work: a group that was given up for it is so afterwards as well.
func TestRaised_KeptWhileUnverifiable(t *testing.T) {
	ci.Parallel(t)
	for _, isBlocked := range []bool{true, false} {
		t.Run(fmt.Sprintf("blocked meanwhile %t", isBlocked), func(t *testing.T) {
			c := newRaisedCluster(t)
			c.looks(1)
			c.joinAll()
			c.looks(20)
			must.True(t, c.givenUp())

			c.h.deps.BlockedDemand = func() map[[2]string][]Unplaced {
				work := bigWork(2, "dc-a")
				for key := range work {
					if !isBlocked {
						return nil
					}
					work[key][0].Unverifiable = "a check"
				}
				return work
			}
			c.looks(30)
			must.True(t, c.givenUp())
		})
	}
}

func (c *raisedCluster) setSpec(name, field string, value any) {
	c.t.Helper()
	obj, err := c.h.store.CustomObjectByName(nil, structs.NodeScalingGroup, structs.NodeGroupKind, "", name)
	must.NoError(c.t, err)
	next := obj.Copy()
	next.Spec[field] = value
	c.objects.index++
	must.NoError(c.t, c.h.store.UpsertCustomObject(structs.MsgTypeTestSetup, c.objects.index, next, obj.ModifyIndex))
}

// What decides the nodes of the group changed: what is known of the old ones says nothing
// of the next, so one node is tried, also by a new leader.
func TestRaised_TemplateChanged(t *testing.T) {
	ci.Parallel(t)
	for name, tc := range map[string]struct {
		field string
		value any
		isNew bool
	}{
		"image":      {"node", map[string]any{"parameters": map[string]any{"image": "fixed"}}, true},
		"provider":   {"provider", "other", true},
		"generation": {"rolling", map[string]any{"generation": float64(2)}, true},
		"class":      {"node_class", "large", true},
		"weight":     {"weight", float64(3), false},
		"mode":       {"rolling", map[string]any{"mode": "paused"}, false},
	} {
		for _, isRestarted := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s restarted %t", name, isRestarted), func(t *testing.T) {
				c := newRaisedCluster(t)
				c.looks(1)
				c.joinAll()
				must.Eq(t, int64(3), c.looks(20))
				must.True(t, c.givenUp())
				if isRestarted {
					c.h.newRunner()
				}
				c.setSpec("workers-a", tc.field, tc.value)
				want := int64(3)
				if tc.isNew {
					want = 4
				}
				must.Eq(t, want, c.looks(1))
				if c.joinAll(); tc.isNew {
					must.Eq(t, want, c.looks(20))
					must.True(t, c.givenUp())
				}
			})
		}
	}
}
