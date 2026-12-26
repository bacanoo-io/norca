// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package autoscaler

import (
	"fmt"
	"maps"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/bacanoo-io/norca/norca/norca/autoscaler/sdk"
	"github.com/bacanoo-io/norca/norca/norca/structs"
)

// The scale down of node groups. Only the scale_down block of a group lowers
// its scale; the checks of its policy only raise it (a check that would lower
// it is ignored, see evaluate). The decision is a number, spec.replicas lowered
// by one: which node goes is the operator's choice, among those that the
// autoscaler found free to go. A group is lowered when, for unneeded_for
// without a break (that a node of it goes, and the cooldown after that, is none, as
// long as the group still has one too many):
//
//   - no blocked work could use it, and none was given to it in this look;
//   - it has all its nodes (none joining, none being removed) and is above min;
//   - its allocated share, without one node of the group, is below
//     utilization_below, or nothing but system jobs runs on its nodes, or more
//     nodes stand ready than the headroom that it names asks for; and what is
//     left without that node still covers the headroom and the reserve for the
//     loss of a datacenter (reserve.go);
//   - delay_after_add has passed since the scale was last raised, and the
//     group is not in its cooldown;
//   - the operator does not veto it: the condition ScaleDownBlocked, until
//     its retryAfter;
//   - the work of a node that may go has another place by the checks of the
//     scheduler (scaledown_moves.go, scaledown_nodes.go);
//   - all of it holds as well without the nodes of which the leader has not heard
//     since it took over (heard).
//
// When the operator vetoes a scale down that was already decided (no node of
// the group may go), the scale is set back to the nodes the group has, so the
// two do not pull the number up and down. One group of a pool at a time is
// lowered, by one node: the one furthest above its share of the pool
// (scaledown_balance.go), or the unneeded group itself, among several the one
// with the most nodes.

const (
	checkScaleDown     = "scale-down"
	checkScaleDownVeto = "scale-down-veto"

	// condScaleDownBlocked is the condition the operator sets when no node of
	// the group may go; retryAfter is when the autoscaler may try again.
	condScaleDownBlocked = "ScaleDownBlocked"

	defaultUnneededFor      = 10 * time.Minute
	defaultDelayAfterAdd    = 10 * time.Minute
	defaultUtilizationBelow = 40.0
)

// scaleDownSpec is the scale_down block of a group. Without the block the
// group is never lowered by the autoscaler.
type scaleDownSpec struct {
	enabled          bool
	unneededFor      time.Duration
	delayAfterAdd    time.Duration
	utilizationBelow float64
	selector         string // which node the operator takes
}

// scaleDownOf reads the scale_down block of the spec of a group.
func scaleDownOf(spec map[string]any) (scaleDownSpec, error) {
	block, ok := asMap(spec["policy"])["scale_down"].(map[string]any)
	if !ok {
		return scaleDownSpec{}, nil
	}
	s := scaleDownSpec{
		enabled:          true,
		unneededFor:      defaultUnneededFor,
		delayAfterAdd:    defaultDelayAfterAdd,
		utilizationBelow: defaultUtilizationBelow,
		selector:         asString(block["selector"]),
	}
	for key, dst := range map[string]*time.Duration{"unneeded_for": &s.unneededFor, "delay_after_add": &s.delayAfterAdd} {
		if raw := asString(block[key]); raw != "" {
			d, err := parseNodeDuration(raw)
			if err != nil {
				return scaleDownSpec{}, fmt.Errorf("scale_down.%s: %w", key, err)
			}
			*dst = d
		}
	}
	if v, ok := block["utilization_below"].(float64); ok {
		s.utilizationBelow = v
	}
	return s, nil
}

// scaleDownVeto reads the condition ScaleDownBlocked of the status: whether
// it is set, until when, and why. A veto without a retryAfter time holds
// until the operator clears it.
func scaleDownVeto(status map[string]any) (blocked bool, until time.Time, message string) {
	list, _ := status["conditions"].([]any)
	for _, raw := range list {
		c := asMap(raw)
		if asString(c["type"]) != condScaleDownBlocked || asString(c["status"]) != "True" {
			continue
		}
		if t, err := time.Parse(time.RFC3339, asString(c["retryAfter"])); err == nil {
			until = t
		}
		return true, until, asString(c["message"])
	}
	return false, time.Time{}, ""
}

// vetoed reports whether the operator holds the scale down of the group now.
func (g *demandGroup) vetoed(now time.Time) bool {
	return g.veto && (g.vetoUntil.IsZero() || now.Before(g.vetoUntil))
}

// wasLowered reports whether the last change of the scale of the target lowered it, whoever
// made it.
func (t *targetState) wasLowered() bool {
	for _, e := range t.events {
		if e.Count != nil && !e.Error && *e.Count != e.PreviousCount {
			return *e.Count < e.PreviousCount
		}
	}
	return false
}

// lastScaleUp returns the time of the last raise of the scale of the target,
// whoever made it.
func (t *targetState) lastScaleUp() time.Time {
	for _, e := range t.events {
		if e.Count == nil || e.Error {
			continue
		}
		if *e.Count > e.PreviousCount {
			return time.Unix(0, e.Time)
		}
	}
	return time.Time{}
}

