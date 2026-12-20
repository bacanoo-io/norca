// Copyright (c) HashiCorp, Inc.
// Modifications Copyright (c) 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package config

import (
	"fmt"
	"time"

	"github.com/bacanoo-io/norca/norca/norca/structs/config"
)

// DrainConfig describes a Node's drain behavior on graceful shutdown.
type DrainConfig struct {
	// Deadline is the duration after the drain starts when client will stop
	// waiting for allocations to stop.
	Deadline time.Duration

	// IgnoreSystemJobs allows systems jobs to remain on the node even though it
	// has been marked for draining.
	IgnoreSystemJobs bool

	// Force causes the drain to stop all the allocations immediately, ignoring
	// their jobs' migrate blocks.
	Force bool
}

// SelfDrainMargin is the time a drain on shutdown is given on top of its own
// limit: the servers must reach the deadline and record the end of the drain
// before the client stops waiting for it.
const SelfDrainMargin = 5 * time.Second

// SelfDrainTimeout returns how long the drain of the node on shutdown may
// take, the margin included. A forced drain stops the allocations at once, so
// it takes as long as their tasks take to stop, at most maxKillTimeout. A
// drain without a deadline has no limit: limited is false.
func (d *DrainConfig) SelfDrainTimeout(maxKillTimeout time.Duration) (timeout time.Duration, limited bool) {
	switch {
	case d.Force || d.Deadline < 0:
		return maxKillTimeout + SelfDrainMargin, true
	case d.Deadline == 0:
		return 0, false
	default:
		return d.Deadline + SelfDrainMargin, true
	}
}

// DrainConfigFromAgent creates the internal read-only copy of the client
// agent's DrainConfig.
func DrainConfigFromAgent(c *config.DrainConfig) (*DrainConfig, error) {
	if c == nil {
		return nil, nil
	}

	deadline := time.Hour
	ignoreSystemJobs := false
	force := false

	if c.Deadline != nil {
		var err error
		deadline, err = time.ParseDuration(*c.Deadline)
		if err != nil {
			return nil, fmt.Errorf("error parsing Deadline: %w", err)
		}
	}
	if c.IgnoreSystemJobs != nil {
		ignoreSystemJobs = *c.IgnoreSystemJobs
	}
	if c.Force != nil {
		force = *c.Force
	}

	return &DrainConfig{
		Deadline:         deadline,
		IgnoreSystemJobs: ignoreSystemJobs,
		Force:            force,
	}, nil
}
