// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package autoscaler

import (
	"fmt"
	"math"
	"slices"
	"sort"
	"strings"

	"github.com/bacanoo-io/norca/norca/norca/structs"
)

// The packing of the blocked work onto virtual nodes of the node groups (demand.go).
//
// A group that is a dry run (enforce = false, the default) gets no nodes, so it must not
// take work from the groups that do. The first pass gives the work to the enforced
// groups alone, and their scale is that of this pass. A second one gives it to all
// groups, as if each were enforced: what the dry runs get there is what they report.

// packing is one pass over the blocked work.
type packing struct {
	*demandRun

	// isReport is set in the pass for what the dry runs report.
	isReport bool

	// blocked are the reasons to tell, by id, and units the allocations that were
	// looked at.
	blocked map[string]string
	units   int

	// given counts what the pass gave out of the limits of distinct_property.
	given map[distinctCount]int
}

// distinctCount is what a distinct_property counts: the allocations of a job, or of one
// of its groups, on nodes with one value of the property.
type distinctCount struct {
	namespace, job, group string
	target, value         string
}

// distinctRoom returns how many allocations of the work the limits of its
// distinct_property leave to new nodes of the group, and what they count there.
// Node groups with the same value of a property share its limit.
func (p *packing) distinctRoom(item *demandItem, g *demandGroup) (int, []distinctCount) {
	room := math.MaxInt
	var counts []distinctCount
	for _, d := range item.Distinct {
		value, ok := d.value(g.key())
		if !ok {
			return 0, nil
		}
		count := distinctCount{namespace: item.Namespace, job: item.Job, group: item.Group, target: d.Target, value: value}
		if d.OfJob {
			count.group = ""
		}
		room = min(room, d.Limit-d.Used[value]-p.given[count])
		if !slices.Contains(counts, count) {
			counts = append(counts, count)
		}
	}
	return room, counts
}

// pack gives the blocked work to the node groups, and notes in blocked what no group can
// take.
func (d *demandRun) pack(items []*demandItem, blocked map[string]string) {
	// The largest allocations first, so the packing of a bucket does not
	// depend on the order the work was found in.
	largest := largestNode(d.groups)
	sort.SliceStable(items, func(i, j int) bool {
		return largest.share(items[i].Unplaced) > largest.share(items[j].Unplaced)
	})

	p := &packing{demandRun: d, blocked: blocked, given: map[distinctCount]int{}}
	for _, item := range items {
		if p.isOpen(item) {
			p.packItem(item)
		}
	}
	if !slices.ContainsFunc(d.groups, (*demandGroup).isDryRun) {
		return
	}

	enforced := map[*demandGroup]groupPacking{}
	for _, g := range d.groups {
		if !g.isDryRun() {
			enforced[g] = g.groupPacking
		}
		g.startPacking()
	}
	p = &packing{demandRun: d, blocked: blocked, isReport: true, given: map[distinctCount]int{}}
	for _, item := range items {
		if !item.isClosed {
			p.packItem(item)
		}
	}
	for g, packed := range enforced {
		g.groupPacking = packed
	}
}

// reasons returns the reasons to tell for the work; what is written there in the report
// pass is dropped, unless only dry runs could take the work.
func (p *packing) reasons(item *demandItem) map[string]string {
	if p.isReport && !item.isReportOnly {
		return map[string]string{}
	}
	return p.blocked
}

// tell notes why the work gets no node. The report pass tells it of the work that only
// dry runs could take: of the rest the first pass did.
func (p *packing) tell(item *demandItem, id, reason, noHelp string) {
	if p.isReport && !item.isReportOnly {
		return
	}
	if id != "" {
		p.blocked[id] = reason
	}
	p.noHelp(item.Unplaced, noHelp)
}

// nodeMeasure is a node that has the most of each resource that a new node of any group
// has. The size of the work is compared by it.
type nodeMeasure struct {
	NodeSize
	coreMHz float64
}

func largestNode(groups []*demandGroup) nodeMeasure {
	var n nodeMeasure
	for _, g := range groups {
		if g.sizeKnown {
			n.CPU, n.Memory = max(n.CPU, g.room.CPU), max(n.Memory, g.room.Memory)
			if g.size.isDiskKnown() {
				n.Disk = max(n.Disk, g.room.Disk)
			}
			n.coreMHz = max(n.coreMHz, g.coreMHz)
		}
	}
	return n
}

// share returns the largest part that the allocation takes of any resource of the node.
func (n nodeMeasure) share(u Unplaced) float64 {
	most := 0.0
	for _, r := range [][2]float64{{u.CPU + float64(u.Cores)*n.coreMHz, n.CPU}, {u.Memory, n.Memory}, {u.Disk, n.Disk}} {
		if r[1] > 0 {
			most = max(most, r[0]/r[1])
		}
	}
	return most
}