// unneeded tells whether one node of the group could go now, and why; the
// reason says what failed when it can't.
func (d *demandRun) unneeded(g *demandGroup) (string, bool) {
	if reason, ok := d.mayGo(g); !ok {
		return reason, false
	}
	return d.hasSpare(g)
}

// hasSpare tells whether the group has a node too many by the use of its nodes, and why.
func (d *demandRun) hasSpare(g *demandGroup) (string, bool) {
	nodes, used, ok := d.usageOf(g)
	if !ok || nodes < 1 {
		return "the cluster gauges can't be read", false
	}
	share := used / nodes
	without := 100.0
	switch {
	case nodes > 1:
		without = used / (nodes - 1) * 100
	case used == 0:
		without = 0
	case len(g.steady) > 0:
		// Its work can go to the nodes that stand by, if it has a place there.
		without = used * 100
	}
	reason := fmt.Sprintf("allocated %.0f%% of %.0f nodes, %.0f%% without one node (below %.0f%%)",
		share*100, nodes, without, g.down.utilizationBelow)
	if without >= g.down.utilizationBelow {
		// The allocated share is never below 0: with that the group keeps its nodes.
		switch {
		case g.down.utilizationBelow <= 0:
			return "", false
		case d.isWithoutWork(g):
			reason = fmt.Sprintf("only system jobs run on its %.0f nodes", nodes)
			used -= share // that of the node goes with it
		case g.hasStandby && int64(len(d.standing(g, g.steady))) > g.headNodes:
			reason = fmt.Sprintf("more nodes stand ready without work than the headroom of %d", g.headNodes)
		default:
			return "", false
		}
	}
	if !d.canSpare(g, nodes, used) {
		return "", false
	}
	return reason, true
}

// usageOf returns how many nodes the group has, and the allocated part of them, in nodes. The work
// of the missing ones counts, as it needs a place.
func (d *demandRun) usageOf(g *demandGroup) (nodes, used float64, ok bool) {
	nodes, share, ok := d.r.groupUsage(g.policy, d.now)
	return nodes - float64(len(g.missing)), share * nodes, ok
}

// isWithoutWork reports whether nothing runs on the nodes of the group but what runs on
// every node: system jobs, which need no node of their own. A sysbatch allocation that
// runs is such work too, as the drain of its node waits for its end, up to the drain
// deadline. An operator that takes empty nodes only drains none, so there it counts.
func (d *demandRun) isWithoutWork(g *demandGroup) bool {
	if len(g.members) == 0 || int64(len(g.members)) < g.ready {
		return false // not all of its nodes are known
	}
	return !slices.ContainsFunc(slices.Concat(g.members, g.missing), func(node *structs.Node) bool {
		return d.hasWork(node.ID) || g.down.selector == selectorEmpty && d.runsSysbatch(node.ID)
	})
}

// canSpare reports whether the group still has its headroom and its reserve without one of
// its nodes. used is the allocated part, in nodes.
func (d *demandRun) canSpare(g *demandGroup, nodes, used float64) bool {
	if g.headNodes > 0 && int64(len(d.standing(g, g.steady))) <= g.headNodes {
		return false
	}
	return !g.keepsShare() || nodes-used-1+d.freeOn(g, g.steady) >= g.aheadWanted(nodes-1)-nodeRounding
}

