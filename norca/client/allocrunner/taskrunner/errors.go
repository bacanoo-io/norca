// Copyright (c) HashiCorp, Inc.
// Modifications Copyright (c) 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package taskrunner

import (
	"github.com/bacanoo-io/norca/norca/client/allocrunner/taskrunner/interfaces"
	"github.com/bacanoo-io/norca/norca/norca/structs"
)

var (
	// ErrTaskNotRunning is the error the template manager knows too.
	ErrTaskNotRunning = interfaces.ErrTaskNotRunning
)

// NewHookError contains an underlying err and a pre-formatted task event.
func NewHookError(err error, taskEvent *structs.TaskEvent) error {
	return &hookError{
		err:       err,
		taskEvent: taskEvent,
	}
}

type hookError struct {
	taskEvent *structs.TaskEvent
	err       error
}

func (h *hookError) Error() string {
	return h.err.Error()
}

// Recoverable is true if the underlying error is recoverable.
func (h *hookError) IsRecoverable() bool {
	return structs.IsRecoverable(h.err)
}
