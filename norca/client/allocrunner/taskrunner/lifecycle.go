// Copyright (c) HashiCorp, Inc.
// Modifications Copyright (c) 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package taskrunner

import (
	"context"

	"github.com/bacanoo-io/norca/norca/helper/telemetry"
	"github.com/bacanoo-io/norca/norca/norca/structs"
)

// Restart restarts a task that is already running. Returns an error if the
// task is not running. Blocks until existing task exits or passed-in context
// is canceled.
func (tr *TaskRunner) Restart(ctx context.Context, event *structs.TaskEvent, failure bool) error {
	tr.logger.Trace("restart requested", "failure", failure, "event", event.GoString())

	taskState := tr.TaskState()
	if taskState == nil {
		return ErrTaskNotRunning
	}

	switch taskState.State {
	case structs.TaskStatePending, structs.TaskStateDead:
		return ErrTaskNotRunning
	}

	return tr.restartImpl(ctx, event, failure)
}

// ForceRestart restarts a task that is already running or reruns it if dead.
// Returns an error if the task is not able to rerun. Blocks until existing
// task exits or passed-in context is canceled.
//
// Callers must restart the AllocRuner taskCoordinator beforehand to make sure
// the task will be able to run again.
func (tr *TaskRunner) ForceRestart(ctx context.Context, event *structs.TaskEvent, failure bool) error {
	tr.logger.Trace("force restart requested", "failure", failure, "event", event.GoString())

	taskState := tr.TaskState()
	if taskState == nil {
		return ErrTaskNotRunning
	}

	tr.stateLock.Lock()
	localState := tr.localState.Copy()
	tr.stateLock.Unlock()

	if localState == nil {
		return ErrTaskNotRunning
	}

	switch taskState.State {
	case structs.TaskStatePending:
		return ErrTaskNotRunning

	case structs.TaskStateDead:
		// Tasks that are in the "dead" state are only allowed to restart if
		// their Run() method is still active.
		if localState.RunComplete {
			return ErrTaskNotRunning
		}
	}

	return tr.restartImpl(ctx, event, failure)
}

// restartImpl implements to task restart process.
//
// It should never be called directly as it doesn't verify if the task state
// allows for a restart.
func (tr *TaskRunner) restartImpl(ctx context.Context, event *structs.TaskEvent, failure bool) (err error) {
	// within alloc.restart, the restart is a task.restart span, the parent
	// of the next start attempt (Norca)
	ctx, span := tr.startPhaseSpan(ctx, telemetry.SpanTaskRestart)
	if span.IsRecording() {
		defer func() { telemetry.EndSpan(span, err) }()
		tr.TraceNextStart(ctx, nil)
	}

	// Check if the task is able to restart based on its state and the type of
	// restart event that was triggered.
	taskState := tr.TaskState()
	if taskState == nil {
		return ErrTaskNotRunning
	}

	// Emit the event since it may take a long time to kill
	tr.EmitEvent(event)

	// Tell the restart tracker that a restart triggered the exit
	tr.restartTracker.SetRestartTriggered(failure)

	// Signal a restart to unblock tasks that are in the "dead" state, but
	// don't block since the channel is buffered. Only one signal is enough to
	// notify the tr.Run() loop.
	// The channel must be signaled after SetRestartTriggered is called so the
	// tr.Run() loop runs again.
	if taskState.State == structs.TaskStateDead {
		select {
		case tr.restartCh <- struct{}{}:
		default:
		}
	}

	// Grab the handle to see if the task is still running and needs to be
	// killed.
	handle := tr.getDriverHandle()
	if handle == nil {
		return nil
	}

	// A client that restarts from here on has to know of the restart (Norca). After a
	// failure the exit code decides, which the restarted client sees too.
	if !failure {
		tr.storeRestartAsked(true)
	}
	return tr.stopForRestart(ctx, handle)
}

