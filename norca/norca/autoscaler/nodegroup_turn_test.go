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

// The operator of a is gone while its node is to join, so its status says so for good. Its turn
// ends after join.deadline and a few minutes, the same for each new leader, and the work goes to
// b, which can try a node. It does not come back while b has not tried.
func TestTurn_EndsWithoutAnAnswer(t *testing.T) {
	ci.Parallel(t)
	for _, tc := range []struct {
		deadline string
		most     time.Duration
	}{{"", 20 * time.Minute}, {"40m", 45 * time.Minute}} {
		c := refusedCluster(t, "workers-a", "workers-b")
		if tc.deadline != "" {
			c.setSpec("workers-a", "join", map[string]any{"deadline": tc.deadline})
		}
		c.setWork(bigWork(3, "dc-a"))
		c.setJoin("workers-a", reasonWaitingForJoin, 0)
		c.setJoin("workers-b", reasonRetryDue, 2*time.Hour)
		began := c.h.clock.Now()
		for range 120 {
			isOver := c.h.clock.Now().Sub(began) >= tc.most
			c.h.newRunner()
			c.looks(1)
			c.setObserved("workers-a")
			c.setObserved("workers-b")
			must.Eq(t, isOver, c.scale("workers-b") == 4)
			if isOver {
				c.setJoin("workers-b", reasonWaitingForJoin, 0)
			}
		}
		must.LessEq(t, int64(2), c.scale("workers-a"))
	}
}

// Two groups say that they can try a node, and never do. Each has its turn once, and then the
// third one gets it, whatever the names and the times are. When only the two are left, the
// work goes from one to the other once in each turn. Only one is asked at a time.
func TestTurn_TwoNeverAnswer(t *testing.T) {
	ci.Parallel(t)
	const turnLooks = 40 // 20 minutes
	for _, sound := range []string{"workers-a", "workers-b", "workers-c"} {
		c := refusedCluster(t, "workers-a", "workers-b", "workers-c")
		names := []string{"workers-a", "workers-b", "workers-c"}
		c.setWork(bigWork(3, "dc-a"))
		for i, name := range names {
			ago := time.Duration(5-i) * time.Hour
			if name == sound {
				ago = time.Hour // the last one
			}
			c.setJoin(name, reasonRetryDue, ago)
		}
		look := func() (asked string) {
			t.Helper()
			c.h.newRunner()
			c.looks(1)
			for _, name := range names {
				c.setObserved(name)
				if c.scale(name) > 1 {
					must.Eq(t, "", asked)
					asked = name
				}
			}
			return asked
		}
		looks := 0
		for look() != sound {
			looks++
			must.LessEq(t, 2*turnLooks+2, looks)
		}
		must.Greater(t, turnLooks, looks)

		// Its node does not join, and it can try none for a while.
		c.setJoin(sound, "TooManyFailures", 0)
		last, moves := look(), 0
		for range 4 * turnLooks {
			asked := look()
			must.NotEq(t, "", asked)
			if asked != last {
				moves++
			}
			last = asked
		}
		must.Between(t, 2, moves, 4)

		// Its time is over again: the turn that is on ends first.
		c.setJoin(sound, reasonRetryDue, time.Hour)
		looks = 0
		for look() != sound {
			looks++
			must.LessEq(t, turnLooks+1, looks)
		}
	}
}