// isOpen reports whether a node can be asked for at all for the work in this look.
func (p *packing) isOpen(item *demandItem) bool {
	d := p.demandRun
	item.isClosed = true
	among := d.groups
	if item.Unverifiable != "" {
		d.noteRefusals(item)
		if among = d.unseenFor(item); len(among) == 0 {
			p.tellUnverifiable(item)
			d.stillBlocked(item)
			return false
		}
	}
	// A group whose nodes did not take the work is left out of it
	// (demand_raised.go).
	waiting := d.tried(item, among)
	d.stillBlocked(item)
	if waiting != nil {
		// The nodes joined a moment ago: the scheduler is still to try
		// the work on them. The group keeps them meanwhile.
		waiting.demanded = true
		d.comingFor[item.key()] = append(d.comingFor[item.key()], waiting)
		return false
	}
	item.isClosed = false
	return true
}

func (p *packing) tellUnverifiable(item *demandItem) {
	p.tell(item, "unverifiable/"+item.Namespace+"/"+item.Job+"/"+item.Group, item.Unverifiable,
		"a node that does not exist yet cannot be shown to pass "+item.Unverifiable)
}

// packItem gives the allocations of one task group to the groups that can take them.
func (p *packing) packItem(item *demandItem) {
	if candidates, givenUp := p.candidates(item); len(candidates) > 0 {
		p.placeItem(item, candidates, givenUp)
	}
}