// stopForRestart stops the task that the run loop then runs again.
func (tr *TaskRunner) stopForRestart(ctx context.Context, handle *DriverHandle) error {
	// Signals wait for the task that comes of the restart; the run loop
	// clears the mark with the handle of the stopped task.
	tr.setRestarting(true)

	// Run the pre-kill hooks prior to restarting the task
	tr.preKill()

	// Grab a handle to the wait channel that will timeout with context cancelation
	// _before_ killing the task.
	waitCh, err := handle.WaitCh(ctx)
	if err != nil {
		tr.setRestarting(false)
		return err
	}

	// A restart stops the task as a kill does: after its shutdown_delay,
	// which gives the deregistration of its services time to spread.
	if _, exited := tr.waitShutdownDelay(waitCh, tr.EmitEvent); exited {
		return nil
	}

	// Kill the task using an exponential backoff in-case of failures.
	if _, err := tr.killTask(handle, waitCh); err != nil {
		// We couldn't successfully destroy the resource created.
		tr.logger.Error("failed to kill task. Resources may have been leaked", "error", err)
	}

	select {
	case <-waitCh:
	case <-ctx.Done():
		// the task may still run
		tr.setRestarting(false)
	}
	return nil
}

func (tr *TaskRunner) Signal(event *structs.TaskEvent, s string) error {
	tr.logger.Trace("signal requested", "signal", s)

	// Grab the handle; there is none while a restart stops the task
	handle := tr.signalHandle()

	// Check it is running
	if handle == nil {
		return ErrTaskNotRunning
	}

	// Emit the event
	tr.EmitEvent(event)

	// Send the signal
	return handle.Signal(s)
}

// Kill a task. Blocks until task exits or context is canceled. State is set to
// dead.
func (tr *TaskRunner) Kill(ctx context.Context, event *structs.TaskEvent) (err error) {
	tr.logger.Trace("kill requested")

	// within a phase of the allocation, the kill is a task.stop span (Norca)
	_, span := tr.startPhaseSpan(ctx, telemetry.SpanTaskStop)
	defer func() { telemetry.EndSpan(span, err) }()

	// A client that restarts from here on has to know of the kill (Norca)
	tr.storeKillAsked()

	// Cancel the task runner to break out of restart delay or the main run
	// loop.
	tr.killCtxCancel()

	// Emit kill event
	if event != nil {
		tr.logger.Trace("kill event", "event_type", event.Type, "event_reason", event.KillReason)
		tr.EmitEvent(event)
	}

	select {
	case <-tr.WaitCh():
	case <-tr.serversGoneCh:
		// The task has ended when its stop hooks begin. What they still ask
		// others for does not hold back the kill of the next task (Norca).
		select {
		case <-tr.endedCh:
		case <-tr.WaitCh():
		case <-ctx.Done():
			return ctx.Err()
		}
	case <-ctx.Done():
		return ctx.Err()
	}

	return tr.getKillErr()
}

// storeKillAsked persists that the task is to be killed, unless it is dead already
// (Norca).
func (tr *TaskRunner) storeKillAsked() {
	tr.stateLock.Lock()
	defer tr.stateLock.Unlock()
	if tr.state.State == structs.TaskStateDead || tr.localState.KillAsked {
		return
	}
	tr.localState.KillAsked = true
	if err := tr.stateDB.PutTaskRunnerLocalState(tr.allocID, tr.taskName, tr.localState); err != nil {
		tr.logger.Warn("error persisting that the task is to be killed", "error", err)
	}
}

// storeRestartAsked persists that the task is to be restarted on request, or that it is not
// any more (Norca).
func (tr *TaskRunner) storeRestartAsked(asked bool) {
	tr.stateLock.Lock()
	defer tr.stateLock.Unlock()
	if tr.localState.RestartAsked == asked {
		return
	}
	tr.localState.RestartAsked = asked
	if err := tr.stateDB.PutTaskRunnerLocalState(tr.allocID, tr.taskName, tr.localState); err != nil {
		tr.logger.Warn("error persisting whether the task is to be restarted", "error", err)
	}
}

func (tr *TaskRunner) IsRunning() bool {
	return tr.getDriverHandle() != nil
}
