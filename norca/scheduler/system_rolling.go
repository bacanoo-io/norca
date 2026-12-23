// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package scheduler

import (
	"github.com/bacanoo-io/norca/norca/norca/structs"
)

// updateLimits tells how many allocations a rolling update of a system or sysbatch job may
// replace in this evaluation.
type updateLimits struct {
	// free is the number of places left, nil without a limit.
	free *int
}

func newUpdateLimits(job *structs.Job) *updateLimits {
	limits := new(updateLimits)
	if !job.Stopped() && job.Update.Rolling() {
		free := job.Update.MaxParallel
		limits.free = &free
	}
	return limits
}

// take uses a place for an update of the group, and returns false when none is left.
func (l *updateLimits) take(string) bool {
	if l.free == nil {
		return true
	}
	if *l.free <= 0 {
		return false
	}
	*l.free--
	return true
}

// giveBack returns the place of an update that was not made.
func (l *updateLimits) giveBack(string) {
	if l.free != nil {
		*l.free++
	}
}
