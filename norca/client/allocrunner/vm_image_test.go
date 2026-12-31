// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package allocrunner

import (
	"context"
	"testing"
	"time"

	"github.com/bacanoo-io/norca/norca/ci"
	"github.com/bacanoo-io/norca/norca/client/config"
	"github.com/bacanoo-io/norca/norca/client/pluginmanager/drivermanager"
	"github.com/bacanoo-io/norca/norca/norca/mock"
	"github.com/bacanoo-io/norca/norca/norca/structs"
	"github.com/bacanoo-io/norca/norca/plugins/drivers"
	"github.com/shoenig/test/must"
	"github.com/shoenig/test/wait"
)

// slowImageManager has a driver "vm" whose image is never there.
type slowImageManager struct {
	drivermanager.Manager
	loading chan struct{}
}

func (m slowImageManager) Dispense(driver string) (drivers.DriverPlugin, error) {
	if driver != vmDriver {
		return m.Manager.Dispense(driver)
	}
	plugin, err := m.Manager.Dispense("mock_driver")
	return slowImageDriver{plugin, m.loading}, err
}

type slowImageDriver struct {
	drivers.DriverPlugin
	loading chan struct{}
}

func (d slowImageDriver) PrepareImage(ctx context.Context, _ *drivers.ImageRequest) error {
	close(d.loading)
	<-ctx.Done()
	return ctx.Err()
}

// imageServer gives each image, and does otherwise what the RPCer in it does.
type imageServer struct{ config.RPCer }

func (s imageServer) RPC(method string, args, reply any) error {
	if resp, ok := reply.(*structs.VMImageSourceResponse); ok {
		resp.Image = &structs.VMImageSource{URL: "https://example.com/x"}
		return nil
	}
	return s.RPCer.RPC(method, args, reply)
}

// While the image of a VM loads, the other tasks of the group start, and the allocation can
// be stopped.
func TestAllocRunner_ImageHoldsBackOnlyItsTask(t *testing.T) {
	ci.Parallel(t)

	alloc := mock.BatchAlloc()
	tg := alloc.Job.TaskGroups[0]
	web := tg.Tasks[0]
	web.Driver, web.Config = "mock_driver", map[string]any{"run_for": "10m"}
	web.RestartPolicy, web.Services = tg.RestartPolicy, nil
	vm := web.Copy()
	vm.Name, vm.Driver = "machine", vmDriver
	tg.Tasks = append(tg.Tasks, vm)
	alloc.AllocatedResources.Tasks[vm.Name] = alloc.AllocatedResources.Tasks[web.Name].Copy()

	conf, cleanup := testAllocRunnerConfig(t, alloc)
	defer cleanup()
	loading := make(chan struct{})
	conf.DriverManager = slowImageManager{conf.DriverManager, loading}
	conf.RPCClient = imageServer{conf.RPCClient}
	runner, err := NewAllocRunner(conf)
	must.NoError(t, err)
	ar := runner.(*allocRunner)
	go ar.Run()
	defer destroy(ar)

	<-loading
	must.Wait(t, wait.InitialSuccess(
		wait.BoolFunc(func() bool {
			return ar.tasks[web.Name].TaskState().State == structs.TaskStateRunning &&
				ar.AllocState().ClientStatus == structs.AllocClientStatusRunning
		}),
		wait.Timeout(20*time.Second), wait.Gap(5*time.Millisecond),
	))
	must.Eq(t, structs.TaskStatePending, ar.tasks[vm.Name].TaskState().State)

	stopped := alloc.Copy()
	stopped.DesiredStatus = structs.AllocDesiredStatusStop
	ar.Update(stopped)
	select {
	case <-ar.WaitCh():
	case <-time.After(20 * time.Second):
		t.Fatal("the allocation does not stop while the image loads")
	}
	state := ar.tasks[vm.Name].TaskState()
	must.Eq(t, structs.TaskStateDead, state.State)
	must.False(t, state.Failed)
	// The allocation collects the last states of its tasks after the end of its run
	must.Wait(t, wait.InitialSuccess(
		wait.BoolFunc(func() bool { return ar.AllocState().ClientStatus == structs.AllocClientStatusComplete }),
		wait.Timeout(20*time.Second), wait.Gap(5*time.Millisecond),
	))
}
