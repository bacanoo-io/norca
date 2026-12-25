// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package autoscaler

import (
	"cmp"
	"slices"
	"strings"
	"time"
)

// Which group gets work that only groups can take whose nodes do not come. The expander
// compares groups whose nodes join; of those that have stopped (JoinFailing) it would name the
// same one at each look, and the others would never be tried, though their nodes may join by
// now. So they take turns: the group that tries a node keeps the work until that one has
// joined or failed, and then it goes to the one whose time comes next. The scale of a group
// moves when its turn begins and ends, not at each look.
//
// The order comes from status.join and the conditions, which the operator writes, so a new
// leader goes on with it. Only that the provider makes no machine for the group of the turn is
// kept in memory, as for any group (nodegroup_refused.go): a new leader waits refusedAfter
// for it once more.

// The reasons of JoinFailing that say how far a stopped group is with its next try.
const (
	reasonWaitingForJoin = "WaitingForJoin"
	reasonRetryDue       = "RetryDue"

	// defaultRetryAfter is join.retry_after of a group that does not name it.
	defaultRetryAfter = time.Hour
)

// turnClass is the first thing that the order goes by.
type turnClass int

const (
	turnSound   turnClass = iota // its nodes join
	turnTrial                    // stopped, and a node is to join
	turnDue                      // stopped, and it tries a node as soon as it is asked for one
	turnRefused                  // its provider makes no machine for now
	turnWaiting                  // stopped, and it tries none now
)

// turn is the place of a group in the order. at decides between stopped groups of one
// class: when the node was asked for that is to join, or when the next one is tried.
type turn struct {
	class turnClass
	at    time.Time
}

// readTurn sets the place of the group. isUnmade says that its provider makes no machine.
func (g *demandGroup) readTurn(spec, status map[string]any, isUnmade bool) {
	if !g.isStopped {
		if g.refused != "" {
			g.turn.class = turnRefused
		}
		return
	}
	// The time of the last failure, or of the request for the node that is to join.
	since, _ := time.Parse(time.RFC3339, asString(asMap(status["join"])["since"]))
	_, reason, _ := groupCondition(status, condJoinFailing)
	// The replacement of a node that is down (RepairHeld) is no try: it is kept, or followed by
	// the next one, for as long as the nodes are down. The reason is another one then.
	if reason == reasonWaitingForJoin {
		g.turn = turn{class: turnTrial, at: since}
		return
	}
	retryAfter, err := parseNodeDuration(asString(asMap(spec["join"])["retry_after"]))
	if err != nil || retryAfter <= 0 {
		retryAfter = defaultRetryAfter
	}
	g.turn = turn{class: turnWaiting, at: since.Add(retryAfter)}
	if reason == reasonRetryDue && !isUnmade {
		g.turn.class = turnDue
	}
}

// compareTurns orders the groups by their turn.
func compareTurns(a, b *demandGroup) int {
	return cmp.Or(cmp.Compare(a.turn.class, b.turn.class), a.turn.at.Compare(b.turn.at), strings.Compare(a.name, b.name))
}

// inTurn leaves of the groups that can take an allocation those whose turn it is: one stopped
// group, or the others, for the expander. room and open are the groups with room on a node
// that is on its way and with room for a new one, held those that have it once the groups
// behind them give up their nodes. isHeld says that the turn is of one of these.
func inTurn(room, open, held []*demandGroup) (roomNow, openNow []*demandGroup, isHeld bool) {
	all := slices.Concat(room, open, held)
	if !slices.ContainsFunc(all, func(g *demandGroup) bool { return g.isStopped }) {
		return room, open, false
	}
	first := slices.MinFunc(all, compareTurns)
	isBehind := func(g *demandGroup) bool {
		return g != first && (first.isStopped || g.turn.class != first.turn.class)
	}
	room, open = slices.DeleteFunc(room, isBehind), slices.DeleteFunc(open, isBehind)
	return room, open, len(room) == 0 && len(open) == 0
}

// heldBehind returns the nodes that the groups behind g ask for in its pool and that nothing
// needs once g takes the work: they are taken back in this look (withdraw).
func (d *demandRun) heldBehind(g *demandGroup) int64 {
	var n int64
	for _, other := range d.groups {
		if other.pool == g.pool && other.refused != "" && compareTurns(g, other) < 0 &&
			d.cfg.pool(g.pool).counted(other) == other.spec {
			n += d.notNeeded(other)
		}
	}
	return n
}