// candidates returns the groups that can take the work, and the reasons of those that
// were given up for it. When there is none it notes why.
func (p *packing) candidates(item *demandItem) (candidates []*demandGroup, givenUp []string) {
	d, blocked := p.demandRun, p.reasons(item)
	var rejected []string
	inPool := 0 // groups of the job's datacenters and pool (or spill)
	isFirstComing, isBrokenOwn := false, false
	classOut := 0 // of those, groups of a class the job's constraint does not allow
	for _, g := range d.groups {
		if !item.isFor(g) || item.Unverifiable != "" && !g.isUnseen() {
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
		if g.brokenOwn != "" {
			isBrokenOwn = true
			rejected = append(rejected, g.name+": "+g.brokenOwn)
			blocked["unhealthy/"+g.name] = g.brokenOwn
			continue
		}
		// The nodes of a stopped group all count as pending, also the slow ones.
		if rec := d.r.raisedFor[workOf(item.Unplaced)][g.name]; rec != nil && g.slow > 0 && !g.isStopped && (!rec.hasJoined || g.repair == "") {
			if !p.isReport {
				d.comingFor[item.key()] = append(d.comingFor[item.key()], g) // they may still join
			}
			rejected = append(rejected, g.name+": "+nodesAreSlow)
			blocked["unhealthy/"+g.name] = nodesAreSlow
			continue
		}
		isFirstComing = isFirstComing || g.isFirstComing() && !g.isStopped
		// The first node beside those that stand by takes what fits on it.
		if !g.hasNode && !g.isFirst() && !(g.isFirstComing() && g.sizeKnown) {
			rejected = append(rejected, g.name+": "+g.whyNoNode())
			blocked["unhealthy/"+g.name] = g.whyNoNode()
			continue
		}
		if !g.sizeKnown && !g.isFirst() {
			rejected = append(rejected, g.name+": the size of a node is unknown (CapacityUnknown)")
			continue
		}
		room := g.room
		if haveCommon(item.Exclusive, g.systemExclusive) {
			rejected = append(rejected, g.name+": a system job has the static port of the work on each node")
			continue
		}
		unit := item.Unplaced
		unit.Unverifiable = "" // the node is to show that
		restricted, ok := unit.Restrict(g.key())
		if !ok {
			continue
		}
		if restricted.Cores > 0 && g.coreMHz == 0 && g.hasNode {
			rejected = append(rejected, g.name+": the work reserves cores, and the MHz of a core of its nodes is not known")
			continue
		}
		if g.sizeKnown && !g.sized(restricted).fits(room) {
			rejected = append(rejected, g.name+": allocation too large for a node")
			blocked["toolarge/"+g.name+"/"+item.Namespace+"/"+item.Job+"/"+item.Group] = fmt.Sprintf(
				"an allocation of %.0f MHz, %.0f MB memory, %.0f MB disk does not fit an empty node of %s (%.0f MHz, %.0f MB, %s%s)",
				item.CPU, item.Memory, item.Disk, g.name, room.CPU, room.Memory, room.diskText(), g.besideSystem())
			continue
		}
		candidates = append(candidates, g)
		g.demanded = true
	}
	if isFirstComing {
		// One first node is enough for the work to wait for.
		candidates = slices.DeleteFunc(candidates, (*demandGroup).isFirst)
	}
	if !p.isReport {
		dryRuns := len(candidates)
		candidates = slices.DeleteFunc(candidates, (*demandGroup).isDryRun)
		if dryRuns > 0 && len(candidates) == 0 {
			item.isReportOnly = true
			return nil, nil
		}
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
		p.tell(item, "stuck/"+item.Namespace+"/"+item.Job+"/"+item.Group, reason, reason)
		return nil, nil
	}
	if len(candidates) == 0 && item.Unverifiable != "" && !isFirstComing && !isBrokenOwn {
		p.tellUnverifiable(item)
		return nil, nil
	}
	if len(candidates) == 0 {
		id, reason := "nogroup/"+item.Namespace+"/"+item.Job+"/"+item.Group, ""
		switch {
		case len(rejected) > 0:
			reason = strings.Join(rejected, "; ")
		case classOut > 0 && classOut == inPool:
			reason = "the node class of every node group of the job's pool and datacenters fails its constraint on ${node.class}"
		case item.pool == structs.NodePoolAll && inPool == 0:
			reason = "the job may use any node pool; no node group allows it (spill = true) in its datacenters"
		default:
			// Nothing here is for this work: no event, as there is no group to change.
			id, reason = "", "no node group of its datacenters and node pool"
		}
		p.tell(item, id, reason, "no node group can take it: "+reason)
		return nil, nil
	}

	return candidates, givenUp
}

// placeItem puts the allocations of the work on virtual nodes of the candidates. givenUp
// are the reasons of the groups that were left out.
func (p *packing) placeItem(item *demandItem, candidates []*demandGroup, givenUp []string) {
	d := p.demandRun
	unit := item.Unplaced
	unit.Count = 1
	added := map[string]int{} // allocations given to each datacenter
	// The nodes this look may still open in each group, -1 for any number.
	mayOpen := map[*demandGroup]int{}
	isOpened := slices.ContainsFunc(candidates, func(g *demandGroup) bool { return g.isFirst() && g.opened() > 0 })
	for _, g := range candidates {
		mayOpen[g] = d.mayOpen(g, item)
		switch {
		case g.hasNode || mayOpen[g] == 0:
		case g.isFirst() && !isOpened:
			mayOpen[g] = 1
		default:
			mayOpen[g] = 0
		}
	}
	for i := 0; i < item.Count && p.units < maxDemandUnits; i++ {
		p.units++
		// Work that fits a node that is already on its way (or one the
		// work opened) needs no new node, whatever the group is at.
		var room, open, held []*demandGroup
		isTrial, isCapped, where := false, true, ""
		for _, g := range candidates {
			if left, _ := p.distinctRoom(item, g); left <= 0 {
				continue
			}
			isCapped = false
			if g.fitIndex(unit) >= 0 {
				room = append(room, g)
			}
			switch {
			case g.projected >= g.max:
			case d.poolIsFull(g, 0):
				where = ", or its pool is"
				if g.isStopped && !d.poolIsFull(g, d.heldBehind(g)) {
					held = append(held, g)
				}
			case mayOpen[g] == 0:
				isTrial = true
			default:
				open = append(open, g)
			}
		}
		if isCapped {
			break // a distinct_property leaves no room, whatever the nodes
		}
		room, open, isHeld := inTurn(room, open, held)
		if isHeld {
			p.tell(item, "", "", "it is for the next node group that tries a node, once the pool has room for that one")
			break
		}
		pick := room
		if len(pick) == 0 {
			pick = open
		}
		if len(pick) == 0 && isTrial {
			if !slices.ContainsFunc(candidates, func(g *demandGroup) bool { return g.hasNode }) {
				p.tell(item, "", "", "the first node of its node group is on its way, and nodes for the rest are added once it is ready")
			}
			break // the next node is asked for when this one took some of the work
		}
		if len(pick) == 0 {
			for _, reason := range givenUp {
				where += "; " + reason
			}
			p.tell(item, "atmax/"+item.pool+"/"+item.Job+"/"+item.Group, "every group that could take the work is at its maximum"+where,
				"every node group that could take it is at its maximum"+where)
			break
		}
		// Where the job wants the allocation comes before what the
		// pool's expander would choose.
		g := d.expand(item.pool, preferByJob(item, pick, added))
		if groups := d.comingFor[item.key()]; !p.isReport && !slices.Contains(groups, g) {
			d.comingFor[item.key()] = append(groups, g)
		}
		if g.place(unit) {
			g.noteOpened(item)
			if mayOpen[g] > 0 {
				mayOpen[g]--
			}
			for _, other := range candidates {
				if g.isFirst() && other.isFirst() {
					mayOpen[other] = 0
				}
			}
		}
		_, counts := p.distinctRoom(item, g)
		for _, count := range counts {
			p.given[count]++
		}
		added[g.dc]++
	}
}
