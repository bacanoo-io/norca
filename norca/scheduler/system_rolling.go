// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package scheduler

import (
	"github.com/bacanoo-io/norca/norca/norca/structs"
)

// updateLimits tells how many allocations of each group a rolling update of a system or
// sysbatch job may replace in this evaluation. A group without a limit is not in it.
type updateLimits map[string]*updateLimit

type updateLimit struct {
	strategy *structs.UpdateStrategy
	free     int // the places that are left
}

func newUpdateLimits(job *structs.Job) updateLimits {
	limits := make(updateLimits)
	if job.Stopped() {
		return limits
	}
	for _, tg := range job.TaskGroups {
		if strategy := systemUpdateStrategy(job, tg); strategy.Rolling() {
			limits[tg.Name] = &updateLimit{strategy: strategy, free: strategy.MaxParallel}
		}
	}
	return limits
}

// systemUpdateStrategy returns the update block that holds for a group of a system or
// sysbatch job: its own one, which has the values of the job in it for what it does not set
// (api.TaskGroup.Canonicalize), or that of the job.
func systemUpdateStrategy(job *structs.Job, tg *structs.TaskGroup) *structs.UpdateStrategy {
	if tg.Update != nil {
		return tg.Update
	}
	return &job.Update
}

// take uses a place for an update of the group, and returns false when none is left.
func (l updateLimits) take(group string) bool {
	limit := l[group]
	if limit == nil {
		return true
	}
	if limit.free <= 0 {
		return false
	}
	limit.free--
	return true
}

// giveBack returns the place of an update that was not made.
func (l updateLimits) giveBack(group string) {
	if limit := l[group]; limit != nil {
		limit.free++
	}
}
