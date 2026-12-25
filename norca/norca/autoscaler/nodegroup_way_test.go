// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package autoscaler

import (
	"fmt"
	"reflect"
	"testing"
	"time"

	"github.com/bacanoo-io/norca/norca/ci"
	"github.com/bacanoo-io/norca/norca/norca/autoscaler/sdk"
	"github.com/bacanoo-io/norca/norca/norca/mock"
	"github.com/bacanoo-io/norca/norca/norca/structs"
	"github.com/shoenig/test/must"
)

// setMade reports n machines of the group that were made ago before now and have no node.
func (c *raisedCluster) setMade(group string, n int, ago time.Duration) {
	c.t.Helper()
	var nodes []any
	for range n {
		nodes = append(nodes, map[string]any{"instance": "i", "state": "running",
			"created": c.h.clock.Now().Add(-ago).UTC().Format(time.RFC3339)})
	}
	c.setObserved(group)
	c.objects.setStatus(group, map[string]any{"joining": float64(n), "nodes": nodes})
}

// The provider refuses the machines of a, and b has stopped and tries a node, which is slow.
// While it is to join nobody asks a, so nothing says any more that a is refused. The work stays
// with b until its node has joined or failed, and then a is asked, once more before b.
func TestWay_ATryIsNotBrokenOff(t *testing.T) {
	ci.Parallel(t)
	c := refusedCluster(t, "workers-a", "workers-b")
	c.setSpec("workers-b", "replicas", float64(2)) // a is the smaller one
	c.objects.setStatus("workers-b", map[string]any{"replicas": float64(2)})
	c.setWork(bigWork(3, "dc-a"))
	c.setJoin("workers-b", "TooManyFailures", 50*time.Minute)
	c.looks(1)
	must.Eq(t, int64(4), c.scale("workers-a"))
	c.setObserved("workers-a")
	c.objects.setStatus("workers-a", map[string]any{"conditions": provisioned("False", "Quota")})
	c.looks(8)
	must.Eq(t, int64(4), c.scale("workers-a"))

	c.setJoin("workers-b", reasonRetryDue, time.Hour)
	c.looks(1)
	must.Eq(t, int64(5), c.scale("workers-b"))
	must.Eq(t, int64(1), c.scale("workers-a"))
	c.setObserved("workers-a")
	c.objects.setStatus("workers-a", map[string]any{"conditions": provisioned("True", "Requested")})
	c.setJoin("workers-b", reasonWaitingForJoin, 0)
	for i := range 2 * 17 { // 17 minutes
		if i == 10 {
			c.setStopped("workers-b", reasonWaitingForJoin, 0, true)
		}
		c.looks(1)
		must.Eq(t, int64(5), c.scale("workers-b"), must.Sprintf("look %d", i))
		must.Eq(t, int64(1), c.scale("workers-a"), must.Sprintf("look %d", i))
	}
	c.setJoin("workers-b", "TooManyFailures", 0)
	c.looks(1)
	must.Eq(t, int64(4), c.scale("workers-a"))
	must.Eq(t, int64(2), c.scale("workers-b"))
}

// Only a try that began before the time of the refused group came holds it up, so groups that
// try nodes one after the other do not keep it from being asked for good.
func TestWay_ALaterTryDoesNotHold(t *testing.T) {
	ci.Parallel(t)
	c := refusedCluster(t, "workers-a", "workers-b", "workers-c")
	c.setWork(nil)
	c.setJoin("workers-b", "TooManyFailures", 0)
	c.setJoin("workers-c", "TooManyFailures", 0)
	c.setWork(bigWork(3, "dc-a"))
	c.looks(1)
	c.setObserved("workers-a")
	c.objects.setStatus("workers-a", map[string]any{"conditions": provisioned("False", "Quota")})
	c.looks(8)
	c.setWork(nil)
	c.looks(1)
	c.objects.setStatus("workers-a", map[string]any{"conditions": provisioned("True", "Requested")})

	// b tries from now on, and c from the eighth minute, 5 minutes after it: both for themselves.
	isRefused := func() bool { return c.refusal("workers-a") != nil }
	c.setJoin("workers-b", reasonWaitingForJoin, 0)
	c.looks(24)
	c.setJoin("workers-c", reasonWaitingForJoin, 0)
	c.looks(14)
	must.True(t, isRefused())
	c.setJoin("workers-b", "TooManyFailures", 0)
	c.looks(1)
	must.False(t, isRefused())
}

