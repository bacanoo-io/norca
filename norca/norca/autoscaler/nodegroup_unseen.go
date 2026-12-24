// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package autoscaler

import "slices"

// Work that every node is filtered out for, by a check that a new node may fail as well: a
// device, a driver, an attribute, a volume. No node is added for it in a group that has
// ready nodes of its own, as these say what a new one is.
//
// The nodes that stand by for a group do not say that: they can be other hardware. So the
// first own node of the group is added for this work too, and its answer counts. When it
// refuses the work as well, that is kept (nodegroup_no_place.go), so that no node is added
// for it again when the group is back at none of its own.

// filteredWork is work that the own nodes of a group refuse.
type filteredWork struct {
	work  blockedWork
	group string
}

// isUnseen reports whether the next node of the group is one that shows what its nodes
// are, or is on its way.
func (g *demandGroup) isUnseen() bool {
	return g.isFirst() || g.isFirstComing()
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
