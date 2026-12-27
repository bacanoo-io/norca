// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package taskrunner

import (
	"errors"
	"fmt"
	"time"

	"github.com/bacanoo-io/norca/norca/norca/structs"
	"github.com/bacanoo-io/norca/norca/plugins/drivers"
)

// The driver starts the process of a task, and the client saves its handle after that. A client
// that ends in between has no handle after its restart. So it saves that a start is about to
// begin, and a restarted client that finds this without a handle stops what was left before it
// starts the task again.

// storePendingStart saves that the driver is about to start the task. The handle of the run
// before goes with the same write: that task is gone.
func (tr *TaskRunner) storePendingStart(cfg *drivers.TaskConfig) error {
	tr.stateLock.Lock()
	defer tr.stateLock.Unlock()
	tr.localState.TaskHandle = nil
	tr.localState.DriverNetwork = nil
	tr.localState.PendingStart = drivers.NewTaskStart(cfg)
	if err := tr.stateDB.PutTaskRunnerLocalState(tr.allocID, tr.taskName, tr.localState); err != nil {
		tr.localState.PendingStart = nil
		return err
	}
	return nil
}

// clearPendingStart saves that nothing is left of the start any more.
func (tr *TaskRunner) clearPendingStart() {
	tr.stateLock.Lock()
	defer tr.stateLock.Unlock()
	if tr.localState.PendingStart == nil {
		return
	}
	tr.localState.PendingStart = nil
	if err := tr.stateDB.PutTaskRunnerLocalState(tr.allocID, tr.taskName, tr.localState); err != nil {
		// A restarted client looks for the processes of this start and finds none
		tr.logger.Warn("error persisting that no start of the task is pending", "error", err)
	}
}

// stopLeftover stops what is left of a start that the end of the client interrupted, whether or
// not the task is to run again. It returns false when the client shuts down before that; the
// next one goes on with it. When the processes cannot be stopped, the task is not started: it
// fails, unless it is killed anyway.
func (tr *TaskRunner) stopLeftover() bool {
	tr.stateLock.RLock()
	start := tr.localState.PendingStart
	dead := tr.state.State == structs.TaskStateDead
	tr.stateLock.RUnlock()
	if start == nil {
		return true
	}

	event := structs.NewTaskEvent(structs.TaskStartInterrupted)
	if stopper, ok := tr.driver.(drivers.LeftoverStopper); ok {
		attempts := killFailureLimit
		if dead {
			attempts = 1
		}
		found, err := tr.tryStopLeftover(stopper, start, attempts, "The client ended while it started the task.")
		if tr.shutdownCtx.Err() != nil {
			return false
		}
		if err != nil {
			tr.logger.Error("failed to stop what is left of an interrupted start; processes may be left", "error", err)
			tr.processesLeft()
			switch {
			case dead:
			case tr.killCtx.Err() != nil:
				tr.setKillErr(fmt.Errorf("failed to stop what is left of an interrupted start: %w", err))
			default:
				tr.MarkFailedKill(fmt.Sprintf("failed to stop what is left of an interrupted start: %v", err))
			}
			return true
		}
		if found {
			event.SetMessage("The client ended while it started the task. The process that was left is stopped")
		} else {
			event.SetMessage("The client ended while it started the task. No process was left")
		}
	} else {
		tr.logger.Warn("the client ended while it started the task, and the driver cannot look for the process that may be left",
			"driver", tr.Task().Driver, "task_id", start.ID)
		event.SetMessage(fmt.Sprintf("The client ended while it started the task. The driver %q cannot look for the process that may be left",
			tr.Task().Driver))
	}

	// The event is first: a client that ends in between tells it once more
	if !dead {
		tr.EmitEvent(event)
	}
	tr.clearPendingStart()
	return true
}

// tryStopLeftover calls the driver until it succeeds, waiting longer each time. why says in the
// event why there may be processes.
func (tr *TaskRunner) tryStopLeftover(stopper drivers.LeftoverStopper, start *drivers.TaskStart, attempts int, why string) (bool, error) {
	// A leftover that an attempt found is one, also when only the next attempt has stopped it
	leftover := false
	killed := tr.killCtx.Done()
	for i := 0; ; i++ {
		task := tr.Task()
		found, err := stopper.StopLeftover(tr.shutdownCtx, start,
			min(task.KillTimeout, tr.clientConfig.MaxKillTimeout), task.KillSignal)
		leftover = leftover || found
		if err == nil || i+1 >= attempts || tr.shutdownCtx.Err() != nil || errors.Is(err, drivers.ErrLeftoverUnknown) {
			return leftover, err
		}
		if i == 0 {
			tr.EmitEvent(structs.NewTaskEvent(structs.TaskStartInterrupted).
				SetMessage(fmt.Sprintf("%s The process that was left is not stopped yet: %v", why, err)))
		}

		backoff := min((1<<(2*uint64(i)))*tr.leftoverBackoff, killBackoffLimit)
		tr.logger.Error("failed to stop what is left of an interrupted start", "backoff", backoff, "error", err)
		select {
		case <-time.After(backoff):
		case <-killed: // whoever asked for the kill waits
			killed = nil
		case <-tr.shutdownCtx.Done():
			return leftover, err
		}
	}
}
