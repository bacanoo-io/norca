// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package taskrunner

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"time"

	"github.com/bacanoo-io/norca/norca/client/allocrunner/taskrunner/state"
	"github.com/bacanoo-io/norca/norca/client/logmon"
	"github.com/bacanoo-io/norca/norca/helper/users/dynamic"
	"github.com/bacanoo-io/norca/norca/norca/structs"
	"github.com/bacanoo-io/norca/norca/plugins/drivers"
)

// The servers count an allocation as running whose state the client has lost, or cannot read.
// Its processes may still run, and nobody has a handle of them. The runner of such an
// allocation goes on as after a restart of the machine, with the task states that the servers
// have. But first it stops what is left of the tasks. When a driver cannot tell whether
// something is left, nothing is started.

// lostCgroupTimeout limits the wait for the path of the cgroup of a task, which is there at once
// when the client has cgroups of tasks at all.
const lostCgroupTimeout = 10 * time.Second

// LoseState makes this the runner of a task whose state is lost. The client has stored that
// already (state.LocalState.StateLost). A task that had ended runs again only with again, when
// what it made is lost as well. Called after NewTaskRunner and before Run.
func (tr *TaskRunner) LoseState(again bool) {
	tr.localState.StateLost = true
	if tr.state.State == structs.TaskStateDead {
		// The servers were told of its end
		if again {
			tr.lostAgain = true
			tr.state.State, tr.state.FinishedAt = structs.TaskStatePending, time.Time{}
		}
		return
	}
	tr.lostRun = !tr.state.StartedAt.IsZero() || tr.state.State == structs.TaskStateRunning
	tr.state.State = structs.TaskStatePending // it runs once this runner has started it

	// The process that is left has its dynamic user, and so have the files of the task
	if tr.usesDynamicUser() {
		if id, ok := tr.lostDynamicUser(); ok {
			tr.localState.Hooks[dynamicUserHookName] = &state.HookState{
				Data: map[string]string{dynamicUserStateKey: strconv.Itoa(int(id))},
			}
			tr.restoreDynamicUser()
		}
	}
}

// lostDynamicUser returns the dynamic user that the task had. The driver gave it the fifo of
// the output, which the client had made.
func (tr *TaskRunner) lostDynamicUser() (dynamic.UGID, bool) {
	if tr.logmonHookConfig.disabled {
		return 0, false
	}
	uid, ok := fifoOwner(tr.logmonHookConfig.stdoutFifo)
	id, allowed := dynamic.UGID(uid), tr.clientConfig.DynamicUsers
	return id, ok && id >= allowed.Min && id <= allowed.Max
}

// StopLost stops what is left of a task whose state is lost, and returns whether a process was
// there. It returns an error when something may still be left. EndLost has to follow, unless the
// runner shuts down: then the next client looks again.
func (tr *TaskRunner) StopLost() (bool, error) {
	if tr.TaskState().State == structs.TaskStateDead {
		return false, nil
	}
	found, err := tr.stopLostProcesses()
	if tr.lostAgain && !found && errors.Is(err, drivers.ErrLeftoverUnknown) {
		err = nil // the servers were told of its end, which is as good as the word of the driver
	}
	if err != nil {
		return found, fmt.Errorf("driver %q: %w", tr.Task().Driver, err)
	}
	tr.lostStopped = found

	// The process that collected the logs of the task waits for the next writer, and would
	// take a part of the lines of the new run
	if !tr.logmonHookConfig.disabled {
		if err := logmon.StopLeftover(tr.shutdownCtx, tr.logger, tr.logmonHookConfig.logDir, tr.taskName); err != nil {
			return found, fmt.Errorf("log collection: %w", err)
		}
	}
	return found, nil
}

// stopLostProcesses has the driver stop the processes of the task.
func (tr *TaskRunner) stopLostProcesses() (bool, error) {
	stopper, ok := tr.driver.(drivers.LeftoverStopper)
	if !ok {
		return false, drivers.ErrLeftoverUnknown
	}
	start := &drivers.TaskStart{AllocID: tr.allocID, Name: tr.taskName, TaskDir: tr.taskDir.Dir, StateLost: true}
	if tr.cpusetCgroupPathGetter != nil {
		ctx, cancel := context.WithTimeout(tr.shutdownCtx, lostCgroupTimeout)
		defer cancel()
		path, err := tr.cpusetCgroupPathGetter(ctx)
		if err != nil {
			// The driver may know the processes without it
			tr.logger.Warn("failed to get the cgroup of a task whose state is lost", "error", err)
		} else {
			start.CgroupPath = path
		}
	}
	return tr.tryStopLeftover(stopper, start, killFailureLimit, lostStateText)
}

