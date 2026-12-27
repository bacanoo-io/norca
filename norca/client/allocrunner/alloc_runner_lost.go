// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package allocrunner

import (
	"errors"
	"os"
	"sync"

	"github.com/bacanoo-io/norca/norca/norca/structs"
	"github.com/bacanoo-io/norca/norca/plugins/drivers"
)

// loseState prepares the runner of an allocation whose state the client has lost: the servers
// have it as started, or its directory is there already. What the servers know takes the place
// of the lost state, as a restore would read it.
func (ar *allocRunner) loseState() {
	again := ar.prestartAgain()
	states := make(map[string]*structs.TaskState, len(ar.tasks))
	for name, tr := range ar.tasks {
		tr.LoseState(again && tr.Task().IsPrestart() && !tr.IsSidecarTask())
		states[name] = tr.TaskState()
	}
	ar.state.DeploymentStatus = ar.alloc.DeploymentStatus.Copy()
	ar.taskCoordinator.Restore(states)
}

// prestartAgain returns whether the prestart tasks that had ended have to run again: what they
// made for the main tasks is gone with the directory of the allocation, and a main task is still
// to start. When the allocation only comes to its end, they would run for nothing.
func (ar *allocRunner) prestartAgain() bool {
	if ar.alloc.TerminalStatus() {
		return false
	}
	if _, err := os.Lstat(ar.allocDir.AllocDir); !os.IsNotExist(err) {
		return false
	}
	mainStarts := false
	for _, tr := range ar.tasks {
		state := tr.TaskState()
		dead := state.State == structs.TaskStateDead
		switch {
		case tr.IsPoststopTask():
		case dead && (state.Failed || tr.IsLeader()):
			return false // handleTaskStateUpdates kills the other tasks
		case !dead && tr.Task().IsMain():
			mainStarts = true
		}
	}
	return mainStarts
}

// stopLost stops what is left of the tasks before anything else uses their directories, network
// and volumes. It returns false when no task may start: something may be left, or the runner
// shuts down.
func (ar *allocRunner) stopLost() bool {
	ar.logger.Warn("the state of the allocation is lost; stopping what is left of its tasks")
	if ar.cpusetManager != nil {
		ar.cpusetManager.AddAlloc(ar.Alloc()) // it knows the cgroups of the tasks then
	}

	var wg sync.WaitGroup
	var lock sync.Mutex
	failed := make(map[string]error)
	anyFound := false
	for name, tr := range ar.tasks {
		wg.Go(func() {
			found, err := tr.StopLost()
			lock.Lock()
			defer lock.Unlock()
			anyFound = anyFound || found
			if err != nil {
				failed[name] = err
			}
		})
	}
	wg.Wait()

	if ar.isShuttingDown() {
		for _, tr := range ar.tasks {
			tr.ShutdownBeforeStart()
		}
		return false
	}

	// A process that was there was started after the machine, whatever the clocks say. Then the
	// same client may have started the other tasks as well.
	if !anyFound {
		ar.dropEnded(failed)
	}

	var blocked error
	other := ""
	for name, err := range failed {
		ar.logger.Error("processes of a task whose state is lost may still run; the allocation fails", "task", name, "error", err)
		blocked, other = err, name
	}
	startAgain := ar.shouldRun()
	for name, tr := range ar.tasks {
		if err := failed[name]; err != nil {
			tr.EndLost(err, "", false)
		} else {
			tr.EndLost(blocked, other, startAgain)
		}
	}
	return blocked == nil
}

// dropEnded removes from the errors of StopLost those of the drivers that cannot tell whether
// something is left, when the machine was started after the tasks: then nothing is.
func (ar *allocRunner) dropEnded(failed map[string]error) {
	if ar.endedWithMachine == "" {
		return
	}
	for name, err := range failed {
		if errors.Is(err, drivers.ErrLeftoverUnknown) && ar.tasks[name].EndedWithMachine(ar.endedWithMachine) {
			delete(failed, name)
		}
	}
}

// endUnknown returns whether a task ran whose end nobody saw, as the client had lost its state.
func (ar *allocRunner) endUnknown() bool {
	for _, tr := range ar.tasks {
		if tr.EndUnknown() {
			return true
		}
	}
	return false
}
