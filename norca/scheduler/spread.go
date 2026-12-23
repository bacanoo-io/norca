// Copyright (c) HashiCorp, Inc.
// Modifications Copyright (c) 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package scheduler

import (
	"fmt"
	"maps"
	"slices"

	"github.com/bacanoo-io/norca/norca/helper"
	"github.com/bacanoo-io/norca/norca/norca/structs"
)

const (
	// implicitTarget is used to represent any remaining attribute values
	// when target percentages don't add up to 100
	implicitTarget = "*"
)

// SpreadIterator is used to spread allocations across a specified attribute
// according to preset weights
type SpreadIterator struct {
	ctx    Context
	source RankIterator
	job    *structs.Job
	tg     *structs.TaskGroup

	// jobSpreads is a slice of spread stored at the job level which apply
	// to all task groups
	jobSpreads []*structs.Spread

	// tgSpreadInfo is a map per task group with precomputed
	// values for desired counts and weight
	tgSpreadInfo map[string]*groupSpreads

	// lowestSpreadBoost is the lowest spread boost of any value across all
	// spread blocks of the task group, for the placement being made. It is
	// computed when a node needs it, see lowestBoost.
	lowestSpreadBoost float64
	lowestKnown       bool

	// hasSpread is used to early return when the job/task group
	// does not have spread configured
	hasSpread bool

	// groupProperySets is a memoized map from task group to property sets.
	// existing allocs are computed once, and allocs from the plan are updated
	// when Reset is called
	groupPropertySets map[string][]*propertySet

	// ready finds the values of the attributes on the nodes, nil until one is needed
	ready readyValuesReader
}

// groupSpreads holds the spreads of a task group, those of the job among them.
type groupSpreads struct {
	// blocks has an entry for each spread block, in the order of the property
	// sets. Two of them can have the same attribute.
	blocks []*spreadInfo

	// sumWeights is the sum of the weights of all spread blocks
	sumWeights int
}

// share returns the part of the weight of all spreads that the spread has.
func (g *groupSpreads) share(spread *spreadInfo) float64 {
	if g.sumWeights == 0 {
		return 0 // no valid job has a spread of the weight 0
	}
	return float64(spread.weight) / float64(g.sumWeights)
}

type spreadInfo struct {
	weight        int8
	desiredCounts map[string]float64

	// readyValues are the values of the attribute on the nodes that the job can
	// use, for a spread without targets
	readyValues []string
}

func NewSpreadIterator(ctx Context, source RankIterator) *SpreadIterator {
	iter := &SpreadIterator{
		ctx:               ctx,
		source:            source,
		groupPropertySets: make(map[string][]*propertySet),
		tgSpreadInfo:      make(map[string]*groupSpreads),
	}
	return iter
}

func (iter *SpreadIterator) Reset() {
	iter.source.Reset()
	iter.lowestKnown = false
	for _, sets := range iter.groupPropertySets {
		for _, ps := range sets {
			ps.PopulateProposed()
		}
	}
}

func (iter *SpreadIterator) SetJob(job *structs.Job) {
	iter.job = job
	iter.jobSpreads = job.Spreads

	// reset group spread/property so that when we temporarily SetJob
	// to an older version to calculate stops we don't leak old
	// versions of spread/properties to the new job version
	iter.tgSpreadInfo = make(map[string]*groupSpreads)
	iter.groupPropertySets = make(map[string][]*propertySet)
}

func (iter *SpreadIterator) SetTaskGroup(tg *structs.TaskGroup) {
	iter.tg = tg
	iter.lowestKnown = false

	// Build the property set at the taskgroup level
	if _, ok := iter.groupPropertySets[tg.Name]; !ok {
		for _, spread := range iter.spreadBlocks(tg) {
			pset := NewPropertySet(iter.ctx, iter.job)
			pset.SetTargetAttribute(spread.Attribute, tg.Name)
			pset.SetTargetValues(helper.ConvertSlice(spread.SpreadTarget,
				func(t *structs.SpreadTarget) string { return t.Value }))
			iter.groupPropertySets[tg.Name] = append(iter.groupPropertySets[tg.Name], pset)
		}
	}

	// Check if there are any spreads configured
	iter.hasSpread = len(iter.groupPropertySets[tg.Name]) != 0

	// Build tgSpreadInfo at the task group level
	if _, ok := iter.tgSpreadInfo[tg.Name]; !ok {
		iter.computeSpreadInfo(tg)
	}

}

// spreadBlocks returns the spread blocks that apply to the task group: those of the job,
// then its own.
func (iter *SpreadIterator) spreadBlocks(tg *structs.TaskGroup) []*structs.Spread {
	return slices.Concat(iter.jobSpreads, tg.Spreads)
}

func (iter *SpreadIterator) hasSpreads() bool {
	return iter.hasSpread
}