// The operator of a is gone while two machines are to join, so its status says so for good. The
// nodes count until their time is over. Then the work goes to b. The scale of a is not taken
// back: there are machines for it, and an operator that is there after all, with a clock that is
// far behind, would delete them as nodes that are not needed, and never count that they failed.
func TestWay_OperatorIsGone(t *testing.T) {
	ci.Parallel(t)
	for _, tc := range []struct {
		deadline string
		most     time.Duration
	}{{"", 20 * time.Minute}, {"40m", 45 * time.Minute}} {
		c := refusedCluster(t, "workers-a", "workers-b")
		c.setSpec("workers-b", "replicas", float64(5))
		c.objects.setStatus("workers-b", map[string]any{"replicas": float64(5)})
		if tc.deadline != "" {
			c.setSpec("workers-a", "join", map[string]any{"deadline": tc.deadline})
		}
		c.setWork(bigWork(2, "dc-a"))
		c.looks(1)
		must.Eq(t, int64(3), c.scale("workers-a"))
		c.setMade("workers-a", 2, 0)
		c.looks(int(tc.most / (30 * time.Second)))
		must.Eq(t, int64(3), c.scale("workers-a"))
		must.Eq(t, int64(5), c.scale("workers-b"))
		c.looks(6)
		must.Eq(t, int64(7), c.scale("workers-b"))
		must.Eq(t, int64(3), c.scale("workers-a"))

		// The operator is back, and has deleted them.
		c.setObserved("workers-a")
		c.objects.setStatus("workers-a", map[string]any{"joining": float64(0), "nodes": nil,
			"conditions": provisioned("False", "Quota")})
		c.looks(6)
		must.Eq(t, int64(1), c.scale("workers-a"))
	}
}

// The nodes did join, and only the operator, which is gone, has not said so: they are there,
// and the scale is not taken back below them.
func TestWay_NodesJoinedWithoutTheOperator(t *testing.T) {
	ci.Parallel(t)
	c := refusedCluster(t, "workers-a", "workers-b")
	c.setSpec("workers-b", "replicas", float64(5))
	c.objects.setStatus("workers-b", map[string]any{"replicas": float64(5)})
	c.setWork(bigWork(2, "dc-a"))
	c.looks(1)
	c.setMade("workers-a", 2, 0)
	for range 3 {
		node := mock.Node()
		node.Datacenter, node.NodePool, node.NodeClass = "dc-a", "workers", ""
		node.Meta = map[string]string{structs.NodeMetaNodeGroup: "workers-a"}
		c.objects.index++
		must.NoError(t, c.h.store.UpsertNode(structs.MsgTypeTestSetup, c.objects.index, node))
	}
	c.setWork(nil)
	must.Eq(t, int64(3), c.looks(60))

	// Work for one node more: a does not make it, and b does.
	c.setObserved("workers-b")
	c.setWork(bigWork(1, "dc-a"))
	c.looks(8)
	must.Eq(t, int64(3), c.scale("workers-a"))
	must.Eq(t, int64(6), c.scale("workers-b"))
}

// The checks of the other groups count the pool as the blocked work does: nodes that are late
// take no room once the group counts by its nodes, unless they are there.
func TestWay_PoolMaximumCountsAlike(t *testing.T) {
	ci.Parallel(t)
	for name, tc := range map[string]struct {
		ago    time.Duration
		joined int
		want   int64
	}{
		"on their way": {ago: 19 * time.Minute, want: 5},
		"late":         {ago: 21 * time.Minute, want: 7},
		"joined":       {ago: 21 * time.Minute, joined: 3, want: 5},
	} {
		t.Run(name, func(t *testing.T) {
			c := refusedCluster(t, "workers-a", "workers-b")
			c.h.cfg.NodeScaling = &NodeScalingConfig{Pools: map[string]*NodePoolScaling{
				"workers": {MaxNodes: 8, MaxNodesCounts: MaxNodesCountsReady}}}
			c.h.newRunner()
			c.setSpec("workers-a", "replicas", float64(3))
			c.setMade("workers-a", 2, tc.ago)
			for range tc.joined {
				node := mock.Node()
				node.Meta = map[string]string{structs.NodeMetaNodeGroup: "workers-a"}
				c.objects.index++
				must.NoError(t, c.h.store.UpsertNode(structs.MsgTypeTestSetup, c.objects.index, node))
			}
			obj, err := c.h.store.CustomObjectByName(nil, structs.NodeScalingGroup, structs.NodeGroupKind, "", "workers-b")
			must.NoError(t, err)
			must.Eq(t, tc.want, checkPoolCap(c.h.store, c.h.cfg.NodeScaling, obj,
				map[string]string{"workers-a": "its nodes are missing"}, c.h.clock.Now()))
		})
	}
}

