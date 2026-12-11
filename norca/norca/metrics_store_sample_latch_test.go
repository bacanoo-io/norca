// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package norca

import (
	"testing"

	"github.com/bacanoo-io/norca/norca/ci"
	"github.com/bacanoo-io/norca/norca/norca/autoscaler"
	"github.com/bacanoo-io/norca/norca/norca/metricsstore"
	"github.com/shoenig/test/must"
)

// A hold that began and ended between two samples is still written: the
// sample after it has held=1 for the reasons latched since the last one, and
// the one after that closes them with 0.
func TestScalingGauges_LatchedHoldBetweenSamples(t *testing.T) {
	ci.Parallel(t)

	// The policy is free at the sample, but was held by the cooldown and then
	// by a gate in between.
	sample := autoscaler.ScalingSample{
		PolicyID: "p1", Namespace: "default", Job: "shop", Group: "web",
		TargetRead: true, Desired: 4, Running: 4,
		HeldReasons: []string{autoscaler.HoldCooldown, autoscaler.HoldGate},
	}
	gauges, prev := scalingGauges([]autoscaler.ScalingSample{sample}, nil)
	got := scalingValues(gauges)
	must.Eq(t, 1.0, got[metricsstore.MetricScalingHeld+"/cooldown"].Value)
	must.Eq(t, 1.0, got[metricsstore.MetricScalingHeld+"/gate"].Value)

	// The next sample has nothing latched and no hold: both end.
	sample.HeldReasons = nil
	gauges, prev = scalingGauges([]autoscaler.ScalingSample{sample}, prev)
	got = scalingValues(gauges)
	must.Eq(t, 0.0, got[metricsstore.MetricScalingHeld+"/cooldown"].Value)
	must.Eq(t, 0.0, got[metricsstore.MetricScalingHeld+"/gate"].Value)
	must.MapEmpty(t, prev)

	// And then they have no gauge.
	gauges, _ = scalingGauges([]autoscaler.ScalingSample{sample}, prev)
	got = scalingValues(gauges)
	_, ok := got[metricsstore.MetricScalingHeld+"/cooldown"]
	must.False(t, ok)
	_, ok = got[metricsstore.MetricScalingHeld+"/gate"]
	must.False(t, ok)
}
