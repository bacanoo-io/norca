// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package structs

import (
	"errors"
	"fmt"
)

// ClientVariables are the environment variables that only the client sets: where the directories
// of the task are, and which task it is. A program that finds the files of the task or itself by
// one of them must be able to rely on it.
var ClientVariables = []string{
	"NORCA_ALLOC_DIR",
	"NORCA_ALLOC_ID",
	"NORCA_ALLOC_INDEX",
	"NORCA_ALLOC_NAME",
	"NORCA_GROUP_NAME",
	"NORCA_JOB_ID",
	"NORCA_JOB_NAME",
	"NORCA_JOB_PARENT_ID",
	"NORCA_PARENT_CGROUP",
	"NORCA_SECRETS_DIR",
	"NORCA_SHORT_ALLOC_ID",
	"NORCA_TASK_DIR",
	"NORCA_TASK_NAME",
}

// validateEnv refuses the variables that only the client sets.
func (t *Task) validateEnv() error {
	var errs []error
	for _, name := range ClientVariables {
		if _, ok := t.Env[name]; ok {
			errs = append(errs, fmt.Errorf("env of task %q: %s is set by the client, a job cannot set it", t.Name, name))
		}
	}
	return errors.Join(errs...)
}
