// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package autoscaler

import (
	"fmt"
	"slices"
	"sort"
	"strings"

	"github.com/bacanoo-io/norca/norca/norca/structs"
)

// The packing of the blocked work onto virtual nodes of the node groups (demand.go).

// packing is one pass over the blocked work.
type packing struct {
	*demandRun

	// blocked are the reasons to tell, by id, and units the allocations that were
	// looked at.
	blocked map[string]string
	units   int
}

// pack gives the blocked work to the node groups, and notes in blocked what no group can
// take.
func (d *demandRun) pack(items []*demandItem, blocked map[string]string) {
	// The largest allocations first, so the packing of a bucket does not
	// depend on the order the work was found in.
	sort.SliceStable(items, func(i, j int) bool {
		return items[i].CPU+items[i].Memory > items[j].CPU+items[j].Memory
	})

	p := &packing{demandRun: d, blocked: blocked}
	for _, item := range items {
		p.packItem(item)
	}
}

// packItem gives the allocations of one task group to the groups that can take them.
func (p *packing) packItem(item *demandItem) {
	d, blocked := p.demandRun, p.blocked
	if item.Unverifiable != "" {
		blocked["unverifiable/"+item.Namespace+"/"+item.Job+"/"+item.Group] = item.Unverifiable
		d.noHelp(item.Unplaced, "a node that does not exist yet cannot be shown to pass "+item.Unverifiable)
		d.stillBlocked(item)
		return
	}
	// A group whose nodes did not take the work is left out of it
	// (demand_raised.go).
	if waiting := d.tried(item); waiting != nil {
		// The nodes joined a moment ago: the scheduler is still to try
		// the work on them. The group keeps them meanwhile.
		waiting.demanded = true
		return
	}
	if candidates := p.candidates(item); len(candidates) > 0 {
		p.placeItem(item, candidates)
	}
}

// candidates returns the groups that can take the work. When there is none it notes why.
func (p *packing) candidates(item *demandItem) []*demandGroup {
	d, blocked := p.demandRun, p.blocked
	var candidates []*demandGroup
	var rejected, givenUp []string
	inPool := 0   // groups of the job's datacenters and pool (or spill)
	classOut := 0 // of those, groups of a class the job's constraint does not allow
	for _, g := range d.groups {
		if !item.mayRunIn(g.dc) {
			continue
		}
		// A job of a node pool uses the groups of that pool. A job
		// that may run in any pool ("all") uses the groups that allow
		// it with spill: by default work does not grow the groups of
		// pools it was not meant for.
		if g.pool != item.pool && !(item.pool == structs.NodePoolAll && g.spill) {
			continue
		}
		inPool++
		if !classAllowed(item.Classes, g.class) {
			classOut++
			continue
		}
		if reason := d.givenUp(g, item); reason != "" {
			givenUp = append(givenUp, reason)
			continue
		}
		if slices.Contains(item.IneligibleGroups, g.name) {
			rejected = append(rejected, g.name+": the scheduler found its nodes ineligible for the work, and a new node would be of the same class")
			continue
		}
		if g.unable != "" {
			rejected = append(rejected, g.name+": "+g.unable)
			blocked["unhealthy/"+g.name] = g.unable
			continue
		}
		if !g.sizeKnown {
			rejected = append(rejected, g.name+": the size of a node is unknown (CapacityUnknown)")
			continue
		}
		restricted, ok := item.Unplaced.Restrict(g.key())
		if !ok {
			continue
		}
		if restricted.Cores > 0 && g.coreMHz == 0 {
			rejected = append(rejected, g.name+": the work reserves cores, and the MHz of a core of its nodes is not known")
			continue
		}
		if !g.sized(restricted).fits(g.room) {
			rejected = append(rejected, g.name+": allocation too large for a node")
			blocked["toolarge/"+g.name+"/"+item.Namespace+"/"+item.Job+"/"+item.Group] = fmt.Sprintf(
				"an allocation of %.0f MHz, %.0f MB memory, %.0f MB disk does not fit an empty node of %s (%.0f MHz, %.0f MB, %.0f MB%s)",
				item.CPU, item.Memory, item.Disk, g.name, g.room.CPU, g.room.Memory, g.room.Disk, g.besideSystem())
			continue
		}
		candidates = append(candidates, g)
		g.demanded = true
	}
	// A group whose nodes are missing takes the work only when no
	// healthy group can.
	if healthy := healthyGroups(candidates); len(healthy) > 0 && len(healthy) < len(candidates) {
		for _, g := range candidates {
			if g.degraded != "" && g.refused == "" {
				blocked["unhealthy/"+g.name] = g.degraded
			}
		}
		candidates = healthy
	}
	candidates = d.withoutRefused(item, candidates, blocked)
	if len(candidates) == 0 && len(givenUp) > 0 {
		reason := strings.Join(append(givenUp, rejected...), "; ")
		blocked["stuck/"+item.Namespace+"/"+item.Job+"/"+item.Group] = reason
		d.noHelp(item.Unplaced, reason)
		return nil
	}
	if len(candidates) == 0 {
		if item.pool == structs.NodePoolAll && inPool == 0 {
			blocked["nogroup/"+item.Namespace+"/"+item.Job+"/"+item.Group] =
				"the job may use any node pool; no node group allows it (spill = true) in its datacenters"
		}
		if len(rejected) == 0 && classOut > 0 && classOut == inPool {
			blocked["nogroup/"+item.Namespace+"/"+item.Job+"/"+item.Group] =
				"the node class of every node group of the job's pool and datacenters fails its constraint on ${node.class}"
		}
		if len(rejected) > 0 {
			blocked["nogroup/"+item.Namespace+"/"+item.Job+"/"+item.Group] = strings.Join(rejected, "; ")
		}
		reason := blocked["nogroup/"+item.Namespace+"/"+item.Job+"/"+item.Group]
		if reason == "" {
			reason = "no node group of its datacenters and node pool"
		}
		d.noHelp(item.Unplaced, "no node group can take it: "+reason)
		return nil
	}

	return candidates
}

