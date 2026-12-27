// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package client

import (
	"time"

	"github.com/hashicorp/go-hclog"

	"github.com/bacanoo-io/norca/norca/norca/structs"
)

// ownClock compares the clock of the client with that of the leader, at each heartbeat that is
// answered. The leader decides whether the difference is too large, as it also sees the clocks of
// the others.
type ownClock struct {
	logger hclog.Logger

	// sample is what the last heartbeat showed, nil once it is reported.
	sample *structs.ClockSample

	// differs is what the leader said last.
	differs bool
}

// takeSample returns the sample to report with the next heartbeat, nil when there is no new one.
// It is given out once: when that heartbeat fails, the next one can come much later.
func (c *ownClock) takeSample() *structs.ClockSample {
	sample := c.sample
	c.sample = nil
	return sample
}

// answered handles the answer to a heartbeat that was sent and received at these times.
func (c *ownClock) answered(sent, received time.Time, leader *structs.ServerClock) {
	if leader == nil {
		return
	}
	ahead, roundTrip := structs.MeasureClock(sent, received, time.Unix(0, leader.Time))
	c.sample = &structs.ClockSample{Server: leader.Server, Ahead: ahead, RoundTrip: roundTrip}

	switch {
	case leader.Differs && !c.differs:
		c.logger.Warn("the clock of this node differs from that of the leader, the clocks of all nodes and servers have to be synchronized",
			"difference", structs.DescribeClock(ahead))
	case !leader.Differs && c.differs:
		c.logger.Info("the clock of this node agrees with that of the leader again")
	}
	c.differs = leader.Differs
}
