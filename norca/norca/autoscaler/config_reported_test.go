// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package autoscaler

import (
	"testing"
	"time"

	"github.com/bacanoo-io/norca/norca/ci"
	"github.com/shoenig/test/must"
)

// ReportedTTLMax is the longest time reported values may stay current: 5
// minutes unless set, and always above zero.
func TestAutoscalerConfig_ReportedTTLMax(t *testing.T) {
	ci.Parallel(t)

	cfg := DefaultConfig()
	must.Eq(t, 5*time.Minute, cfg.ReportedTTLMax)
	must.NoError(t, cfg.Validate())

	cfg.ReportedTTLMax = 2 * time.Minute
	must.NoError(t, cfg.Validate())
	must.Eq(t, 2*time.Minute, cfg.Copy().ReportedTTLMax)

	for _, bad := range []time.Duration{0, -time.Second} {
		cfg.ReportedTTLMax = bad
		must.ErrorContains(t, cfg.Validate(), "reported_ttl_max must be greater than 0")
	}
}
