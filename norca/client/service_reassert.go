// Copyright (c) 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package client

import "github.com/bacanoo-io/norca/norca/client/serviceregistration/nsd"

// heartbeatRestoredNode reports whether a heartbeat brought the node back
// after the servers had marked it down or disconnected: the heartbeat wrote a
// status change (a non-zero index) though the node had heartbeated before.
// The servers delete the Norca service registrations of a node they mark
// down, so the client then registers those of its running allocations again.
func heartbeatRestoredNode(respIndex uint64, haveHeartbeated bool) bool {
	return respIndex != 0 && haveHeartbeated
}

// reassertServices makes the Norca service registrations of the running
// allocations go to the servers again. It does not wait for them.
func (c *Client) reassertServices() {
	if h, ok := c.nomadService.(*nsd.ServiceRegistrationHandler); ok {
		h.Reassert()
	}
}
