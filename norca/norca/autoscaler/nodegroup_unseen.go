// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package autoscaler

import (
	"fmt"
	"slices"
	"time"

	"github.com/bacanoo-io/norca/norca/norca/structs"
)

// Work that every node is filtered out for, by a check that a new node may fail as well: a
// device, a driver, an attribute, a volume. No node is added for it in a group that has
// ready nodes of its own, as these say what a new one is.
//
// The nodes that stand by for a group do not say that: they can be other hardware. So the
// first own node of the group is added for this work too, and its answer counts. When it
// refuses the work as well, that is kept (nodegroup_no_place.go), so that no node is added
// for it again when the group is back at none of its own.

// When no own node that is ready is sound, or the one that was asked for does not join, that
// says nothing of the work but of the group: the next node would be the same. So the group
// gets no other node for any work, for firstAfter or until its template changes, and then
// one. An entry of status.noPlaceFor for all work keeps that, with the time of the last node.
// It is not so once a node of the template has taken work: something on it is broken that the
// work does not need. A node is of the template when it joined after the template was first
// seen here. The minimum and the headroom have their own bounds. Without a node that stands by
// the scheduler says it itself, as every node there is refuses the work.
// That nodes do not join is not kept while the group has stopped (JoinFailing): its operator
// says when the next one is tried.

const (
	// allWork stands in the entry for what the work asks for.
	allWork    = "all"
	firstAfter = 24 * time.Hour
)

// lookAtOwn notes what the own nodes of the groups that can go back to none are like.
func (d *demandRun) lookAtOwn() {
	for _, g := range d.groups {
		if len(g.standby) == 0 {
			continue
		}
		list := d.r.noPlaceFor[g.name]
		i := slices.IndexFunc(list, func(e noPlace) bool { return e.asks == allWork })
		if i < 0 {
			i, list = len(list), append(list, noPlace{asks: allWork, nodes: g.template})
		}
		own := &list[i]
		if own.nodes != g.template {
			*own = noPlace{asks: allWork, nodes: g.template, after: d.index}
		}
		isReadyOne := false // of the template
		for _, node := range g.members {
			if node.CreateIndex > own.after {
				isReadyOne = isReadyOne || node.Status == structs.NodeStatusReady
				own.hasWorked = own.hasWorked || d.hadWork(node.ID)
			}
		}
		hasNotJoined := !g.isStopped && len(g.members) == 0 && g.degraded != "" && d.r.refused[g.name] == nil
		switch {
		case own.hasWorked, slices.ContainsFunc(g.members, isReadySound), g.isStopped && !isReadyOne:
			own.tried = 0
		case own.tried == 0 && g.spec > 0 && (isReadyOne || hasNotJoined):
			own.tried = d.now.Unix()
		}
		if next := time.Unix(own.tried, 0).Add(firstAfter); own.tried > 0 && d.now.Before(next) {
			g.brokenOwn = fmt.Sprintf("its last own node was broken or did not join: it gets no other one until %s, or its template changes",
				next.UTC().Format(time.RFC3339))
		}
		d.r.noPlaceFor[g.name] = list
	}
}

// filteredWork is work that the own nodes of a group refuse.
type filteredWork struct {
	work  blockedWork
	group string
}

// isUnseen reports whether the next node of the group is one that shows what its nodes
// are, or is on its way.
func (g *demandGroup) isUnseen() bool {
	return g.isFirst() || g.isFirstComing() || g.brokenOwn != ""
}

// unseenFor returns the groups of the work of which nothing says that they refuse it.
func (d *demandRun) unseenFor(item *demandItem) []*demandGroup {
	if item.NoNewNode {
		return nil
	}
	return slices.DeleteFunc(slices.Clone(d.groups), func(g *demandGroup) bool { return !item.isFor(g) || !g.isUnseen() })
}

// noteRefusals notes the work, which every node was filtered out for, in the groups with a
// ready node of their own that can go back to none. The scheduler has stuckAfter to try the
// work on that node, and a node that was added for it stays as long.
func (d *demandRun) noteRefusals(item *demandItem) {
	work := workOf(item.Unplaced)
	for _, g := range d.groups {
		if len(g.standby) == 0 || g.ownMin(g.standby) > 0 || !g.hasNode || !item.isFor(g) || !classAllowed(item.Classes, g.class) {
			continue
		}
		rec := d.r.raisedFor[work][g.name]
		if known, _ := d.noPlace(g, item.Unplaced); known == placeNone || rec != nil && rec.isStuck {
			continue
		}
		if wasPlaced, _ := d.placedSince(g, work, &raisedRecord{}); wasPlaced {
			continue
		}
		key := filteredWork{work: work, group: g.name}
		since, ok := d.r.refusedSince[key]
		if !ok {
			since = d.now
		}
		if d.now.Sub(since) < stuckAfter {
			d.refused[key] = since
			g.demanded = g.demanded || rec != nil && rec.hasJoined && !rec.isPlaced
			continue
		}
		switch hasSound := slices.ContainsFunc(g.members, isReadySound); {
		case rec != nil:
			d.giveUp(g, rec, item, hasSound)
		case hasSound:
			d.noteNoPlace(g, item.Unplaced)
		}
	}
}
