// Copyright (c) 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package client

import (
	"time"

	"github.com/bacanoo-io/norca/norca/helper"
)

// serviceReasserter is a service registration handler that can send the
// registrations of the running workloads to the servers again (the Norca
// provider, nsd.ServiceRegistrationHandler).
type serviceReasserter interface {
	Reassert() error
}

// serviceReassertTries bounds the tries of reassertServices: 1, 2, 4, 8 and
// 16 seconds apart. The next recovery of the node starts it again.
const (
	serviceReassertTries     = 6
	serviceReassertBaseWait  = time.Second
	serviceReassertWaitLimit = 16 * time.Second
)

// heartbeatRestoredNode reports whether a heartbeat brought the node back
// after the servers had marked it down or disconnected: the heartbeat wrote a
// status change (a non-zero index) though the node had heartbeated before.
// The servers delete the Norca service registrations of a node they mark
// down, so the client then registers those of its running allocations again.
func heartbeatRestoredNode(respIndex uint64, haveHeartbeated bool) bool {
	return respIndex != 0 && haveHeartbeated
}

// reassertServices sends the Norca service registrations of the running
// allocations to the servers again, retrying with a backoff until it succeeds,
// the tries run out or the client shuts down.
func (c *Client) reassertServices() {
	h, ok := c.nomadService.(serviceReasserter)
	if !ok {
		return
	}
	for attempt := 0; attempt < serviceReassertTries; attempt++ {
		if attempt > 0 {
			select {
			case <-time.After(helper.Backoff(serviceReassertBaseWait, serviceReassertWaitLimit, uint64(attempt-1))):
			case <-c.shutdownCh:
				return
			}
		}
		err := h.Reassert()
		if err == nil {
			c.logger.Info("service registrations sent again after the node came back")
			return
		}
		c.logger.Warn("failed to send service registrations again", "error", err, "attempt", attempt+1)
	}
}
