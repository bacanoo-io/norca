// Copyright (c) HashiCorp, Inc.
// Modifications Copyright (c) 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package scheduler

import (
	"math"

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
}

// groupSpreads holds the spreads of a task group, those of the job among them.
type groupSpreads struct {
	byAttribute map[string]*spreadInfo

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
	if job.Spreads != nil {
		iter.jobSpreads = job.Spreads
	}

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
		// First add property sets that are at the job level for this task group
		for _, spread := range iter.jobSpreads {
			pset := NewPropertySet(iter.ctx, iter.job)
			pset.SetTargetAttribute(spread.Attribute, tg.Name)
			pset.SetTargetValues(helper.ConvertSlice(spread.SpreadTarget,
				func(t *structs.SpreadTarget) string { return t.Value }))
			iter.groupPropertySets[tg.Name] = append(iter.groupPropertySets[tg.Name], pset)
		}

		// Include property sets at the task group level
		for _, spread := range tg.Spreads {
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
		propertySets := iter.groupPropertySets[tgName]
		// Iterate over each spread attribute's property set and add a weighted score
		totalSpreadScore := 0.0
		for _, pset := range propertySets {
			nValue, errorMsg, usedCount := pset.UsedCount(option.Node, tgName)

			// Add one to include placement on this node in the scoring calculation
			usedCount += 1

			spreads := iter.tgSpreadInfo[tgName]
			spreadDetails := spreads.byAttribute[pset.targetAttribute]
			if spreadDetails == nil {
				iter.ctx.Logger().Named("spread").Error(
					"error reading spread attribute map for task group",
					"task_group", tgName,
					"target", pset.targetAttribute,
				)
				continue
			}

			// Calculate the relative weight of this specific spread attribute.
			// It accounts for cases where the job has more than one.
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
				totalSpreadScore += evenSpreadScoreBoost(pset, option.Node) * spreadWeight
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
	for _, pset := range iter.groupPropertySets[iter.tg.Name] {
		spreads := iter.tgSpreadInfo[iter.tg.Name]
		details := spreads.byAttribute[pset.targetAttribute]
		if details == nil || pset.errorBuilding != nil {
			continue
		}
		used := pset.GetCombinedUseMap()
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

// evenSpreadScoreBoost is a scoring helper that calculates the score
// for the option when even spread is desired (all attribute values get equal preference)
func evenSpreadScoreBoost(pset *propertySet, option *structs.Node) float64 {
	nValue, ok := getProperty(option, pset.targetAttribute)
	if !ok {
		// Maximum possible penalty when the attribute isn't set on the node
		return -1
	}
	combinedUseMap := pset.GetCombinedUseMap()
	smallest, largest := uint64(math.MaxUint64), uint64(0)
	for _, count := range combinedUseMap {
		smallest = min(smallest, count)
		largest = max(largest, count)
	}
	return evenCountBoost(combinedUseMap[nValue], smallest, largest)
}

// evenCountBoost returns the boost of a value with count allocations, when the values in use
// have from smallest to largest. A planned stop can leave one with 0. The boost is
//
//	1                               for a value without any, when others have some
//	0                               when all have the same, also when none has any
//	(largest - smallest) / largest  for one that has the smallest count
//	-(count - smallest) / count     for one that has more
//
// It is from -1 to 1, as the other preferences, and falls with the count. It is a part of the
// larger count and not of the distance between the two, so that one instance more matters
// less when each value has many.
//
// With a smallest count of 0 the last line would be -1 for every count, so there
// the boost is from -0.5 to -1 by the part of the largest count.
func evenCountBoost(count, smallest, largest uint64) float64 {
	switch {
	case largest == 0:
		return 0
	case count == 0:
		return 1
	case count == smallest:
		return float64(largest-smallest) / float64(largest)
	case smallest == 0:
		return -(1 + float64(count)/float64(largest)) / 2
	default:
		return -float64(count-smallest) / float64(count)
	}
}

// computeSpreadInfo computes and stores percentages and total values
// from all spreads that apply to a specific task group
func (iter *SpreadIterator) computeSpreadInfo(tg *structs.TaskGroup) {
	spreads := &groupSpreads{byAttribute: make(map[string]*spreadInfo, len(tg.Spreads))}
	totalCount := tg.Count

	// Always combine any spread blocks defined at the job level here
	combinedSpreads := make([]*structs.Spread, 0, len(tg.Spreads)+len(iter.jobSpreads))
	combinedSpreads = append(combinedSpreads, tg.Spreads...)
	combinedSpreads = append(combinedSpreads, iter.jobSpreads...)
	for _, spread := range combinedSpreads {
		si := &spreadInfo{weight: spread.Weight, desiredCounts: make(map[string]float64)}
		sumDesiredCounts := 0.0
		for _, st := range spread.SpreadTarget {
			desiredCount := (float64(st.Percent) / float64(100)) * float64(totalCount)
			si.desiredCounts[st.Value] = desiredCount
			sumDesiredCounts += desiredCount
		}
		// Account for remaining count only if there is any spread targets
		if sumDesiredCounts > 0 && sumDesiredCounts < float64(totalCount) {
			remainingCount := float64(totalCount) - sumDesiredCounts
			si.desiredCounts[implicitTarget] = remainingCount
		}
		spreads.byAttribute[spread.Attribute] = si
		spreads.sumWeights += int(spread.Weight)
	}
	iter.tgSpreadInfo[tg.Name] = spreads
}
