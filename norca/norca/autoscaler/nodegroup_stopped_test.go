// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package autoscaler

import (
	"fmt"
	"testing"

	"github.com/bacanoo-io/norca/norca/ci"
	"github.com/shoenig/test/must"
)

// stoppedReasons are those the operator gives JoinFailing: the time of the next try is to
// come, a node joins, and the time is over.
var stoppedReasons = []string{"TooManyFailures", "WaitingForJoin", "RetryDue"}

// setStopped sets the status that the operator writes of a stopped group whose scale it has
// seen. joining nodes have a machine, and slow says that the one that is tried takes long.
func (c *raisedCluster) setStopped(group, reason string, joining int, slow bool) {
	c.t.Helper()
	c.setObserved(group)
	c.objects.setStatus(group, map[string]any{
		"joining": float64(joining),
		"nodes":   []any{map[string]any{"instance": "i-1", "slow": slow}},
		"conditions": []any{
			map[string]any{"type": condJoinFailing, "status": "True", "reason": reason, "message": "3 nodes in a row did not join"},
			map[string]any{"type": condProvisioned, "status": "False", "reason": condJoinFailing, "message": "short"},
		},
	})
}

// A healthy group that can take the work gets all of it at the first look, whatever the
// expander says of the one that has stopped, also when the time to its next try is over.
func TestStopped_HealthyGroupTakesAll(t *testing.T) {
	ci.Parallel(t)
	for _, reason := range stoppedReasons {
		t.Run(reason, func(t *testing.T) {
			c := refusedCluster(t, "workers-a", "workers-b")
			c.setSpec("workers-a", "replicas", float64(3))
			c.objects.setStatus("workers-a", map[string]any{"replicas": float64(3)})
			c.setWork(bigWork(8, "dc-a"))
			c.setStopped("workers-b", reason, 0, false)
			c.looks(1)
			must.Eq(t, int64(1), c.scale("workers-b"))
			must.Eq(t, int64(11), c.scale("workers-a"))
		})
	}
}

// The other groups come first also when their nodes are missing.
func TestStopped_AfterADegradedGroup(t *testing.T) {
	ci.Parallel(t)
	c := refusedCluster(t, "workers-a", "workers-b")
	c.setWork(nil)
	c.setSpec("workers-a", "replicas", float64(3))
	c.setStopped("workers-b", "RetryDue", 0, false)
	c.looks(10)
	c.setWork(bigWork(2, "dc-a"))
	c.looks(1)
	must.Eq(t, int64(1), c.scale("workers-b"))
	must.Eq(t, int64(5), c.scale("workers-a"))
}

// Only the stopped group is left for the work. Its scale asks for the nodes of the work and
// stays there through the tries, and the work counts as one that no node helps for now.
func TestStopped_ScaleStaysWhileTheWorkWaits(t *testing.T) {
	ci.Parallel(t)
	for _, others := range []int{0, 1} {
		t.Run(fmt.Sprintf("%d groups at their maximum", others), func(t *testing.T) {
			groups := []string{"workers-a", "workers-b"}[:1+others]
			c := refusedCluster(t, groups...)
			if others > 0 {
				c.setSpec("workers-b", "max", float64(1))
			}
			c.setWork(nil)
			c.setStopped("workers-a", "TooManyFailures", 0, false)
			c.looks(1)
			c.setWork(bigWork(3, "dc-a"))
			must.Eq(t, int64(4), c.looks(1))
			for range 5 {
				for _, step := range []struct {
					reason  string
					joining int
					slow    bool
				}{{"TooManyFailures", 0, false}, {"RetryDue", 0, false}, {"WaitingForJoin", 1, false}, {"WaitingForJoin", 0, true}} {
					c.setStopped("workers-a", step.reason, step.joining, step.slow)
					for range 30 {
						must.Eq(t, int64(4), c.looks(1), must.Sprintf("%+v", step))
					}
					must.StrContains(t, c.h.runner.capacity.unhelped(targetKey{namespace: "default", job: "web", group: "g"}), "its nodes fail to join")
				}
			}
		})
	}
}

// The work is gone, or another group has taken it: the scale goes back to what it was, but not
// below one that a person set or the minimum.
func TestStopped_WorkIsGone(t *testing.T) {
	ci.Parallel(t)
	for _, tc := range []struct {
		name       string
		person, mi int
		want       int64
	}{
		{name: "raised for the work", want: 1},
		{name: "a person set it", person: 6, want: 6},
		{name: "a minimum", mi: 3, want: 3},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := refusedCluster(t, "workers-a")
			c.setWork(bigWork(3, "dc-a"))
			must.Eq(t, int64(4), c.looks(1))
			c.setStopped("workers-a", "TooManyFailures", 0, false)
			must.Eq(t, int64(4), c.looks(10))
			if tc.mi > 0 {
				c.setSpec("workers-a", "min", float64(tc.mi))
			}
			if tc.person > 0 {
				c.setSpec("workers-a", "replicas", float64(tc.person))
			}
			c.setWork(nil)
			must.Eq(t, tc.want, c.looks(2))
			must.Eq(t, tc.want, c.looks(600))
		})
	}
}

// A headroom that is short asks for its nodes once, however long nothing joins.
func TestStopped_HeadroomDoesNotClimb(t *testing.T) {
	ci.Parallel(t)
	for _, reason := range stoppedReasons {
		t.Run(reason, func(t *testing.T) {
			c := newRaisedCluster(t)
			c.setWork(nil)
			c.setSpec("workers-a", "headroom_nodes", float64(1))
			for range 12 {
				c.setStopped("workers-a", reason, 0, false)
				must.Eq(t, int64(2), c.looks(10))
			}
		})
	}
}

// The pool is at its maximum with the nodes that are there, so the other group has no room:
// the nodes that the stopped group waits for do not count, and leave none when they are given
// up. The work stays with the stopped group.
func TestStopped_PoolAtItsMaximum(t *testing.T) {
	ci.Parallel(t)
	c := refusedCluster(t, "workers-a", "workers-b")
	c.setSpec("workers-b", "max", float64(1))
	c.setWork(bigWork(3, "dc-a"))
	must.Eq(t, int64(4), c.looks(1))
	c.h.cfg.NodeScaling = &NodeScalingConfig{Pools: map[string]*NodePoolScaling{"workers": {MaxNodes: 2}}}
	c.h.newRunner()
	c.setSpec("workers-b", "max", float64(20))
	c.setStopped("workers-a", "TooManyFailures", 0, false)
	for range 20 {
		must.Eq(t, int64(4), c.looks(1))
	}
	must.Eq(t, int64(1), c.scale("workers-b"))
}
