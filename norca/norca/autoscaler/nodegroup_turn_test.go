// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package autoscaler

import (
	"testing"
	"time"

	"github.com/bacanoo-io/norca/norca/ci"
	"github.com/shoenig/test/must"
)

// setJoin sets JoinFailing with the reason, and the time that status.join keeps: ago before now.
func (c *raisedCluster) setJoin(group, reason string, ago time.Duration) {
	c.t.Helper()
	joining := 0
	if reason == reasonWaitingForJoin {
		joining = 1
	}
	c.setStopped(group, reason, joining, false)
	c.objects.setStatus(group, map[string]any{"join": map[string]any{"since": c.h.clock.Now().Add(-ago).UTC().Format(time.RFC3339)}})
}

// Three groups have stopped, and each could take the work. It goes to the one that tries a
// node first, stays there while one is to join, and then goes to the next one. The names are
// against the order, and each look is that of a new leader.
func TestTurn_WorkGoesRound(t *testing.T) {
	ci.Parallel(t)
	c := refusedCluster(t, "workers-a", "workers-b", "workers-c")
	groups := []string{"workers-a", "workers-b", "workers-c"}
	hasWork := func(want string) {
		t.Helper()
		c.h.clock.Advance(5 * time.Minute) // the scales do not go up and down within a moment
		for range 5 {
			c.h.newRunner()
			c.looks(1)
			for _, name := range groups {
				if name == want {
					must.Eq(t, int64(4), c.scale(name), must.Sprint(name))
				} else {
					must.Eq(t, int64(1), c.scale(name), must.Sprint(name))
				}
			}
		}
	}
	c.setWork(bigWork(3, "dc-a"))
	c.setJoin("workers-a", "TooManyFailures", time.Minute)
	c.setJoin("workers-b", "TooManyFailures", 20*time.Minute)
	c.setJoin("workers-c", "TooManyFailures", 30*time.Minute)
	hasWork("workers-c")

	// The time of b is over, and it tries a node. Then that of c is over too, which has to wait.
	c.setJoin("workers-b", reasonRetryDue, time.Hour)
	hasWork("workers-b")
	c.setJoin("workers-b", reasonWaitingForJoin, 0)
	c.setJoin("workers-c", reasonRetryDue, 2*time.Hour)
	hasWork("workers-b")

	// It did not join.
	c.setJoin("workers-b", "TooManyFailures", 0)
	hasWork("workers-c")
	c.setJoin("workers-c", "TooManyFailures", 0)
	hasWork("workers-a")

	// A short interval comes before the others, also when it began later.
	c.setSpec("workers-c", "join", map[string]any{"retry_after": "10m"})
	hasWork("workers-c")

	// The nodes of a join again.
	c.objects.setStatus("workers-a", map[string]any{"conditions": provisioned("True", "Requested")})
	c.looks(1)
	must.Eq(t, int64(4), c.scale("workers-a"))
	must.Eq(t, int64(1), c.scale("workers-c"))
}

// Work goes to the first group as far as its maximum goes, and the rest to the next one.
func TestTurn_TheRestGoesToTheNext(t *testing.T) {
	ci.Parallel(t)
	c := refusedCluster(t, "workers-a", "workers-b")
	c.setSpec("workers-b", "max", float64(2))
	c.setWork(bigWork(3, "dc-a"))
	c.setJoin("workers-a", "TooManyFailures", 10*time.Minute)
	c.setJoin("workers-b", reasonRetryDue, time.Hour)
	c.looks(5)
	must.Eq(t, int64(2), c.scale("workers-b"))
	must.Eq(t, int64(3), c.scale("workers-a"))
}

