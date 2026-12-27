// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package structs

import (
	"testing"
	"time"

	autopilot "github.com/hashicorp/raft-autopilot"
	"github.com/shoenig/test/must"

	"github.com/bacanoo-io/norca/norca/ci"
)

// A server is healthy only when it heard from the leader within the threshold.
func TestRaftStats_ToAutopilotServerStats(t *testing.T) {
	ci.Parallel(t)

	conf := &autopilot.Config{LastContactThreshold: 200 * time.Millisecond}
	for contact, healthy := range map[string]bool{
		"0":            true, // the leader
		"35.123456ms":  true,
		"9.5s":         false,
		"never":        false,
		"":             false,
		"some garbage": false,
	} {
		t.Run(contact, func(t *testing.T) {
			stats := (&RaftStats{LastContact: contact, LastTerm: 2, LastIndex: 7}).ToAutopilotServerStats()
			must.Eq(t, 2, stats.LastTerm)
			must.Eq(t, 7, stats.LastIndex)
			must.Eq(t, healthy, stats.LastContact >= 0 && stats.LastContact <= conf.LastContactThreshold)
		})
	}
}
