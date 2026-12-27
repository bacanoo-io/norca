// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package taskrunner

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/shoenig/test/must"

	"github.com/bacanoo-io/norca/norca/ci"
	cstate "github.com/bacanoo-io/norca/norca/client/state"
	"github.com/bacanoo-io/norca/norca/norca/structs"
	"github.com/bacanoo-io/norca/norca/plugins/drivers"
)

// The servers know that a task had ended which is to run again. That is enough when the driver
// cannot tell, but not against a process that the driver knows and cannot stop. A client that
// ends then knows what is to run.
func TestTaskRunner_LoseState_Again(t *testing.T) {
	ci.Parallel(t)
	notSure := drivers.ErrLeftoverUnknown
	for _, tc := range []struct {
		name  string
		again bool
		found bool
		err   error
		stops bool // the driver is asked
		fails bool
	}{
		{name: "stays ended", err: notSure},
		{name: "driver cannot tell", again: true, err: notSure, stops: true},
		{name: "nothing left", again: true, stops: true},
		{name: "stopped", again: true, found: true, stops: true},
		{name: "found, and more may be left", again: true, found: true, err: notSure, stops: true, fails: true},
		{name: "no answer", again: true, err: errors.New("no answer of the daemon"), stops: true, fails: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ci.Parallel(t)
			alloc := startTestAlloc()
			task := alloc.Job.TaskGroups[0].Tasks[0]
			begin := time.Now().Add(-time.Hour)
			alloc.TaskStates = map[string]*structs.TaskState{task.Name: {State: structs.TaskStateDead, StartedAt: begin,
				FinishedAt: begin.Add(time.Second), Restarts: 2}}
			conf, cleanup := testTaskRunnerConfig(t, alloc, task.Name)
			t.Cleanup(cleanup)
			conf.StateDB = cstate.NewMemDB(conf.Logger)
			tr, err := NewTaskRunner(conf)
			must.NoError(t, err)
			d := &leftoverDriver{startDriver: &startDriver{DriverPlugin: tr.driver},
				stop: func(context.Context, *drivers.TaskStart, time.Duration, string) (bool, error) {
					return tc.found, tc.err
				}}
			tr.driver, tr.leftoverBackoff = d, time.Millisecond

			tr.LoseState(tc.again)
			found, err := tr.StopLost()
			must.Eq(t, tc.found, found)
			must.Eq(t, tc.fails, err != nil)
			must.Eq(t, tc.stops, len(d.stopped()) > 0)
			tr.EndLost(err, "", true)

			local, saved, err := conf.StateDB.GetTaskRunnerState(alloc.ID, task.Name)
			must.NoError(t, err)
			must.False(t, local.StateLost)
			must.Eq(t, tc.fails, local.EndUnknown)
			must.Eq(t, 2, saved.Restarts)
			if tc.again {
				must.Eq(t, structs.TaskStatePending, saved.State)
				must.True(t, saved.FinishedAt.IsZero())
			} else {
				must.Eq(t, structs.TaskStateDead, saved.State)
				must.Eq(t, begin.Add(time.Second).UnixNano(), saved.FinishedAt.UnixNano())
			}
		})
	}
}