// scaleDown lowers the scale of the groups that have been unneeded for long
// enough, one group of a pool at a time, and sets the scale back where the
// operator vetoed a scale down.
func (d *demandRun) scaleDown() {
	r, now := d.r, d.now

	// A pool where a node is being removed waits for it.
	removing := map[string]bool{}
	for _, g := range d.groups {
		if g.spec < g.ready {
			removing[g.pool] = true
		}
	}

	// The dry runs of a pool have a turn of their own: they are not lowered, and
	// the others must not wait for them.
	type turn struct {
		pool     string
		isDryRun bool
	}
	byPool := map[turn][]*demandGroup{}
	reasons := map[*demandGroup]string{}
	isNeeded := map[*demandGroup]bool{}
	var tries []downTry
	defer func() { d.writeHeld(isNeeded) }()
	for _, g := range d.groups {
		// A veto whose retryAfter is past does not set the scale back: the
		// scale down it held may go on (review finding ASC-2).
		if g.vetoed(now) && g.statusReplicas && g.spec < g.ready {
			reason := "the operator vetoed the scale down: " + g.vetoMsg
			if _, err := r.scaleGroup(g, g.ready, sdk.ScaleDirectionUp, reason, checkScaleDownVeto); err != nil {
				r.logger.Warn("failed to set the scale of a node group back", "node_group", g.name, "error", err)
			}
			continue
		}
		// Above the maximum of a window of spec.schedule: lowered a node at a
		// time, whatever its use and its scale_down block, but not while
		// nodes join or go, nor against a veto of the operator.
		if g.spec > g.max {
			tries = append(tries, downTry{d.lateAt(g), func() { d.lowerToMax(g) }})
			continue
		}
		reason, ok := d.unneeded(g)
		if !ok {
			// The wait goes on over a node that goes and the cooldown after it, while the
			// group still has one too many: each node would take the whole wait again.
			if g.waits.isOn(waitUnneeded) && d.isBetweenNodes(g) {
				if _, ok := d.hasSpare(g); ok {
					g.waits.goOn(waitUnneeded)
				}
			}
			delete(r.lastDown, g.name)
			isNeeded[g] = true
			continue
		}
		lasted := g.waits.goOn(waitUnneeded)
		if lasted == 0 || lasted < g.down.unneededFor || !g.waits.hasLooked(waitUnneeded, g.down.unneededFor) {
			continue
		}
		// It could not go at the last check. The others of the pool have their turn until the next.
		if now.Before(r.downCheckOf(g).until) {
			continue
		}
		// The wait goes on while the leader has not heard of some nodes, but the group has to be
		// unneeded without them too.
		if h := d.heard(g); h != g {
			if reason, ok = d.unneeded(h); !ok {
				continue
			}
		}
		reasons[g] = fmt.Sprintf("%s for %s", reason, lasted.Round(time.Second))
		t := turn{g.pool, g.isDryRun()}
		byPool[t] = append(byPool[t], g)
	}

	turns := slices.SortedFunc(maps.Keys(byPool), func(a, b turn) int {
		if a.pool == b.pool && a.isDryRun != b.isDryRun {
			if b.isDryRun {
				return -1
			}
			return 1
		}
		return strings.Compare(a.pool, b.pool)
	})
	maps.DeleteFunc(r.toldOver, func(pool string, _ overMark) bool { return len(byPool[turn{pool, true}]) == 0 })
	for _, t := range turns {
		if removing[t.pool] {
			continue
		}
		var late time.Time
		for _, g := range d.groups {
			if at := d.lateAt(g); g.pool == t.pool && at.After(late) {
				late = at
			}
		}
		tries = append(tries, downTry{late, func() { d.lowerPool(t.pool, t.isDryRun, byPool[t], reasons) }})
	}

	// The first check that takes too long is the last one of the look (mover). So what
	// took too long before comes last, the longest ago first, and holds nobody else.
	slices.SortStableFunc(tries, func(a, b downTry) int { return a.late.Compare(b.late) })
	for _, try := range tries {
		try.lower()
	}
}

// downTry lowers one group, if its work has another place. late is when the last check of
// its nodes took too long, zero when it did not.
type downTry struct {
	late  time.Time
	lower func()
}

// lowerToMax lowers a group that is above the maximum of its window by one node.
func (d *demandRun) lowerToMax(g *demandGroup) {
	r := d.r
	if g.pending > 0 || g.spec != g.ready || g.vetoed(d.now) || d.heard(g).spec <= g.max {
		return
	}
	desired := g.spec - 1
	if r.lastDown[g.name] == desired && g.isDryRun() {
		return
	}
	if d.staysFor(g) {
		return
	}
	reason := fmt.Sprintf("maximum %d (%s) [%d ready, spec %d]", g.max, g.windows, g.ready, g.spec)
	held, err := d.lower(g, desired, reason, checkSchedule)
	if err != nil {
		r.logger.Warn("failed to lower a node group to the maximum of its window", "node_group", g.name, "error", err)
		return
	}
	if held == "" {
		r.lastDown[g.name] = desired
	} else {
		d.postpone(g)
	}
}

// lowerPool lowers one of the unneeded groups of a pool by one node.
func (d *demandRun) lowerPool(pool string, isDryRun bool, list []*demandGroup, reasons map[*demandGroup]string) {
	r := d.r
	sort.SliceStable(list, func(i, j int) bool { return list[i].ready > list[j].ready })
	g, reason := list[0], reasons[list[0]]
	unneeded := g

	// The pool has a node too many; the one that goes is of the group
	// furthest above its share (scaledown_balance.go).
	isForBalance := false
	if d.cfg.pool(pool).balance() {
		over := d.overShare(pool, g)
		if over != nil && isDryRun && r.toldOver[pool] == (overMark{over.name, over.spec - 1}) {
			return
		}
		if over != nil && !d.staysFor(over) {
			reason = fmt.Sprintf("to balance the pool %s: %s is unneeded (%s) and %s has %d of the pool's nodes",
				pool, g.name, reason, over.name, over.ready)
			g, isForBalance = over, true
		}
	}

	desired := g.spec - 1
	if r.lastDown[g.name] == desired && g.isDryRun() {
		return
	}
	if !isForBalance && d.staysFor(g) {
		return
	}
	held, err := d.lower(g, desired, reason, checkScaleDown)
	if err != nil {
		r.logger.Warn("failed to lower the scale of a node group", "node_group", g.name, "error", err)
		return
	}
	if held != "" {
		// The next check is after unneeded_for as well.
		d.postpone(unneeded)
		return
	}
	r.lastDown[g.name] = desired
	if isForBalance && isDryRun {
		r.toldOver[pool] = overMark{g.name, desired}
	}
}