// Work comes and goes within minutes, and no machine is made for it. The scale follows it each
// time: what nobody made is no change of direction.
func TestWay_NeverMadeIsNoOscillation(t *testing.T) {
	ci.Parallel(t)
	c := refusedCluster(t, "workers-a")
	c.setJoin("workers-a", "TooManyFailures", 0)
	for i := range 4 {
		c.setWork(bigWork(3, "dc-a"))
		c.looks(1)
		c.setObserved("workers-a")
		must.Eq(t, int64(4), c.scale("workers-a"), must.Sprintf("round %d", i))
		c.setWork(nil)
		c.looks(1)
		c.setObserved("workers-a")
		must.Eq(t, int64(1), c.scale("workers-a"), must.Sprintf("round %d", i))
	}
	must.Eq(t, 0, c.h.runner.exec.suspendedCount(c.h.clock.Now()))
}

// Nodes that a check takes away and asks for again still suspend the group, also when a scale
// was taken back in between.
func TestWay_RealChangesStillOscillate(t *testing.T) {
	ci.Parallel(t)
	c := refusedCluster(t, "workers-a")
	now := c.h.clock.Now()
	n, m := int64(3), int64(1)
	event := func(count, previous int64, meta map[string]any) *structs.ScalingEvent {
		meta[metaKeyEngine] = structs.ScalingPolicyEngineBuiltin
		return &structs.ScalingEvent{Time: now.UnixNano(), Count: &count, PreviousCount: previous, Meta: meta}
	}
	target := &targetState{events: []*structs.ScalingEvent{ // the newest first
		event(n, m, map[string]any{}),
		event(m, n, map[string]any{metaKeyTakenBack: "true"}),
		event(n, m, map[string]any{}),
		event(m, n, map[string]any{}),
		event(n, m, map[string]any{}),
	}}
	dirs := target.recentDirections(now.Add(-time.Minute))
	must.Eq(t, []sdk.ScaleDirection{sdk.ScaleDirectionUp, sdk.ScaleDirectionDown, sdk.ScaleDirectionUp, sdk.ScaleDirectionUp}, dirs)
	must.Eq(t, metaKeyTakenBack, ReservedMetaKey(map[string]string{metaKeyTakenBack: "true"}))
}

// refusal returns status.refusal of the group, nil without one.
func (c *raisedCluster) refusal(group string) map[string]any {
	obj, err := c.h.store.CustomObjectByName(nil, structs.NodeScalingGroup, structs.NodeGroupKind, "", group)
	must.NoError(c.t, err)
	return asMap(obj.Status["refusal"])
}

// lookEach looks n times, with a new leader before each of the looks that count a multiple of
// each, 0 for none.
func (c *raisedCluster) lookEach(n, each int) {
	c.t.Helper()
	for range n {
		if c.looked++; each > 0 && c.looked%each == 0 {
			c.h.newRunner()
		}
		c.looks(1)
	}
}

