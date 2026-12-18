// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package norca

import "time"

// gcTimeTableLimit is how far back the time table of the FSM must reach for
// the thresholds of the server. The core jobs map a threshold to the Raft
// index of that time through the table; a time older than the oldest entry
// maps to index 0, so with a threshold longer than the table nothing it
// applies to was ever collected, and the root key was never rotated (the
// default rotation threshold is 30 days, the table held 72 hours).
func gcTimeTableLimit(c *Config) time.Duration {
	limit := timeTableLimit
	for _, threshold := range []time.Duration{
		c.EvalGCThreshold,
		c.BatchEvalGCThreshold,
		c.JobGCThreshold,
		c.NodeGCThreshold,
		c.DeploymentGCThreshold,
		c.CSIPluginGCThreshold,
		c.CSIVolumeClaimGCThreshold,
		c.ACLTokenExpirationGCThreshold,
		c.RootKeyGCThreshold,
		c.RootKeyRotationThreshold,
	} {
		// one more step of the table, so that the cutoff has an entry
		// older than it
		limit = max(limit, threshold+timeTableGranularity)
	}
	return limit
}
