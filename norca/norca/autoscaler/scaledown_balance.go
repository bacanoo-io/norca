// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package autoscaler

// The balance of a pool in the scale down. A node group is unneeded when its
// own nodes are little used (scaledown.go). After a datacenter was lost and
// has come back, that is the group of the returned datacenter: its nodes are
// empty, because the work was placed again on nodes that were added to the
// other datacenters. Lowering it, as the unneeded group, would leave the
// pool as the loss made it: all the work in the datacenters that grew, and
// the returned one at its minimum.
//
// So when a group of a pool is unneeded, the pool has a node too many, but
// the node that goes is one of the group that is furthest above its share of
// the pool. Its allocations are placed again where there is room, which is
// the unneeded group, and the datacenters come back into balance a node at a
// time. Work that has no place there, as it is bound to its datacenter, holds
// its node (staysFor), and the unneeded group is lowered.

// overMark is a group that would be lowered for the balance, and to what.
type overMark struct {
	group   string
	desired int64
}

// mayGo tells whether the scale of a group may be lowered at all now,
// whatever its use: the conditions of unneeded that are not the use of its
// nodes. The reason says what holds it when it may not.
func (d *demandRun) mayGo(g *demandGroup) (string, bool) {
	r, now := d.r, d.now
	switch {
	case !g.down.enabled:
		return "", false
	case g.raised || g.demanded:
		return "blocked work could use the group", false
	case g.spec <= g.ownMin(g.steady):
		return "at its minimum", false
	case g.pending > 0 || g.spec != g.ready:
		return "nodes are joining or being removed", false
	case g.vetoed(now):
		return "the operator holds the scale down: " + g.vetoMsg, false
	case r.cooling(g):
		return "in its cooldown", false
	}
	c, t, err := r.groupTarget(g)
	if err != nil {
		return "", false
	}
	if now.Before(r.exec.lowersFrom(c.key, c.policy, t)) {
		return "in its cooldown", false
	}
	if last := t.lastScaleUp(); !last.IsZero() && now.Sub(last) < g.down.delayAfterAdd {
		return "raised less than delay_after_add ago", false
	}
	return "", true
}

// isBetweenNodes reports whether the group can't be lowered now because it just was: the node
// is still to go, or the cooldown after it is not over.
func (d *demandRun) isBetweenNodes(g *demandGroup) bool {
	if !g.down.enabled || g.raised || g.demanded || g.pending > 0 || g.spec > g.ready || g.spec <= g.ownMin(g.steady) || g.vetoed(d.now) {
		return false
	}
	_, t, err := d.r.groupTarget(g)
	return err == nil && t.wasLowered() && (g.spec < g.ready || d.r.cooling(g))
}

// overShare returns the group of the pool that may go, keeps its headroom and its
// reserve without the node, and is furthest above
// its share of the pool's ready nodes, by at least one node and by more than
// unneeded, the group that is unneeded; nil when unneeded is that group
// itself or no group is. The shares are the weights of the groups, those of the dry runs
// and of the others apart: the scale of a dry run does not follow its share. All of it has to
// hold with all nodes, and without those of which the leader has not heard (heard).
func (d *demandRun) overShare(pool string, unneeded *demandGroup) *demandGroup {
	var groups []*demandGroup
	var ready, readyHeard, weights int64
	heard := map[*demandGroup]*demandGroup{}
	for _, g := range d.groups {
		if g.pool == pool && g.isDryRun() == unneeded.isDryRun() {
			groups, heard[g] = append(groups, g), d.heard(g)
			ready, readyHeard, weights = ready+g.ready, readyHeard+heard[g].ready, weights+g.weight
		}
	}
	if weights == 0 {
		return nil
	}
	excess := func(g *demandGroup) (all, ofHeard float64) {
		return float64(g.ready) - float64(ready)*float64(g.weight)/float64(weights),
			float64(heard[g].ready) - float64(readyHeard)*float64(g.weight)/float64(weights)
	}

	var over *demandGroup
	floor, floorHeard := excess(unneeded)
	most := 0.0
	for _, g := range groups {
		all, ofHeard := excess(g)
		e := min(all, ofHeard)
		if g == unneeded || e < 1 || all <= floor || ofHeard <= floorHeard || over != nil && e <= most {
			continue
		}
		h := heard[g] // what may go without the missing nodes may go with them
		if _, ok := d.mayGo(h); !ok {
			continue
		}
		// A node of the headroom or the reserve would only be asked for again.
		if nodes, used, ok := d.usageOf(h); !ok && g.keepsShare() || !d.canSpare(h, nodes, used) {
			continue
		}
		over, most = g, e
	}
	return over
}