func (iter *SpreadIterator) Next() *RankedNode {

	for {
		option := iter.source.Next()

		// Hot path if there is nothing to check
		if option == nil || !iter.hasSpreads() {
			return option
		}

		tgName := iter.tg.Name
		spreads := iter.tgSpreadInfo[tgName]
		// Iterate over each spread block's property set and add a weighted score
		totalSpreadScore := 0.0
		for i, pset := range iter.groupPropertySets[tgName] {
			nValue, errorMsg, usedCount := pset.UsedCount(option.Node, tgName)

			// Add one to include placement on this node in the scoring calculation
			usedCount += 1

			// Calculate the relative weight of this specific spread block.
			// It accounts for cases where the job has more than one.
			spreadDetails := spreads.blocks[i]
			spreadWeight := spreads.share(spreadDetails)

			// Set boost to -1 if there were errors in building this attribute
			if errorMsg != "" {
				iter.ctx.Logger().Named("spread").Debug("error building spread attributes for task group", "task_group", tgName, "error", errorMsg)
				totalSpreadScore -= spreadWeight
				continue
			}

			if len(spreadDetails.desiredCounts) == 0 {
				// When desired counts map is empty the user didn't specify any targets
				// Use even spreading scoring algorithm for this scenario
				totalSpreadScore += evenSpreadScoreBoost(pset, option.Node, spreadDetails.readyValues) * spreadWeight
			} else {
				// Get the desired count
				desiredCount, ok := spreadDetails.desiredCounts[nValue]
				if !ok {
					// See if there is an implicit target
					desiredCount, ok = spreadDetails.desiredCounts[implicitTarget]
					if !ok {
						// The desired count for this attribute is zero if it gets here
						// so use the default negative penalty for this node
						totalSpreadScore -= spreadWeight
						continue
					}
				}

				if desiredCount == 0 {
					totalSpreadScore += iter.lowestBoost()
					continue
				}

				// Score Boost is proportional the difference between current and desired count
				// It is negative when the used count is greater than the desired count
				scoreBoost := targetBoost(desiredCount, usedCount) * spreadWeight
				totalSpreadScore += scoreBoost
			}
		}

		// A score of 0 counts too: the final score is a mean, so without it the
		// node would be compared by the other scores alone.
		option.Scores = append(option.Scores, totalSpreadScore)
		iter.ctx.Metrics().ScoreNode(option.Node, "allocation-spread", totalSpreadScore)
		return option
	}
}

// targetBoost is the boost of a value with that many allocations, the one to place
// among them: the part of the desired count that is missing.
func targetBoost(desired float64, used uint64) float64 {
	return (desired - float64(used)) / desired
}

// lowestBoost returns the lowest boost that a placement on any value with a target
// has now, and at most -1. It is the score of the values with a target of 0. It
// comes from the counts, so the nodes seen before do not matter.
func (iter *SpreadIterator) lowestBoost() float64 {
	if iter.lowestKnown {
		return iter.lowestSpreadBoost
	}
	lowest := -1.0
	spreads := iter.tgSpreadInfo[iter.tg.Name]
	for i, pset := range iter.groupPropertySets[iter.tg.Name] {
		if pset.errorBuilding != nil {
			continue
		}
		details := spreads.blocks[i]
		used := pset.combinedUse().byValue
		weight := spreads.share(details)
		for value, desired := range details.desiredCounts {
			if desired > 0 {
				lowest = min(lowest, targetBoost(desired, used[value]+1)*weight)
			}
		}
	}
	iter.lowestSpreadBoost, iter.lowestKnown = lowest, true
	return lowest
}

// evenSpreadScoreBoost is a scoring helper that calculates the score for the
// option when even spread is desired (all attribute values get equal preference).
// readyValues are the values of the nodes that the job can use.
func evenSpreadScoreBoost(pset *propertySet, option *structs.Node, readyValues []string) float64 {
	nValue, ok := getProperty(option, pset.targetAttribute)
	if !ok {
		// Maximum possible penalty when the attribute isn't set on the node
		return -1
	}
	use := pset.combinedUse()
	if use.evenBoosts == nil {
		use.evenBoosts = evenBoosts(use.byValue, readyValues)
	}
	count := use.byValue[nValue]
	boost, ok := use.evenBoosts[count]
	if !ok {
		// Not a ready node: an allocation that runs there can be updated in place
		boost = evenBoosts(use.byValue, append(slices.Clip(readyValues), nValue))[count]
	}
	return boost
}