// The provider makes no machine for the group of the turn, so it tries none. It is asked until
// it is the time of another group, and again when the node of that one did not join.
func TestTurn_ProviderRefuses(t *testing.T) {
	ci.Parallel(t)
	c := refusedCluster(t, "workers-a", "workers-b")
	c.setWork(bigWork(3, "dc-a"))
	c.setJoin("workers-a", reasonRetryDue, 2*time.Hour)
	c.setJoin("workers-b", "TooManyFailures", 10*time.Minute)
	c.looks(1)
	must.Eq(t, int64(4), c.scale("workers-a"))
	c.setObserved("workers-a")
	c.objects.setStatus("workers-a", map[string]any{"conditions": append(provisioned("False", "Quota"),
		map[string]any{"type": condJoinFailing, "status": "True", "reason": reasonRetryDue, "message": "3 nodes in a row did not join"})})
	for range 10 {
		must.Eq(t, int64(4), c.looks(1))
	}
	c.setJoin("workers-b", reasonRetryDue, time.Hour)
	c.looks(1)
	must.Eq(t, int64(1), c.scale("workers-a"))
	must.Eq(t, int64(4), c.scale("workers-b"))

	c.setJoin("workers-b", reasonWaitingForJoin, 0)
	c.setJoin("workers-a", reasonRetryDue, 2*time.Hour)
	c.looks(30)
	must.Eq(t, int64(4), c.scale("workers-b"))
	c.setJoin("workers-b", "TooManyFailures", 0)
	must.Eq(t, int64(4), c.looks(1))
	must.Eq(t, int64(1), c.scale("workers-b"))
}

// A pool that counts the scales is full with what the last group asks for. It is taken back
// first, and the next look gives the room to the group of the turn. A scale that a person set
// is not taken back: then the work stays where it is.
func TestTurn_PoolThatCountsTheScales(t *testing.T) {
	ci.Parallel(t)
	for _, byPerson := range []bool{false, true} {
		c := refusedCluster(t, "workers-a", "workers-b")
		c.h.cfg.NodeScaling = &NodeScalingConfig{Pools: map[string]*NodePoolScaling{"workers": {MaxNodes: 5, MaxNodesCounts: MaxNodesCountsSpec}}}
		c.h.newRunner()
		c.setWork(bigWork(3, "dc-a"))
		c.setJoin("workers-a", reasonRetryDue, time.Hour)
		c.setJoin("workers-b", "TooManyFailures", 10*time.Minute)
		if byPerson {
			c.setWork(nil)
			c.setSpec("workers-a", "replicas", float64(4))
			c.setJoin("workers-a", reasonRetryDue, time.Hour)
			c.looks(1)
			c.setWork(bigWork(3, "dc-a"))
		}
		c.looks(1)
		must.Eq(t, int64(4), c.scale("workers-a"))

		c.setJoin("workers-a", "TooManyFailures", 0)
		c.setJoin("workers-b", reasonRetryDue, time.Hour)
		for range 4 {
			c.looks(1)
			must.LessEq(t, int64(5), c.scale("workers-a")+c.scale("workers-b"))
		}
		if byPerson {
			must.Eq(t, int64(4), c.scale("workers-a"))
			continue
		}
		must.Eq(t, int64(1), c.scale("workers-a"))
		must.Eq(t, int64(4), c.scale("workers-b"))
	}
}

// Most nodes of a are down, and its operator replaces them one after the other. It keeps a
// replacement that does not join, so a nearly always has one without a node. That is no try of
// its turn: b gets the work when its time is over.
func TestTurn_ReplacementIsNoTry(t *testing.T) {
	ci.Parallel(t)
	for _, isSlow := range []bool{false, true} {
		c := refusedCluster(t, "workers-a", "workers-b")
		c.setWork(bigWork(3, "dc-a"))
		c.setJoin("workers-b", "TooManyFailures", 10*time.Minute)
		c.setJoin("workers-a", "TooManyFailures", 20*time.Minute)
		joining := 1
		if isSlow {
			joining = 0
		}
		c.setStopped("workers-a", "TooManyFailures", joining, isSlow)
		must.Greater(t, 1, c.looks(1))

		c.setJoin("workers-b", reasonRetryDue, time.Hour)
		c.looks(1)
		must.Eq(t, int64(4), c.scale("workers-b"))
		must.LessEq(t, int64(2), c.scale("workers-a"))
	}
}
