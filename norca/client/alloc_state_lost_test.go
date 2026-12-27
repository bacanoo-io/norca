// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package client

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/shoenig/test/must"

	"github.com/bacanoo-io/norca/norca/norca/mock"
	"github.com/bacanoo-io/norca/norca/norca/structs"
)

// What the client takes for an allocation that it had before.
func TestClient_stateLost(t *testing.T) {
	started := map[string]*structs.TaskState{"web": {State: structs.TaskStatePending, StartedAt: time.Now()}}
	directory := func(t *testing.T, c *Client, alloc *structs.Allocation) {
		must.NoError(t, os.MkdirAll(filepath.Join(c.GetConfig().AllocDir, alloc.ID), 0o755))
	}
	for name, tc := range map[string]struct {
		status    string
		states    map[string]*structs.TaskState
		setup     []func(*testing.T, *Client, *structs.Allocation)
		lost, ran bool
	}{
		"new":                         {status: structs.AllocClientStatusPending},
		"running":                     {status: structs.AllocClientStatusRunning, lost: true, ran: true},
		"unknown":                     {status: structs.AllocClientStatusUnknown, lost: true, ran: true},
		"ended":                       {status: structs.AllocClientStatusComplete},
		"pending, a task was started": {status: structs.AllocClientStatusPending, states: started, lost: true, ran: true},
		"pending, with a directory": {status: structs.AllocClientStatusPending, lost: true,
			setup: []func(*testing.T, *Client, *structs.Allocation){directory}},
		"pending, known as never started": {status: structs.AllocClientStatusPending,
			setup: []func(*testing.T, *Client, *structs.Allocation){directory,
				func(_ *testing.T, c *Client, alloc *structs.Allocation) { c.neverStarted[alloc.ID] = struct{}{} }}},
	} {
		t.Run(name, func(t *testing.T) {
			c, cleanup := TestClient(t, nil)
			defer func() { _ = cleanup() }()
			alloc := mock.Alloc()
			alloc.ClientStatus, alloc.TaskStates = tc.status, tc.states
			for _, setup := range tc.setup {
				setup(t, c, alloc)
			}
			lost, ran := c.stateLost(alloc)
			must.Eq(t, tc.lost, lost)
			must.Eq(t, tc.ran, ran)
		})
	}
}
