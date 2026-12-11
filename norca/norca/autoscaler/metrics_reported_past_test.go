// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package autoscaler

import (
	"testing"
	"time"

	"github.com/bacanoo-io/norca/norca/ci"
	"github.com/bacanoo-io/norca/norca/norca/autoscaler/sdk"
	"github.com/shoenig/test/must"
)

// A window that ended before the time to live of the value is not answered
// from the older buckets: the value it would give has expired.
func TestUsageCollector_ReportedPastWindowIsExpired(t *testing.T) {
	ci.Parallel(t)

	clock := &fakeClock{now: time.Unix(1_700_000_000, 0)}
	c := newUsageCollector()
	c.setActive(true, time.Minute, clock.Now())
	apm := reportedAPM(c, clock, 10*time.Second)
	start := clock.Now()

	c.recordReported(clock.Now(), reportedMsg("api", clock.Now(), 0, map[string]float64{"queue_depth": 1}))
	clock.Advance(50 * time.Second)
	c.recordReported(clock.Now(), reportedMsg("api", clock.Now(), 0, map[string]float64{"queue_depth": 9}))
	clock.Advance(10 * time.Second)

	// The time to live is 30s: now - 30s is start + 30s.
	past := sdk.TimeRange{From: start.Add(-10 * time.Second), To: start.Add(10 * time.Second)}
	_, err := apm.Query("reported.queue_depth", past)
	must.ErrorIs(t, err, errNoReportedValue)

	// An instant query in the past is no different.
	instant := sdk.TimeRange{From: start.Add(5 * time.Second), To: start.Add(5 * time.Second)}
	_, err = apm.Query("reported.queue_depth", instant)
	must.ErrorIs(t, err, errNoReportedValue)

	// A window that reaches into the time to live is answered.
	ms, err := apm.Query("reported.queue_depth", sdk.TimeRange{From: clock.Now().Add(-time.Minute), To: clock.Now()})
	must.NoError(t, err)
	must.Eq(t, 9.0, ms[0].Value)
}