// refuseA lets the provider refuse the machines of a while b has stopped, and gives the work to
// b, whose try is due by then. The scale of a is taken back, so nobody asks it any more.
func refuseA(t *testing.T, each int) *raisedCluster {
	t.Helper()
	c := refusedCluster(t, "workers-a", "workers-b")
	c.setSpec("workers-b", "replicas", float64(2)) // a is the smaller one
	c.objects.setStatus("workers-b", map[string]any{"replicas": float64(2)})
	c.setWork(bigWork(3, "dc-a"))
	c.setJoin("workers-b", "TooManyFailures", 50*time.Minute)
	c.lookEach(1, each)
	must.Eq(t, int64(4), c.scale("workers-a"))
	c.setObserved("workers-a")
	c.objects.setStatus("workers-a", map[string]any{"conditions": provisioned("False", "Quota")})
	c.lookEach(8, each)
	must.Eq(t, int64(4), c.scale("workers-a"))
	c.setJoin("workers-b", reasonRetryDue, time.Hour)
	c.lookEach(1, each)
	must.Eq(t, int64(5), c.scale("workers-b"))
	must.Eq(t, int64(1), c.scale("workers-a"))
	c.setObserved("workers-a")
	c.objects.setStatus("workers-a", map[string]any{"conditions": provisioned("True", "Requested")})
	return c
}

// A new leader knows what the one before knew of a group that its provider refused: it does not
// ask it again in the middle of the try of another one, and it counts the 2 minutes on.
func TestWay_NewLeaderKnowsTheRefusal(t *testing.T) {
	ci.Parallel(t)
	for name, each := range map[string]int{"each look": 1, "each 5 minutes": 10, "once in the try": 25} {
		t.Run(name, func(t *testing.T) {
			c := refuseA(t, each)
			c.setJoin("workers-b", reasonWaitingForJoin, 0)
			for i := range 2 * 17 { // 17 minutes
				c.lookEach(1, each)
				must.Eq(t, int64(5), c.scale("workers-b"), must.Sprintf("look %d", i))
				must.Eq(t, int64(1), c.scale("workers-a"), must.Sprintf("look %d", i))
			}
			c.setJoin("workers-b", "TooManyFailures", 0)
			c.lookEach(1, each)
			must.Eq(t, int64(4), c.scale("workers-a"))
			must.Eq(t, int64(2), c.scale("workers-b"))
		})
	}
}

// What ends the refusal: nodes, another template, and time, also when its operator is gone.
func TestWay_WhatEndsTheRefusal(t *testing.T) {
	ci.Parallel(t)
	for name, tc := range map[string]struct {
		do    func(c *raisedCluster)
		looks int
		want  bool
	}{
		"nothing":             {looks: 18, want: true},
		"its time":            {looks: 21},
		"nodes join":          {do: func(c *raisedCluster) { c.objects.setStatus("workers-a", map[string]any{"joining": float64(1)}) }, looks: 1},
		"a node has come":     {do: func(c *raisedCluster) { c.objects.setStatus("workers-a", map[string]any{"replicas": float64(2)}) }, looks: 1},
		"another template":    {do: func(c *raisedCluster) { c.setSpec("workers-a", "node", map[string]any{"image": "new"}) }, looks: 1},
		"another provider":    {do: func(c *raisedCluster) { c.setSpec("workers-a", "provider", "other") }, looks: 1},
		"other fields do not": {do: func(c *raisedCluster) { c.setSpec("workers-a", "max", float64(19)) }, looks: 1, want: true},
		"a leader with a clock ahead": {do: func(c *raisedCluster) {
			c.objects.setStatus("workers-a", map[string]any{"refusal": map[string]any{"since": "2099-01-01T00:00:00Z",
				"ended": "2099-01-01T00:00:00Z", "ready": float64(1), "template": c.refusal("workers-a")["template"]}})
		}, looks: 22},
	} {
		t.Run(name, func(t *testing.T) {
			c := refuseA(t, 0)
			c.setWork(nil)
			c.setJoin("workers-b", "TooManyFailures", 0)
			c.looks(1)
			must.NotNil(t, c.refusal("workers-a"))
			must.NotEq(t, "", asString(c.refusal("workers-a")["ended"]))
			if tc.do != nil {
				tc.do(c)
			}
			c.looks(tc.looks)
			must.Eq(t, tc.want, c.refusal("workers-a") != nil, must.Sprint(c.refusal("workers-a")))
		})
	}
}

// refusalCounter counts the writes that change status.refusal.
type refusalCounter struct {
	*fakeObjectScaler
	writes int
}

