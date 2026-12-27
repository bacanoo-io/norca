// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package client

import (
	"fmt"
	"os"
	"path/filepath"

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
