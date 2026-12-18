// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package norca

import (
	"testing"
	"time"

	"github.com/bacanoo-io/norca/norca/ci"
	"github.com/shoenig/test/must"
)

func TestGCTimeTableLimit(t *testing.T) {
	ci.Parallel(t)

	c := DefaultConfig()
	limit := gcTimeTableLimit(c)
	must.GreaterEq(t, c.RootKeyRotationThreshold+timeTableGranularity, limit)
	must.GreaterEq(t, timeTableLimit, limit)

	c = &Config{}
	must.Eq(t, timeTableLimit, gcTimeTableLimit(c))
}

// TestServer_TimeTableReachesThresholds asserts that the time table of a
// server reaches as far back as its root key rotation threshold, so that a
// key older than the threshold maps to an index and is rotated.
func TestServer_TimeTableReachesThresholds(t *testing.T) {
	ci.Parallel(t)

	s1, cleanup := TestServer(t, func(c *Config) {
		c.RootKeyRotationThreshold = 720 * time.Hour
	})
	defer cleanup()

	tt := s1.fsm.TimeTable()
	tt.l.RLock()
	size := cap(tt.table)
	tt.l.RUnlock()
	must.GreaterEq(t, int(720*time.Hour/timeTableGranularity), size)
}
