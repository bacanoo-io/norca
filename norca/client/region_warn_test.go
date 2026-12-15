// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package client

import (
	"testing"
	"time"

	"github.com/shoenig/test/must"

	"github.com/bacanoo-io/norca/norca/ci"
)

// The warning of a client pointed at the servers of another region comes
// at most once a minute, however often the registration is retried.
func TestClient_RegionMismatchWarnOnceAMinute(t *testing.T) {
	ci.Parallel(t)

	start := time.Date(2026, 12, 15, 10, 0, 0, 0, time.UTC)
	warn := onceEvery{interval: regionMismatchWarnInterval}

	must.True(t, warn.allow(start), must.Sprint("the first refusal warns"))

	// The registration is retried about every second: no warning within
	// the minute.
	for i := 1; i < 60; i++ {
		must.False(t, warn.allow(start.Add(time.Duration(i)*time.Second)),
			must.Sprintf("a retry %ds after the warning", i))
	}

	must.True(t, warn.allow(start.Add(time.Minute)), must.Sprint("a minute later it warns again"))
	must.False(t, warn.allow(start.Add(time.Minute+time.Second)))
	must.Eq(t, time.Minute, regionMismatchWarnInterval)
}
