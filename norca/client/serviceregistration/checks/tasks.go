// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package checks

import "github.com/bacanoo-io/norca/norca/norca/structs"

// TasksOf returns the tasks that a check belongs to: when one of them starts,
// the check has to pass again. That of a task service is its task; task is
// empty for a group service. Its check belongs to the task that the check or
// the service names, and to every main task when they name none, as nothing
// tells which one answers. Sidecars and other tasks with a lifecycle have to be
// named.
func TasksOf(group *structs.TaskGroup, task string, service *structs.Service, check *structs.ServiceCheck) []string {
	for _, name := range []string{task, check.TaskName, service.TaskName} {
		if name != "" {
			return []string{name}
		}
	}
	return MainTasks(group)
}

// MainTasks returns the names of the tasks of group without a lifecycle.
func MainTasks(group *structs.TaskGroup) []string {
	var tasks []string
	for _, task := range group.Tasks {
		if task.Lifecycle == nil {
			tasks = append(tasks, task.Name)
		}
	}
	return tasks
}