// placeItem puts the allocations of the work on virtual nodes of the candidates.
func (p *packing) placeItem(item *demandItem, candidates []*demandGroup) {
	d, blocked := p.demandRun, p.blocked
	// How many allocations each group could take of this work: a
	// distinct_property caps it by the value the group's nodes would have
	// (one more in each datacenter that has room), and the work as a
	// whole by the allocations that are blocked.
	left := map[*demandGroup]int{}
	total := 0
	for _, g := range candidates {
		if rc, ok := item.Unplaced.Restrict(g.key()); ok {
			left[g] = rc.Count
			total += rc.Count
		}
	}
	count := min(item.Count, total)
	unit := item.Unplaced
	unit.Count = 1
	added := map[string]int{} // allocations given to each datacenter
	// The nodes this look may still open in each group, -1 for any number.
	mayOpen := map[*demandGroup]int{}
	for _, g := range candidates {
		mayOpen[g] = d.mayOpen(g, item)
	}
	for i := 0; i < count && p.units < maxDemandUnits; i++ {
		p.units++
		// Work that fits a node that is already on its way (or one the
		// work opened) needs no new node, whatever the group is at.
		var room, open []*demandGroup
		isTrial := false
		for _, g := range candidates {
			if left[g] <= 0 {
				continue
			}
			if g.fitIndex(unit) >= 0 {
				room = append(room, g)
			}
			switch {
			case g.projected >= g.max:
			case mayOpen[g] == 0:
				isTrial = true
			default:
				open = append(open, g)
			}
		}
		pick := room
		if len(pick) == 0 {
			pick = open
		}
		if len(pick) == 0 && isTrial {
			break // the next node is asked for when this one took some of the work
		}
		if len(pick) == 0 {
			blocked["atmax/"+item.pool+"/"+item.Job+"/"+item.Group] = "every group that could take the work is at its maximum"
			d.noHelp(item.Unplaced, "every node group that could take it is at its maximum")
			break
		}
		// Where the job wants the allocation comes before what the
		// pool's expander would choose.
		g := d.expand(item.pool, preferByJob(item, pick, added))
		if g.place(unit) {
			g.noteOpened(item)
			if mayOpen[g] > 0 {
				mayOpen[g]--
			}
		}
		left[g]--
		added[g.dc]++
	}
}
