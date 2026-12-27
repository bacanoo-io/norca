// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package client

import (
	"github.com/bacanoo-io/norca/norca/client/serviceregistration"
	"github.com/bacanoo-io/norca/norca/client/serviceregistration/nsd"
)

// localCheckStatusSetter is implemented by service registration handlers whose
// check watcher can follow checks executed by the client on their behalf (the
// liveness checks of Consul services).
type localCheckStatusSetter interface {
	SetLocalCheckStatusGetter(serviceregistration.CheckStatusGetter)
}

// setupCheckRoles makes the Consul check watcher read the results of the
// liveness checks the client executes for Consul services, once the check store
// and the service registration handlers exist.
func (c *Client) setupCheckRoles() {
	if setter, ok := c.consulService.(localCheckStatusSetter); ok {
		setter.SetLocalCheckStatusGetter(nsd.NewStatusGetter(c.checkStore))
	}
}