// evenBoosts returns the boost of a value by the number of its allocations. values are
// those that count: the ones of the nodes that the job can use. A value whose nodes are all
// down or not eligible takes nothing, so it must not change the others.
//
// The boost is from -1 to 1, as the other preferences. It is 0 when all values have the same
// number, and falls with the number. From one number in use to the next larger one it falls by
//
//	2 * (larger - smaller) / smaller, at most 1
//
// So a few allocations more matter less when each value has many, and one more never matters
// more than an affinity. The range that the values in use share is 2, half above and half below
// 0. A value without any allocation has 1. When there is one, those in use share the range from
// 0 to -1, so that the empty value is ahead by at least 1, the most that bin packing gives.
//
// When the steps are too large for the range, the widest ones are cut to one common limit. The
// steps between values with nearly the same number stay as they are. This matters because the
// nodes of a value can be full, which is not known here: such values fall behind, each with a
// number of its own, and would otherwise take the range from those that can be made even.
func evenBoosts(byValue map[string]uint64, values []string) map[uint64]float64 {
	// Many values, such as the names of the nodes, have few different counts.
	boosts := make(map[uint64]float64)
	for _, value := range values {
		count := byValue[value]
		if _, ok := boosts[count]; !ok {
			boosts[count] = 0
		}
	}
	counts := slices.Sorted(maps.Keys(boosts))
	left := 2.0
	if len(counts) > 0 && counts[0] == 0 {
		counts = counts[1:]
		left = 1
	}
	if len(counts) == 0 {
		return map[uint64]float64{0: 0}
	}

	steps := make([]float64, len(counts)-1)
	for i := range steps {
		steps[i] = min(2*float64(counts[i+1]-counts[i])/float64(counts[i]), 1)
	}
	limit := stepLimit(steps, left)
	fall := 0.0
	boosts[counts[0]] = 0
	for i, step := range steps {
		fall = min(fall+min(step, limit), left) // not above by rounding
		boosts[counts[i+1]] = -fall
	}
	if left == 2 {
		for _, count := range counts {
			boosts[count] += fall / 2
		}
	}
	boosts[0] = 1
	return boosts
}

// stepLimit returns the limit with which the steps add up to total, or 1 if they are
// not larger than that without one. No step is larger than 1.
func stepLimit(steps []float64, total float64) float64 {
	sorted := slices.Sorted(slices.Values(steps))
	for i, step := range sorted {
		share := total / float64(len(sorted)-i)
		if step > share {
			return share
		}
		total -= step
	}
	return 1
}

// readyValuesReader finds the values that an attribute has on the ready nodes in the
// datacenters and the node pool of a job.
type readyValuesReader interface {
	readyValues(job *structs.Job, attribute string) ([]string, error)
}

// readyValuesCache reads them from a state that does not change. The look for them goes
// through all nodes, so it remembers them.
type readyValuesCache struct {
	state  State
	values map[string][]string
}

func newReadyValuesCache(state State) *readyValuesCache {
	return &readyValuesCache{state: state, values: make(map[string][]string)}
}

func (c *readyValuesCache) readyValues(job *structs.Job, attribute string) ([]string, error) {
	key := fmt.Sprintf("%q %q %q", job.Datacenters, job.NodePool, attribute)
	if values, ok := c.values[key]; ok {
		return values, nil
	}
	nodes, _, _, err := readyNodesInDCsAndPool(c.state, job.Datacenters, job.NodePool)
	if err != nil {
		return nil, fmt.Errorf("failed to list ready nodes: %w", err)
	}
	found := make(map[string]struct{})
	for _, node := range nodes {
		if value, ok := getProperty(node, attribute); ok {
			found[value] = struct{}{}
		}
	}
	c.values[key] = slices.Sorted(maps.Keys(found))
	return c.values[key], nil
}

// readyValues returns the values of the attribute on the nodes that the job can use. They
// come from the state and not from the nodes of the stack, which can be a part of them: the
// score of a node must not depend on the nodes that are asked about with it.
func (iter *SpreadIterator) readyValues(attribute string) []string {
	if iter.ready == nil {
		if reader, ok := iter.ctx.State().(readyValuesReader); ok {
			iter.ready = reader
		} else {
			iter.ready = newReadyValuesCache(iter.ctx.State())
		}
	}
	values, err := iter.ready.readyValues(iter.job, attribute)
	if err != nil {
		iter.ctx.Logger().Named("spread").Error("failed to find the values of a spread attribute",
			"attribute", attribute, "error", err)
	}
	return values
}

// computeSpreadInfo computes and stores percentages and total values
// from all spreads that apply to a specific task group
func (iter *SpreadIterator) computeSpreadInfo(tg *structs.TaskGroup) {
	spreads := &groupSpreads{}
	totalCount := tg.Count

	for _, spread := range iter.spreadBlocks(tg) {
		si := &spreadInfo{weight: spread.Weight, desiredCounts: make(map[string]float64)}
		sumPercents := 0
		for _, st := range spread.SpreadTarget {
			si.desiredCounts[st.Value] = percentOf(int(st.Percent), totalCount)
			sumPercents += int(st.Percent)
		}
		if len(spread.SpreadTarget) == 0 {
			si.readyValues = iter.readyValues(spread.Attribute)
		}
		// Account for remaining count only if there is any spread targets. A
		// target of 0 percent alone leaves everything for the other values. The
		// percents are whole numbers, so a sum of 100 leaves nothing: the sum of
		// the counts can be a tiny bit below the total.
		if len(spread.SpreadTarget) > 0 && sumPercents < 100 {
			si.desiredCounts[implicitTarget] = percentOf(100-sumPercents, totalCount)
		}
		spreads.blocks = append(spreads.blocks, si)
		spreads.sumWeights += int(spread.Weight)
	}
	iter.tgSpreadInfo[tg.Name] = spreads
}

// percentOf is the part of the count of a group that a target asks for.
func percentOf(percent, totalCount int) float64 {
	return float64(percent) / 100 * float64(totalCount)
}
