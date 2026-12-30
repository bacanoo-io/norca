// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package taskrunner

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"

	"github.com/bacanoo-io/norca/norca/ci"
	"github.com/bacanoo-io/norca/norca/client/allocrunner/interfaces"
	"github.com/bacanoo-io/norca/norca/client/pluginmanager/drivermanager"
	cstate "github.com/bacanoo-io/norca/norca/client/state"
	"github.com/bacanoo-io/norca/norca/norca/mock"
	"github.com/bacanoo-io/norca/norca/norca/structs"
	"github.com/bacanoo-io/norca/norca/plugins/drivers"
	"github.com/shoenig/test/must"
)

// Each start asks, and attaching to a task that runs does not.
func TestNetworkPolicyHook_Prestart(t *testing.T) {
	ci.Parallel(t)

	asked, running, answer := 0, false, error(nil)
	h := &networkPolicyHook{
		enforced: func() error { asked++; return answer },
		running:  func() bool { return running },
	}
	prestart := func() error {
		var resp interfaces.TaskPrestartResponse
		err := h.Prestart(t.Context(), &interfaces.TaskPrestartRequest{}, &resp)
		must.False(t, resp.Done)
		return err
	}
	must.NoError(t, prestart())
	answer = errors.New("no nftables")
	err := prestart()
	must.ErrorContains(t, err, "no nftables")
	must.True(t, structs.IsRecoverable(err))
	must.Eq(t, 2, asked)
	running = true
	must.NoError(t, prestart())
	must.Eq(t, 2, asked)
}

// A task that is killed, or whose client ends, does not start any more. So the rules are not
// written for it, and that they cannot be written is no failure of the task.
func TestNetworkPolicyHook_PrestartOfEndedTask(t *testing.T) {
	ci.Parallel(t)
	ctx, cancel := context.WithCancel(t.Context())
	asked := 0
	h := &networkPolicyHook{
		enforced: func() error {
			asked++
			cancel() // the kill comes while the rules are written
			return errors.New("no nftables")
		},
		running: func() bool { return false },
	}
	for range 2 {
		must.NoError(t, h.Prestart(ctx, &interfaces.TaskPrestartRequest{}, &interfaces.TaskPrestartResponse{}))
	}
	must.Eq(t, 1, asked)
}

// startCounter counts the starts of the tasks of a driver "vm" that loads images.
type startCounter struct {
	drivermanager.Manager
	starts *atomic.Int32
}

func (m startCounter) Dispense(name string) (drivers.DriverPlugin, error) {
	plugin, err := m.Manager.Dispense(name)
	d, ok := plugin.(imageDriver)
	if !ok {
		return plugin, err
	}
	d.DriverPlugin = countedDriver{d.DriverPlugin, m.starts}
	return d, err
}

type countedDriver struct {
	drivers.DriverPlugin
	starts *atomic.Int32
}

func (d countedDriver) StartTask(c *drivers.TaskConfig) (*drivers.TaskHandle, *drivers.DriverNetwork, error) {
	d.starts.Add(1)
	return d.DriverPlugin.StartTask(c)
}

// When a kill or the end of the client comes during the load of the image or while the rules
// are written, the hook lets the task runner go on without the rules. It must never get to
// the driver then, and the task has not failed, also if it may not start a second time.
func TestNetworkPolicyHook_EndedTaskNeverStarts(t *testing.T) {
	ci.Parallel(t)
	ends := map[string]func(tr *TaskRunner){
		"kill":     func(tr *TaskRunner) { tr.killCtxCancel() },
		"shutdown": func(tr *TaskRunner) { tr.shutdownCtxCancel() },
	}
	for end, stop := range ends {
		for _, during := range []string{"load", "rules"} {
			for _, rules := range []error{nil, errors.New("no nftables")} {
				if during == "rules" && rules != nil {
					continue // the kill can be the later one of the two, and then it is a failure
				}
				t.Run(end+" during the "+during+", "+map[bool]string{true: "rules hold", false: "no rules"}[rules == nil], func(t *testing.T) {
					alloc := imageAlloc(0)
					conf, cleanup := testTaskRunnerConfig(t, alloc, alloc.Job.TaskGroups[0].Tasks[0].Name)
					defer cleanup()
					db := cstate.NewMemDB(conf.Logger)
					conf.StateDB = db
					var tr *TaskRunner
					var starts, written atomic.Int32
					conf.DriverManager = startCounter{imageDriverManager{conf.DriverManager, func(ctx context.Context, _ *drivers.ImageRequest) error {
						if during == "load" {
							stop(tr)
							<-ctx.Done()
						}
						return nil // the image was there just in time
					}}, &starts}
					conf.NetworkPolicies = func() error {
						written.Add(1)
						stop(tr)
						return rules
					}
					var err error
					tr, err = NewTaskRunner(conf)
					must.NoError(t, err)
					tr.Run()
					if end == "shutdown" {
						defer func() { must.NoError(t, tr.stop()) }() // logmon goes on for the next client
					}

					must.Zero(t, starts.Load())
					must.Eq(t, during == "rules", written.Load() == 1)
					_, state, err := db.GetTaskRunnerState(alloc.ID, conf.Task.Name)
					must.NoError(t, err)
					must.False(t, state.Failed)
					want := map[string]string{"kill": structs.TaskStateDead, "shutdown": structs.TaskStatePending}[end]
					must.Eq(t, want, tr.TaskState().State)
					must.Eq(t, want, state.State)
					for _, not := range []string{structs.TaskHookFailed, structs.TaskNotRestarting, structs.TaskRestarting, structs.TaskStarted} {
						must.SliceNotContains(t, eventTypes(state), not)
					}
				})
			}
		}
	}
}

// The question comes after the work of all other hooks, which can take long.
func TestNetworkPolicyHook_IsLast(t *testing.T) {
	ci.Parallel(t)

	for _, driver := range []string{"mock_driver", "vm"} {
		alloc := mock.Alloc()
		task := alloc.Job.TaskGroups[0].Tasks[0]
		task.Driver = driver
		conf, cleanup := testTaskRunnerConfig(t, alloc, task.Name)
		defer cleanup()
		conf.DriverManager = imageDriverManager{Manager: conf.DriverManager}
		last := func() string {
			tr, err := NewTaskRunner(conf)
			must.NoError(t, err)
			return tr.runnerHooks[len(tr.runnerHooks)-1].Name()
		}
		must.NotEq(t, "network_policy", last()) // a task without the hook
		conf.NetworkPolicies = func() error { return nil }
		must.Eq(t, "network_policy", last(), must.Sprint(driver))
	}
}