// EndedWithMachine tells the runner, after StopLost could not tell whether something is left,
// that the tasks of this machine ended with it, and why that is known. It returns false when the
// driver runs its tasks on other machines.
func (tr *TaskRunner) EndedWithMachine(why string) bool {
	if tr.driverCapabilities != nil && tr.driverCapabilities.RemoteTasks {
		return false
	}
	tr.lostEnded = why
	return true
}

const lostStateText = "The client lost its state of the task."

// EndLost says what happens to the task after StopLost of all tasks of the allocation, and saves
// it. blocked is the error of StopLost, of this task or of another one of the allocation, which
// other names: then no task starts.
func (tr *TaskRunner) EndLost(blocked error, other string, startAgain bool) {
	if tr.TaskState().State == structs.TaskStateDead {
		tr.saveLost(false)
		return
	}
	event := structs.NewTaskEvent(structs.TaskRestoreFailed)
	switch {
	case blocked != nil && other == "":
		reason := "its processes could not be stopped"
		if errors.Is(blocked, drivers.ErrLeftoverUnknown) {
			reason = "whether a process of it still runs is not known"
		}
		event.SetDisplayMessage(fmt.Sprintf("%s The allocation has failed, and nothing is started beside the old task: %s (%v). "+
			"Look on this node for processes that use %s, and stop them", lostStateText, reason, blocked, tr.taskDir.Dir))
	case blocked != nil:
		event.SetDisplayMessage(fmt.Sprintf("%s It does not start again, because of what may be left of task %q", lostStateText, other))
	case tr.lostAgain && startAgain:
		event.SetDisplayMessage(lostStateText + " The task had ended, but what it made is gone with the directory of the allocation. " +
			"It runs again before the main task starts")
	case tr.lostAgain:
		event.SetDisplayMessage(lostStateText + " The task had ended, and does not run again")
	case tr.lostStopped && startAgain:
		event.SetDisplayMessage(lostStateText + " The process that was left is stopped, and the task starts again")
	case tr.lostStopped:
		event.SetDisplayMessage(lostStateText + " The process that was left is stopped")
	case tr.lostEnded != "" && startAgain:
		event.SetDisplayMessage(fmt.Sprintf("%s No process can be left: %s. The task starts again", lostStateText, tr.lostEnded))
	case tr.lostEnded != "":
		event.SetDisplayMessage(fmt.Sprintf("%s No process can be left: %s. How the task ended is not known", lostStateText, tr.lostEnded))
	case startAgain:
		event.SetDisplayMessage(lostStateText + " No process was left, and the task starts again")
	default:
		event.SetDisplayMessage(lostStateText + " No process was left, and how it ended is not known")
	}

	tr.lostLeft = blocked != nil && other == ""
	tr.saveLost(tr.lostLeft || tr.lostRun && !tr.lostStopped)
	tr.EmitEvent(event)
	if blocked != nil {
		tr.killCtxCancel()
	} else if !startAgain {
		tr.killRestored = tr.lostStopped
	}
}

// saveLost saves that nothing is to be stopped any more, and whether the end of the task is
// unknown. The state of the task is first: a client that ends in between looks for the processes
// again, and one that ends later goes on with a task that is to run again.
func (tr *TaskRunner) saveLost(endUnknown bool) {
	tr.stateLock.Lock()
	defer tr.stateLock.Unlock()
	tr.localState.StateLost, tr.localState.EndUnknown = false, endUnknown
	err := tr.stateDB.PutTaskState(tr.allocID, tr.taskName, tr.state)
	if err == nil {
		err = tr.stateDB.PutTaskRunnerLocalState(tr.allocID, tr.taskName, tr.localState)
	}
	if err != nil {
		// A restarted client looks for the processes again
		tr.logger.Warn("error persisting what became of a task whose state was lost", "error", err)
	}
}

// EndUnknown returns whether the task ran, and nobody saw how that run ended: the client had
// lost its state. A task that was started again since then is a new run.
func (tr *TaskRunner) EndUnknown() bool {
	tr.stateLock.RLock()
	defer tr.stateLock.RUnlock()
	return tr.localState.EndUnknown
}
