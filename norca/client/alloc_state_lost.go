// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package client

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"time"

	"github.com/hashicorp/go-hclog"
	"github.com/shirou/gopsutil/v3/host"

	trstate "github.com/bacanoo-io/norca/norca/client/allocrunner/taskrunner/state"
	"github.com/bacanoo-io/norca/norca/norca/structs"
)

// The servers can send an allocation that this client had before, and of which it has no state:
// the state directory was removed or is of an empty disk, or a part of it does not read. Its
// tasks may still run, or a client of before may have stopped them.

// stateLost returns whether the client had the allocation before and has lost what it had stored
// of it. ran tells that a task of it was started; without it only the directory of the
// allocation is there, and a task may have been started since the servers last heard of it.
// allocLock is held.
func (c *Client) stateLost(alloc *structs.Allocation) (lost, ran bool) {
	_, neverStarted := c.neverStarted[alloc.ID]
	delete(c.neverStarted, alloc.ID)
	switch alloc.ClientStatus {
	case structs.AllocClientStatusPending, "":
	case structs.AllocClientStatusRunning, structs.AllocClientStatusUnknown:
		return true, true
	default:
		return false, false // it has ended
	}
	for _, state := range alloc.TaskStates {
		if state != nil && (!state.StartedAt.IsZero() || state.State == structs.TaskStateRunning) {
			return true, true
		}
	}
	if neverStarted {
		return false, false
	}
	_, err := os.Lstat(filepath.Join(c.GetConfig().AllocDir, alloc.ID))
	return !os.IsNotExist(err), false
}

// storeStateLost puts into the place of the state of the allocation that it is lost. A client
// that ends before it has stopped what is left has to know that. What did not read is named in
// the log since the start of the client.
func (c *Client) storeStateLost(alloc *structs.Allocation) error {
	if err := c.stateDB.DeleteAllocationBucket(alloc.ID); err != nil {
		return fmt.Errorf("failed to remove the damaged state: %w", err)
	}
	if err := c.checkStore.Purge(alloc.ID); err != nil {
		return fmt.Errorf("failed to remove the check results: %w", err)
	}
	group := alloc.Job.LookupTaskGroup(alloc.TaskGroup)
	if group == nil {
		return nil
	}
	for _, task := range group.Tasks {
		state := trstate.NewLocalState()
		state.StateLost = true
		if err := c.stateDB.PutTaskRunnerLocalState(alloc.ID, task.Name, state); err != nil {
			return fmt.Errorf("failed to store that the state is lost: %w", err)
		}
	}
	return nil
}

// stateLostBefore returns whether a client before this one had lost the state of the allocation,
// and did not come to the end of storeStateLost and what follows.
func (c *Client) stateLostBefore(alloc *structs.Allocation) bool {
	group := alloc.Job.LookupTaskGroup(alloc.TaskGroup)
	if group == nil {
		return false
	}
	for _, task := range group.Tasks {
		state, _, err := c.stateDB.GetTaskRunnerState(alloc.ID, task.Name)
		if err == nil && state != nil && state.StateLost {
			return true
		}
	}
	return false
}

// bootMargin is by how much the start of the machine has to be later than what is known of the
// tasks. The time of the start is counted in whole seconds from a clock that is corrected while
// the machine runs, most of all soon after its start, when the first tasks start too. A minute
// is more than such a correction. It costs little: a task that started in the last minute
// before the machine went down is one of which nothing is sure.
const bootMargin = time.Minute

// readBootTime returns when this machine was started, or zero when the system does not tell. In
// a container that is the start of the host, which is before the start of the container, or that
// of the container.
func readBootTime(logger hclog.Logger) time.Time {
	seconds, err := host.BootTime()
	if err != nil || seconds == 0 {
		logger.Warn("cannot read when this machine was started", "error", err)
		return time.Time{}
	}
	return time.Unix(int64(seconds), 0)
}

// endedWithMachine returns why no process of an allocation whose state is lost can be left,
// whatever its drivers can tell: this machine was started after the last start of its tasks. The
// error says why that is not sure. It trusts the clock of the machine, whose times the servers
// have.
//
// A start that the servers have not heard of was before the start of the machine as well, when no
// client has run this allocation since then. The directory of the allocation is asked for that:
// such a client would have made it. It does not show a client whose directory was removed
// afterwards, without another start of the machine. When the servers know of anything that this
// client did, it counts like a start, and a process that a driver finds counts more than this
// answer (allocRunner.stopLost).
func (c *Client) endedWithMachine(alloc *structs.Allocation) (string, error) {
	if c.bootTime.IsZero() {
		return "", errors.New("the start of the machine is not known")
	}
	if c.bootTime.After(time.Now()) {
		return "", fmt.Errorf("the start of the machine is in the future: %s", formatTime(c.bootTime))
	}
	if _, err := os.Lstat(filepath.Join(c.GetConfig().AllocDir, alloc.ID)); err == nil {
		return "", errors.New("the directory of the allocation is there")
	} else if !os.IsNotExist(err) {
		return "", fmt.Errorf("the directory of the allocation cannot be looked for: %w", err)
	}
	last, err := lastKnown(alloc)
	if err != nil {
		return "", err
	}
	if !c.bootTime.After(last.Add(bootMargin)) {
		return "", fmt.Errorf("the machine was started at %s, and its tasks are known from %s", formatTime(c.bootTime), formatTime(last))
	}
	return fmt.Sprintf("this machine was started at %s, after the last that is known of the allocation, from %s",
		formatTime(c.bootTime), formatTime(last)), nil
}

func formatTime(t time.Time) string {
	return t.UTC().Format(time.RFC3339)
}

// lastKnown returns the last time that the servers have from the tasks of an allocation that
// ran. That is of a start, or of an event that a start may have followed. It is an error when a
// task may have started at a time that they do not know.
func lastKnown(alloc *structs.Allocation) (time.Time, error) {
	var last time.Time
	started := false
	for _, state := range alloc.TaskStates {
		if state == nil {
			continue
		}
		started = started || !state.StartedAt.IsZero()
		times := []time.Time{state.StartedAt, state.LastRestart, state.FinishedAt}
		for _, event := range state.Events {
			if event != nil {
				times = append(times, time.Unix(0, event.Time))
			}
		}
		for _, t := range times {
			if t.After(last) {
				last = t
			}
		}
	}
	group := alloc.Job.LookupTaskGroup(alloc.TaskGroup)
	if group == nil || !started {
		return time.Time{}, errors.New("the start of the tasks is not known")
	}
	for _, task := range group.Tasks {
		state := alloc.TaskStates[task.Name]
		if state == nil || state.State == structs.TaskStateRunning && state.StartedAt.IsZero() {
			return time.Time{}, fmt.Errorf("the start of the task %q is not known", task.Name)
		}
	}
	return last, nil
}
