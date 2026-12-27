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

// The last time at which the servers know of any of the tasks.
func TestLastKnown(t *testing.T) {
	begin := time.Date(2026, 12, 27, 10, 0, 0, 0, time.UTC)
	event := func(after time.Duration) []*structs.TaskEvent {
		return []*structs.TaskEvent{{Type: structs.TaskReceived, Time: begin.UnixNano()},
			{Type: structs.TaskSetup, Time: begin.Add(after).UnixNano()}, nil}
	}
	running := &structs.TaskState{State: structs.TaskStateRunning, StartedAt: begin}
	for name, tc := range map[string]struct {
		states   map[string]*structs.TaskState // of the tasks "web" and "side"
		expected time.Duration                 // after begin
		err      string
	}{
		"start": {states: map[string]*structs.TaskState{"web": running, "side": running}},
		"a sidecar that started later": {expected: time.Hour, states: map[string]*structs.TaskState{"web": running,
			"side": {State: structs.TaskStateRunning, StartedAt: begin.Add(time.Hour)}}},
		"a task that has ended": {expected: time.Hour, states: map[string]*structs.TaskState{"web": running,
			"side": {State: structs.TaskStateDead, StartedAt: begin.Add(time.Minute), FinishedAt: begin.Add(time.Hour)}}},
		"a restart": {expected: time.Hour, states: map[string]*structs.TaskState{"side": running,
			"web": {State: structs.TaskStatePending, StartedAt: begin, LastRestart: begin.Add(time.Hour)}}},
		"an event, whose start may have followed": {expected: time.Hour, states: map[string]*structs.TaskState{"side": running,
			"web": {State: structs.TaskStatePending, StartedAt: begin, Events: event(time.Hour)}}},
		"a task that never started": {states: map[string]*structs.TaskState{"web": running,
			"side": {State: structs.TaskStatePending}}},
		"no record of a task":       {err: "side", states: map[string]*structs.TaskState{"web": running}},
		"an empty record of a task": {err: "side", states: map[string]*structs.TaskState{"web": running, "side": nil}},
		"no record":                 {err: "not known"},
		"runs without a start":      {err: "side", states: map[string]*structs.TaskState{"web": running, "side": {State: structs.TaskStateRunning}}},
		"no start of any of its tasks": {err: "not known", states: map[string]*structs.TaskState{
			"web": {State: structs.TaskStatePending, Events: event(0)}, "side": {State: structs.TaskStatePending}}},
	} {
		t.Run(name, func(t *testing.T) {
			alloc := mock.Alloc()
			side := alloc.Job.TaskGroups[0].Tasks[0].Copy()
			side.Name = "side"
			alloc.Job.TaskGroups[0].Tasks = append(alloc.Job.TaskGroups[0].Tasks, side)
			alloc.TaskStates = tc.states
			last, err := lastKnown(alloc)
			if tc.err != "" {
				must.ErrorContains(t, err, tc.err)
				return
			}
			must.NoError(t, err)
			must.Eq(t, begin.Add(tc.expected), last.UTC())
		})
	}
}

// Nothing of an allocation is left on a machine that was started after it, when its directory
// is gone as well.
func TestClient_endedWithMachine(t *testing.T) {
	c, cleanup := TestClient(t, nil)
	defer func() { _ = cleanup() }()
	must.False(t, c.bootTime.IsZero())
	must.True(t, c.bootTime.Before(time.Now()))

	ago := func(d time.Duration) time.Time { return time.Now().Add(-d) }
	for name, tc := range map[string]struct {
		boot, start time.Time
		directory   bool
		err         string // empty when nothing is left
	}{
		"started since":                   {boot: ago(time.Hour), start: ago(2 * time.Hour)},
		"not started since":               {boot: ago(2 * time.Hour), start: ago(time.Hour), err: "was started at"},
		"less than the margin between":    {boot: ago(time.Hour), start: ago(time.Hour + bootMargin/2), err: "was started at"},
		"more than the margin between":    {boot: ago(time.Hour), start: ago(time.Hour + 2*bootMargin)},
		"a directory is there":            {boot: ago(time.Hour), start: ago(2 * time.Hour), directory: true, err: "directory"},
		"time of the boot not known":      {start: ago(time.Hour), err: "not known"},
		"time of the boot in the future":  {boot: ago(-time.Hour), start: ago(time.Hour), err: "in the future"},
		"time of the start in the future": {boot: ago(time.Hour), start: ago(-time.Hour), err: "was started at"},
		"both in the future":              {boot: ago(-2 * time.Hour), start: ago(-time.Hour), err: "in the future"},
		"time of the start not known":     {boot: ago(time.Hour), err: "not known"},
	} {
		t.Run(name, func(t *testing.T) {
			c.bootTime = tc.boot
			alloc := mock.Alloc()
			alloc.TaskStates = map[string]*structs.TaskState{"web": {State: structs.TaskStatePending, StartedAt: tc.start}}
			if tc.directory {
				must.NoError(t, os.MkdirAll(filepath.Join(c.GetConfig().AllocDir, alloc.ID), 0o755))
			}
			why, err := c.endedWithMachine(alloc)
			if tc.err != "" {
				must.ErrorContains(t, err, tc.err)
				must.Eq(t, "", why)
				return
			}
			must.NoError(t, err)
			must.StrContains(t, why, tc.boot.UTC().Format(time.RFC3339))
			must.StrContains(t, why, tc.start.UTC().Format(time.RFC3339))
		})
	}
}
