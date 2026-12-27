// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package taskrunner

import (
	"github.com/bacanoo-io/norca/norca/helper/users/dynamic"
	"github.com/bacanoo-io/norca/norca/norca/structs"
)

// UsesDynamicUser returns whether the task runs as a dynamic user: its driver supports them, and
// the task does not name a user. The runner of the allocation gives it one before it runs.
func (tr *TaskRunner) UsesDynamicUser() bool {
	return tr.driverCapabilities != nil && tr.driverCapabilities.DynamicWorkloadUsers && tr.Task().User == ""
}

// taskUser is the user the driver runs the task as: the user of the task, or the synthetic name
// of its dynamic user.
func (tr *TaskRunner) taskUser() string {
	if tr.UsesDynamicUser() {
		if id := tr.clientConfig.DynamicIDs.Of(tr.allocID, tr.taskName); id != 0 {
			return dynamic.String(id)
		}
	}
	return tr.Task().User
}

// taskWithUser is the task as the hooks see it: when it runs as a dynamic user, a copy with that
// user set, so that files the hooks write for the task user belong to it.
func (tr *TaskRunner) taskWithUser() *structs.Task {
	task, user := tr.Task(), tr.taskUser()
	if task.User == user {
		return task
	}
	t := *task
	t.User = user
	return &t
}

// processesLeft saves that a process of the task could not be stopped: nobody else gets its
// dynamic user, and no other allocation the data that it may still write.
func (tr *TaskRunner) processesLeft() {
	tr.clientConfig.DynamicIDs.MarkLeft(tr.allocID)
}
