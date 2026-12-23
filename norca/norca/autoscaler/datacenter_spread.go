// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package autoscaler

// Where a job wants its allocations among the datacenters. The blocked work
// trigger gives work to the node groups that can take it and lets the
// expander of the pool choose among them; the expander knows the groups, not
// the job. A job that spreads its allocations over the datacenters, or
// prefers one, has said where the new nodes should be: without it the
// scheduler places the allocations on whatever nodes were added, the spread
// being only a score, and the job loses the balance it asked for.

// DatacenterSpread is how a task group is spread over the datacenters (the
// spreads on ${node.datacenter} of its job and its own, which count by their
// weights), and where its allocations are.
type DatacenterSpread struct {
	// Total is the count of the task group.
	Total int

	Blocks []SpreadBlock

	// Placed counts the live allocations of the task group by datacenter.
	Placed map[string]int
}

// SpreadBlock is one spread on the datacenter.
type SpreadBlock struct {
	Weight int

	// Targets are the shares of the datacenters the spread names, in
	// percent. What they leave of 100 is wanted in each other datacenter, as the
	// scheduler counts it. Without targets the spread is even over the
	// datacenters the allocations may go to.
	Targets map[string]int
}

// target returns the share of a datacenter in percent, for a spread with targets.
func (b SpreadBlock) target(dc string) int {
	if share, ok := b.Targets[dc]; ok {
		return share
	}
	named := 0
	for _, share := range b.Targets {
		named += share
	}
	return max(100-named, 0)
}

// wanted returns how many allocations of the group the spreads want in a
// datacenter, of dcs datacenters the work may go to.
func (s *DatacenterSpread) wanted(dc string, dcs int) float64 {
	share, weights := 0.0, 0.0
	for _, block := range s.Blocks {
		weight := float64(block.Weight)
		weights += weight
		if target, ok := block.Targets[dc]; ok && target == 0 {
			// The scheduler gives it the lowest score for this block. Only a much heavier
			// block that wants the datacenter outweighs that there, and not here.
			return 0
		}
		switch {
		case len(block.Targets) > 0:
			share += weight * float64(block.target(dc)) / 100
		case dcs > 0:
			share += weight / float64(dcs)
		}
	}
	if weights == 0 {
		return 0
	}
	return float64(s.Total) * share / weights
}

// preferByJob narrows the node groups that could take one allocation of the
// work to those the job wants it in: the datacenters furthest below the
// share of the job's spread, or else the datacenters the job has an affinity
// for. added counts the allocations of the work given to each datacenter in
// this look. When the job says nothing, or no group is where it wants, the
// expander of the pool decides among the groups. One in a datacenter that the
// spread wants nothing in is left out while there is another.
func preferByJob(item *demandItem, groups []*demandGroup, added map[string]int) []*demandGroup {
	if len(groups) < 2 {
		return groups
	}
	if spread := item.Spread; spread != nil {
		dcs := map[string]bool{}
		for dc := range spread.Placed {
			dcs[dc] = true
		}
		for _, g := range groups {
			dcs[g.dc] = true
		}
		var preferred []*demandGroup
		largest := 0.0
		for _, g := range groups {
			missing := spread.wanted(g.dc, len(dcs)) - float64(spread.Placed[g.dc]+added[g.dc])
			switch {
			case missing <= 0 || missing < largest:
				continue
			case missing > largest:
				largest, preferred = missing, preferred[:0]
			}
			preferred = append(preferred, g)
		}
		if len(preferred) > 0 {
			return preferred
		}
		for _, g := range groups {
			if spread.wanted(g.dc, len(dcs)) > 0 {
				preferred = append(preferred, g)
			}
		}
		if len(preferred) > 0 {
			return preferred
		}
		return groups
	}

	if len(item.PreferredDatacenters) > 0 {
		var preferred []*demandGroup
		for _, g := range groups {
			for _, dc := range item.PreferredDatacenters {
				if dc == g.dc {
					preferred = append(preferred, g)
					break
				}
			}
		}
		if len(preferred) > 0 {
			return preferred
		}
	}
	return groups
}
