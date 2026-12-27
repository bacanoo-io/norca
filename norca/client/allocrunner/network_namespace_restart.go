// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package allocrunner

import (
	"context"
	"errors"
	"fmt"
	"sync"

	"github.com/hashicorp/go-hclog"

	"github.com/bacanoo-io/norca/norca/client/allocrunner/taskrunner"
	"github.com/bacanoo-io/norca/norca/norca/structs"
)

// namespaceRecreatedReason is the restart reason of a task that the client
// restarts so that it runs in the network namespace created again for its
// alloc.
const namespaceRecreatedReason = "network namespace was recreated"

// reattachedTask is the part of a task runner that restartInNewNamespace
// uses.
type reattachedTask interface {
	Restart(ctx context.Context, event *structs.TaskEvent, failure bool) error
	MarkFailedKill(reason string)
}

// noteNamespaceCreated is told by the network hook that it created the
// network namespace of the alloc.
func (ar *allocRunner) noteNamespaceCreated() {
	ar.namespaceCreated.Store(true)
}

// hasReattachedTask reports whether the client found a task of the alloc
// running after a restart. Called before the task runners run.
func (ar *allocRunner) hasReattachedTask() bool {
	for _, tr := range ar.tasks {
		if tr.HasDriverHandle() {
			return true
		}
	}
	return false
}

// reattachedToLostNamespace returns the task runners that run a task the
// client reattached to after a restart, when the network hook had to create
// a new network namespace for the alloc: those tasks still run in the
// namespace that was lost. Called after the prerun hooks and before the task
// runners run, when only a restored task has a driver handle.
func (ar *allocRunner) reattachedToLostNamespace() map[string]reattachedTask {
	if !ar.restored || !ar.namespaceCreated.Load() {
		return nil
	}
	tasks := map[string]reattachedTask{}
	for name, tr := range ar.tasks {
		if tr.HasDriverHandle() {
			tasks[name] = tr
		}
	}
	return tasks
}

// restartInNewNamespace restarts the tasks so that they run in the new
// network namespace of their alloc. It takes the path of a restart through
// the API: the restart is not a failure and does not count against the
// restart policy. A task that cannot be restarted fails, and with it the
// alloc, which the servers then reschedule. A task that has exited meanwhile
// starts again in the new namespace, if it starts again.
func restartInNewNamespace(logger hclog.Logger, tasks map[string]reattachedTask) {
	var wg sync.WaitGroup
	for name, task := range tasks {
		wg.Add(1)
		go func() {
			defer wg.Done()
			event := structs.NewTaskEvent(structs.TaskRestartSignal).SetRestartReason(namespaceRecreatedReason)
			err := task.Restart(context.Background(), event, false)
			if err == nil || errors.Is(err, taskrunner.ErrTaskNotRunning) {
				return
			}
			logger.Error("failed to restart a task in the recreated network namespace", "task", name, "error", err)
			task.MarkFailedKill(fmt.Sprintf("failed to restart the task in the recreated network namespace: %v", err))
		}()
	}
	wg.Wait()
}
