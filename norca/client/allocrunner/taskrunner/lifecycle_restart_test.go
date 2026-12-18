// Copyright (c) 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package taskrunner

import (
	"testing"

	"github.com/bacanoo-io/norca/norca/ci"
	"github.com/bacanoo-io/norca/norca/helper/testlog"
	"github.com/bacanoo-io/norca/norca/norca/structs"
	"github.com/shoenig/test/must"
)

// TestTaskRunner_SignalDuringRestart checks that a signal finds no running
// task while a restart stops the task, and finds the task again once the
// run loop has the handle of the task that comes of the restart.
func TestTaskRunner_SignalDuringRestart(t *testing.T) {
	ci.Parallel(t)

	tr := &TaskRunner{logger: testlog.HCLogger(t), handle: &DriverHandle{}}
	event := structs.NewTaskEvent(structs.TaskSignaling)

	tr.setRestarting(true)
	must.ErrorIs(t, tr.Signal(event, "SIGHUP"), ErrTaskNotRunning)
	must.Nil(t, tr.signalHandle())

	// the next start sets the handle of the new task
	next := &DriverHandle{}
	tr.handleLock.Lock()
	tr.handle = next
	tr.restarting = false
	tr.handleLock.Unlock()
	must.Eq(t, next, tr.signalHandle())
}
