// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package taskrunner

import (
	"context"
	"errors"
	"testing"

	"github.com/shoenig/test/must"

	"github.com/bacanoo-io/norca/norca/ci"
	"github.com/bacanoo-io/norca/norca/client/pluginmanager/drivermanager"
	"github.com/bacanoo-io/norca/norca/norca/structs"
	"github.com/bacanoo-io/norca/norca/plugins/drivers"
)

// readyDriver has the tasks of the mock driver. It answers with the ID that it was asked for.
type readyDriver struct {
	drivers.DriverPlugin
	asked *[]string
}

func (d readyDriver) TaskReady(taskID string) (bool, error) {
	*d.asked = append(*d.asked, taskID)
	return true, errors.New(taskID)
}

type readyDriverManager struct {
	drivermanager.Manager
	driver readyDriver
}

func (m readyDriverManager) Dispense(name string) (drivers.DriverPlugin, error) {
	plugin, err := m.Manager.Dispense("mock_driver")
	if name != "vm" {
		return plugin, err
	}
	m.driver.DriverPlugin = plugin
	return m.driver, err
}

// The driver is asked about the process that runs now, and not at all while none does.
func TestTaskRunner_Readiness(t *testing.T) {
	ci.Parallel(t)
	alloc := imageAlloc(1)
	conf, cleanup := testTaskRunnerConfig(t, alloc, alloc.Job.TaskGroups[0].Tasks[0].Name)
	defer cleanup()
	var asked []string
	conf.DriverManager = readyDriverManager{conf.DriverManager, readyDriver{asked: &asked}}
	tr, err := NewTaskRunner(conf)
	must.NoError(t, err)
	ready := tr.Readiness()
	must.NotNil(t, ready)

	yes, err := ready()
	must.NoError(t, err)
	must.False(t, yes)
	must.SliceEmpty(t, asked)

	go tr.Run()
	waitForTask(t, tr, "the start", isRunning)
	first := tr.getDriverHandle().ID()
	yes, err = ready()
	must.EqError(t, err, first)
	must.True(t, yes)

	must.NoError(t, tr.Restart(context.Background(), structs.NewTaskEvent(structs.TaskRestartSignal), false))
	waitForTask(t, tr, "the second start", func(ts *structs.TaskState) bool { return isRunning(ts) && ts.Restarts == 1 })
	second := tr.getDriverHandle().ID()
	must.NotEq(t, first, second)
	_, err = ready()
	must.EqError(t, err, second)

	must.NoError(t, tr.Kill(context.Background(), structs.NewTaskEvent("cleanup")))
	<-tr.WaitCh()
	yes, err = ready()
	must.NoError(t, err)
	must.False(t, yes)
	must.Eq(t, []string{first, second}, asked)
}

// An update of the job asks for the readiness while the task runner may take a new driver,
// because the plugin of the old one has died.
func TestTaskRunner_Readiness_NewDriver(t *testing.T) {
	ci.Parallel(t)
	alloc := imageAlloc(1)
	conf, cleanup := testTaskRunnerConfig(t, alloc, alloc.Job.TaskGroups[0].Tasks[0].Name)
	defer cleanup()
	conf.DriverManager = readyDriverManager{conf.DriverManager, readyDriver{asked: new([]string)}}
	tr, err := NewTaskRunner(conf)
	must.NoError(t, err)

	done := make(chan error)
	go func() { done <- tr.initDriver() }()
	must.NotNil(t, tr.Readiness()) // a data race if this reads what initDriver writes
	must.NoError(t, <-done)
	tr.driver = nil
	must.NotNil(t, tr.Readiness())
}

// A task of any other driver has nothing to say.
func TestTaskRunner_Readiness_OtherDriver(t *testing.T) {
	ci.Parallel(t)
	alloc := imageAlloc(1)
	alloc.Job.TaskGroups[0].Tasks[0].Driver = "mock_driver"
	conf, cleanup := testTaskRunnerConfig(t, alloc, alloc.Job.TaskGroups[0].Tasks[0].Name)
	defer cleanup()
	tr, err := NewTaskRunner(conf)
	must.NoError(t, err)
	must.Nil(t, tr.Readiness())
}
