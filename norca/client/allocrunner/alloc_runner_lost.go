// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package allocrunner

import (
	"sync"

	"github.com/bacanoo-io/norca/norca/norca/structs"
)

// loseState prepares the runner of an allocation whose state the client has lost: the servers
// have it as started, or its directory is there already. What the servers know takes the place
// of the lost state, as a restore would read it.
func (ar *allocRunner) loseState() {
	states := make(map[string]*structs.TaskState, len(ar.tasks))
	for name, tr := range ar.tasks {
		tr.LoseState()
		states[name] = tr.TaskState()
	}
	ar.state.DeploymentStatus = ar.alloc.DeploymentStatus.Copy()
	ar.taskCoordinator.Restore(states)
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
	for name, tr := range ar.tasks {
		wg.Go(func() {
			if err := tr.StopLost(); err != nil {
				lock.Lock()
				defer lock.Unlock()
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

// endUnknown returns whether a task ran whose end nobody saw, as the client had lost its state.
func (ar *allocRunner) endUnknown() bool {
	for _, tr := range ar.tasks {
		if tr.EndUnknown() {
			return true
		}
	}
	return false
}