func (c *refusalCounter) UpdateObjectStatus(args *structs.CustomObjectStatusRequest) error {
	_, obj := c.object(args.Group, args.Kind, args.Namespace, args.Name)
	if !reflect.DeepEqual(obj.Status[refusalKey], args.Status[refusalKey]) {
		c.writes++
	}
	return c.fakeObjectScaler.UpdateObjectStatus(args)
}

// The refusal is written when something changes, not at each look and not for each request that
// the operator tells of: not at all while no other group can take the work. When all groups are
// refused the work goes from one to the next, and each refusal is written three times: when it
// begins, when the scale is taken back, and when it is over.
func TestWay_WritesOfTheRefusal(t *testing.T) {
	ci.Parallel(t)
	for name, tc := range map[string]struct {
		groups  int
		isAlone bool // each group has a job of its own, which only it can take
	}{
		"one group": {groups: 1, isAlone: true}, "50 groups, each alone": {groups: 50, isAlone: true},
		"2 groups": {groups: 2}, "50 groups": {groups: 50},
	} {
		t.Run(name, func(t *testing.T) {
			var list []testGroup
			work := map[[2]string][]Unplaced{}
			for i := range tc.groups {
				g := testGroup{name: fmt.Sprintf("workers-%02d", i), dc: "dc-a"}
				if i == 0 {
					g.name = "workers-a"
				}
				if tc.isAlone {
					g.dc = "dc-" + g.name
				}
				if i == 0 || tc.isAlone {
					key := [2]string{g.dc, "workers"}
					work[key] = bigWork(3, g.dc)[key]
					work[key][0].Job = "web-" + g.dc
				}
				list = append(list, g)
			}
			h, objects, _ := demandHarness(t, list, work)
			counter := &refusalCounter{fakeObjectScaler: objects}
			h.deps.ObjectScaler = counter
			h.newRunner()
			c := &raisedCluster{t: t, h: h, objects: objects}
			looks := func(n int) {
				for i := range n {
					c.looks(1)
					for _, g := range list { // each operator asks its provider again
						conditions := provisioned("True", "Requested")
						if c.scale(g.name) > 1 {
							conditions = provisioned("False", "Quota")
							asMap(conditions[0])["message"] = fmt.Sprint("request ", i)
						}
						c.setObserved(g.name)
						objects.setStatus(g.name, map[string]any{"conditions": conditions})
					}
				}
			}
			looks(120)
			writes, scales := counter.writes, len(objects.requests())
			must.Positive(t, writes)
			looks(5 * 120)
			writes, scales = counter.writes-writes, len(objects.requests())-scales
			t.Logf("%d writes and %d changes of a scale in an hour", writes/5, scales/5)
			if tc.isAlone {
				must.Zero(t, writes)
			}
			must.LessEq(t, scales*3/2+3*tc.groups, writes)
			must.LessEq(t, 5*15*tc.groups, writes)
		})
	}
}

// A write that loses against the operator is made at the next look.
func TestWay_RefusalWriteIsLost(t *testing.T) {
	ci.Parallel(t)
	c := refuseA(t, 0)
	c.objects.isBusy = true
	c.looks(3)
	must.Eq(t, "", asString(c.refusal("workers-a")["ended"]))
	c.objects.isBusy = false
	c.looks(1)
	must.NotEq(t, "", asString(c.refusal("workers-a")["ended"]))
}

// Leaders whose clocks are hours apart change all the time. The refusal ends all the same, and
// begins again only with a sign.
func TestWay_LeadersWithOtherClocks(t *testing.T) {
	ci.Parallel(t)
	c := refuseA(t, 0)
	c.setWork(nil)
	c.setJoin("workers-b", "TooManyFailures", 0)
	c.looks(1)
	must.NotNil(t, c.refusal("workers-a"))
	last := 0
	for i := range 60 { // 30 minutes
		shift := []time.Duration{3 * time.Hour, -3 * time.Hour, 0}[i/4%3]
		c.h.clock.Advance(shift)
		c.h.newRunner()
		c.looks(1)
		c.h.clock.Advance(-shift)
		if c.refusal("workers-a") != nil {
			last = i
		}
	}
	must.Less(t, 25, last)
}
