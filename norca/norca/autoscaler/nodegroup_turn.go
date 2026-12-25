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
// A turn ends by itself after the time that a try can take at most (turnTime), whatever the
// status says: the operator of the group can be gone. For a node that is to join it counts from
// the request (status.join.since), else from the decision that asked for one (status.decision).
// A group whose turn ran out comes after all others that can try a node. Of those the one that
// was asked last for work comes last (status.raisedFor), so several groups that do not answer
// do not pass the turn among themselves.
//
// The order comes from status.join and the conditions, which the operator writes, so a new
// leader goes on with it. Only that the provider makes no machine for the group of the turn is
// kept in memory, as for any group (nodegroup_refused.go): a new leader waits refusedAfter
// for it once more.

// The reasons of JoinFailing that say how far a stopped group is with its next try.
const (
	reasonWaitingForJoin = "WaitingForJoin"
	reasonRetryDue       = "RetryDue"

	// defaultRetryAfter and defaultJoinDeadline are join.retry_after and join.deadline of a
	// group that does not name them.
	defaultRetryAfter   = time.Hour
	defaultJoinDeadline = 15 * time.Minute

	// turnGrace is what a try takes beside join.deadline, from the time of its machine: until
	// the provider has made and lists it, and until the operator has seen that it failed.
	turnGrace = 5 * time.Minute
)

// turnClass is the first thing that the order goes by.
type turnClass int

const (
	turnSound   turnClass = iota // its nodes join
	turnTrial                    // stopped, and a node is to join
	turnAsked                    // stopped, and it was asked for a node a moment ago
	turnDue                      // stopped, and it tries a node as soon as it is asked for one
	turnRefused                  // its provider makes no machine for now
	turnWaiting                  // stopped, and it tries none now
)

// turn is the place of a group in the order. at decides between stopped groups of one
// class: when the node was asked for that is to join, or when the next one is tried. Before
// that, isOver says that a group was asked for a node and did not try it, and raised is the
// index of the state when a group that could try one was raised for work the last time.
type turn struct {
	class  turnClass
	isOver bool
	raised uint64
	at     time.Time
}

// turnTime returns how long a turn lasts at most: a node joins or fails in join.deadline. One
// that is slow to join (join.slow_after) has no longer.
func turnTime(join map[string]any) time.Duration {
	return durationOr(join["deadline"], defaultJoinDeadline) + turnGrace
}

// durationOr returns the duration of a field of the spec, or the default when it has none.
func durationOr(v any, def time.Duration) time.Duration {
	if d, err := parseNodeDuration(asString(v)); err == nil && d > 0 {
		return d
	}
	return def
}

// readTurn sets the place of the group. isUnmade says that its provider makes no machine.
func (g *demandGroup) readTurn(spec, status map[string]any, isUnmade bool, now time.Time) {
	if !g.isStopped {
		if g.refused != "" {
			g.turn.class = turnRefused
		}
		return
	}
	// The time of the last failure, or of the request for the node that is to join.
	since, _ := time.Parse(time.RFC3339, asString(asMap(status["join"])["since"]))
	_, reason, _ := groupCondition(status, condJoinFailing)
	join := asMap(spec["join"])
	// The replacement of a node that is down (RepairHeld) is no try: it is kept, or followed by
	// the next one, for as long as the nodes are down. The reason is another one then.
	if reason == reasonWaitingForJoin && now.Before(since.Add(turnTime(join))) {
		g.turn = turn{class: turnTrial, at: since}
		return
	}
	g.turn = turn{class: turnWaiting, at: since.Add(durationOr(join["retry_after"], defaultRetryAfter))}
	if reason != reasonRetryDue || isUnmade {
		return
	}
	g.turn.class = turnDue
	if g.spec <= g.ready+g.joining {
		return // it was not asked for a node
	}
	// Raises one after the other are one turn, whose begin is not known: then it was asked
	// before its time was over, at the latest.
	asked := g.turn.at
	if _, isRaisedAgain := g.decision["base"]; !isRaisedAgain && asInt(g.decision["replicas"]) == g.spec {
		if at, err := time.Parse(time.RFC3339, asString(g.decision["time"])); err == nil {
			asked = at
		}
	}
	if g.turn.isOver = !now.Before(asked.Add(turnTime(join))); !g.turn.isOver {
		g.turn.class = turnAsked
	}
}

// readRaisedTurns completes the turns with what is kept of the work that the groups were
// raised for.
func (d *demandRun) readRaisedTurns() {
	for _, g := range d.groups {
		if g.turn.class != turnDue {
			continue
		}
		for _, rec := range d.r.raisedIn(g.name) {
			g.turn.raised = max(g.turn.raised, rec.index)
		}
	}
}

// compareTurns orders the groups by their turn.
func compareTurns(a, b *demandGroup) int {
	isOver := 0
	if a.turn.isOver != b.turn.isOver {
		isOver = -1
		if a.turn.isOver {
			isOver = 1
		}
	}
	return cmp.Or(cmp.Compare(a.turn.class, b.turn.class), isOver, cmp.Compare(a.turn.raised, b.turn.raised),
		a.turn.at.Compare(b.turn.at), strings.Compare(a.name, b.name))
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
