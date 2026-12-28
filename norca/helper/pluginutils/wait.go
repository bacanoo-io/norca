// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package pluginutils

import (
	"context"
	"time"

	plugin "github.com/hashicorp/go-plugin"
	"google.golang.org/grpc/connectivity"
)

// exitPoll is how often WaitExit looks at a process whose connection is lost. That a
// process has ended is known at once when it is a child, and within a second when not.
const exitPoll = 100 * time.Millisecond

// WaitExit waits until the process of a plugin that serves gRPC has ended, and reports
// whether it has: false when ctx ended first. It does not poll while the plugin is
// connected, as the end of the process ends the connection.
func WaitExit(ctx context.Context, client *plugin.Client) bool {
	var conn interface {
		GetState() connectivity.State
		WaitForStateChange(context.Context, connectivity.State) bool
		Connect()
	}
	if protocol, err := client.Client(); err == nil {
		if g, ok := protocol.(*plugin.GRPCClient); ok {
			conn = g.Conn
		}
	}

	timer := time.NewTimer(exitPoll)
	defer timer.Stop()
	for !client.Exited() {
		if conn != nil {
			switch conn.GetState() {
			case connectivity.Ready:
				if !conn.WaitForStateChange(ctx, connectivity.Ready) {
					return client.Exited()
				}
				continue
			case connectivity.Idle:
				conn.Connect()
			}
		}
		timer.Reset(exitPoll)
		select {
		case <-ctx.Done():
			return client.Exited()
		case <-timer.C:
		}
	}
	return true
}
