// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package autoscaler

import (
	"fmt"
	"slices"
	"time"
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
// gets no other node for any work, for firstAfter or until its template changes. An entry of
// status.noPlaceFor for all work keeps that. Its minimum and its headroom have their own
// bounds. Without a node that stands by the scheduler says it itself, as every node there is
// refuses the work.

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
		if i >= 0 && (list[i].nodes != g.template || d.now.Sub(time.Unix(list[i].tried, 0)) >= firstAfter ||
			slices.ContainsFunc(g.members, isReadySound)) {
			list, i = slices.Delete(list, i, i+1), -1
		}
		hasNotJoined := len(g.members) == 0 && g.degraded != "" && d.r.refused[g.name] == nil
		isBroken := g.hasNode && !slices.ContainsFunc(g.members, isReadySound)
		if i < 0 && g.spec > 0 && (isBroken || hasNotJoined) {
			i = len(list)
			list = append(list, noPlace{asks: allWork, nodes: g.template, tried: d.now.Unix()})
		}
		if i >= 0 {
			g.brokenOwn = fmt.Sprintf("its last own node was broken or did not join: it gets no other one until %s, or its template changes",
				time.Unix(list[i].tried, 0).Add(firstAfter).UTC().Format(time.RFC3339))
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
