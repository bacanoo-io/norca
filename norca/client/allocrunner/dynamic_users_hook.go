// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package allocrunner

import (
	"errors"
	"os"

	"github.com/bacanoo-io/norca/norca/client/allocrunner/interfaces"
	"github.com/bacanoo-io/norca/norca/helper/users/dynamic"
)

// dynamicUsersHook gives the tasks of the allocation that run as a dynamic user one, before
// anything makes a file for them. Those that came with the data of the previous allocation keep
// theirs, so it runs behind the migration. The IDs are in use until the directory of the
// allocation is removed, which is the work of an earlier hook.
type dynamicUsersHook struct {
	allocID  string
	allocDir string
	ids      *dynamic.IDs
	tasks    func() []string // that run as a dynamic user
}

var (
	_ interfaces.RunnerPrerunHook  = (*dynamicUsersHook)(nil)
	_ interfaces.RunnerDestroyHook = (*dynamicUsersHook)(nil)
)

func (*dynamicUsersHook) Name() string { return "dynamic_users" }

func (h *dynamicUsersHook) Prerun() error {
	return h.ids.Assign(h.allocID, h.tasks()...)
}

func (h *dynamicUsersHook) Destroy() error {
	if _, err := os.Lstat(h.allocDir); !errors.Is(err, os.ErrNotExist) {
		return nil // files in it still have the owners
	}
	return h.ids.Release(h.allocID)
}

// dynamicUserTasks returns the names of the tasks that run as a dynamic user.
func (ar *allocRunner) dynamicUserTasks() []string {
	alloc := ar.Alloc()
	var names []string
	for _, task := range alloc.Job.LookupTaskGroup(alloc.TaskGroup).Tasks {
		if tr := ar.tasks[task.Name]; tr != nil && tr.UsesDynamicUser() {
			names = append(names, task.Name)
		}
	}
	return names
}
