// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package structs

import (
	"slices"
	"time"
)

// TypePeriodicLaunchSkipped is the event type of a launch of a periodic job that was
// skipped: the job prohibits overlap and an instance of it ran, or JobEvent.SkipReason says
// why.
const TypePeriodicLaunchSkipped = "PeriodicLaunchSkipped"

// PeriodicLaunchSkipRequest notes that a launch of a periodic job was skipped, so that it
// does not count as missed.
type PeriodicLaunchSkipRequest struct {
	JobID  string
	Launch time.Time

	// Reason is for the event. It is empty if an instance still ran.
	Reason string
	WriteRequest
}

// SameSchedule returns whether both are launched at the same times.
func (p *PeriodicConfig) SameSchedule(o *PeriodicConfig) bool {
	if p == nil || o == nil {
		return p == o
	}
	return p.Enabled == o.Enabled && p.SpecType == o.SpecType && p.Spec == o.Spec &&
		slices.Equal(p.Specs, o.Specs) && p.TimeZone == o.TimeZone
}
