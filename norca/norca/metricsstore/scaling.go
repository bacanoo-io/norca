// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package metricsstore

import "strings"

// The scaled targets (task groups and custom objects a scaling policy
// scales), sampled by the leader: the count that was asked for, the count that
// runs, the average count that ran over the window the checks looked at (the
// running count where no window average applies; no counts at all while the
// target was not read), and 1 while the policy is held for a reason
// (label reason), 0 in the sample after the hold ended. The labels ns, job and
// group name the task group of the policy, policy its ID; kind and name are
// those of a custom object target and empty for a task group.
//
// These are single-value series: the value is stored under the plain metric
// name, not as <name>.avg and <name>.max, and counts as one series toward
// max_series.
const (
	MetricScalingDesired  = "norca.scaling.desired"
	MetricScalingRunning  = "norca.scaling.running"
	MetricScalingObserved = "norca.scaling.observed"
	MetricScalingHeld     = "norca.scaling.held"
)

// scalingPrefix starts the metrics of the scaled targets.
const scalingPrefix = "norca.scaling."

// SingleValueGauge reports whether a gauge metric is stored as one series
// under its plain name: the scaling metrics.
func SingleValueGauge(metric string) bool {
	switch metric {
	case MetricScalingDesired, MetricScalingRunning, MetricScalingObserved, MetricScalingHeld:
		return true
	}
	return false
}

// scalingGauge reports whether a gauge metric belongs to a scaled target: the
// scaling metrics, and the values reported for an object (the servers keep
// those of the objects a policy scales only).
func scalingGauge(metric string) bool {
	return strings.HasPrefix(metric, scalingPrefix) || strings.HasPrefix(metric, ObjectReportedPrefix)
}

// gaugeSeriesCount is the number of series of a gauge metric.
func gaugeSeriesCount(metric string) int {
	if SingleValueGauge(metric) {
		return 1
	}
	return 2
}

// scaledReservePercent is the part of max_series, in percent, that only the
// series of scaled groups may use.
const scaledReservePercent = 5

// admitAtLocked reports whether n more series of the jobs fit when there are
// count now. The series of scaled groups (their usage and application values, the
// allocation counts and the scaling series) may use all of max_series; the
// others stop at max_series less the reserve (an integer share of max_series,
// so a small max_series has none). No max_series is no limit.
func (s *Store) admitAtLocked(count, n int, scaled bool) bool {
	limit := s.cfg.MaxSeries
	if limit <= 0 {
		return true
	}
	if !scaled {
		limit -= limit * scaledReservePercent / 100
	}
	return count+n <= limit
}

// admitLocked is admitAtLocked for the series there are now; s.mu is held.
func (s *Store) admitLocked(n int, scaled bool) bool {
	return s.admitAtLocked(s.jobSeriesLocked(), n, scaled)
}

// refusedLocked counts a series of the jobs that was not admitted: a scaled
// one as a scaled series, another as a dropped group. example names it in the
// log (warnRefused); s.mu is held.
func (s *Store) refusedLocked(scaled bool, example string) {
	s.refusedJobs.example = example
	if scaled {
		s.droppedScaledSeries.Add(1)
		return
	}
	s.droppedGroups.Add(1)
}
