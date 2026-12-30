// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package allocrunner

import (
	"errors"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/shoenig/test/must"
	"github.com/shoenig/test/wait"

	"github.com/bacanoo-io/norca/norca/ci"
	"github.com/bacanoo-io/norca/norca/client/allocrunner/interfaces"
	"github.com/bacanoo-io/norca/norca/client/pluginmanager/drivermanager"
	regMock "github.com/bacanoo-io/norca/norca/client/serviceregistration/mock"
	"github.com/bacanoo-io/norca/norca/client/state"
	cstructs "github.com/bacanoo-io/norca/norca/client/structs"
	"github.com/bacanoo-io/norca/norca/helper/testlog"
	"github.com/bacanoo-io/norca/norca/helper/uuid"
	"github.com/bacanoo-io/norca/norca/norca/mock"
	"github.com/bacanoo-io/norca/norca/norca/structs"
	"github.com/bacanoo-io/norca/norca/plugins/drivers"
)

// bootingManager has a driver "vm" whose tasks run at once and are ready when the test says so.
type bootingManager struct {
	drivermanager.Manager
	ready *atomic.Bool
	asked *atomic.Int32
}

func (m bootingManager) Dispense(driver string) (drivers.DriverPlugin, error) {
	plugin, err := m.Manager.Dispense("mock_driver")
	d := countingDriver{plugin, new(atomic.Int32)}
	if driver != vmDriver {
		return d, err
	}
	return bootingDriver{d, m.ready, m.asked}, err
}

type bootingDriver struct {
	countingDriver
	ready *atomic.Bool
	asked *atomic.Int32
}

func (d bootingDriver) TaskReady(taskID string) (bool, error) {
	d.asked.Add(1)
	if _, err := d.InspectTask(taskID); err != nil {
		return false, err
	}
	return d.ready.Load(), nil
}

// An allocation of a deployment with a VM, a prestart task and a sidecar gets healthy when the
// VM is ready. A client that restarts before that has stored no health and goes on to wait. One
// that restarts after it knows the health.
func TestAllocRunner_HealthWaitsForVM(t *testing.T) {
	ci.Parallel(t)

	alloc := mock.Alloc()
	alloc.DeploymentID = uuid.Generate()
	tg := alloc.Job.TaskGroups[0]
	tg.Services, tg.Networks = nil, nil
	tg.Update = &structs.UpdateStrategy{
		MaxParallel: 1, HealthCheck: structs.UpdateStrategyHealthCheck_TaskStates, HealthyDeadline: time.Hour, MinHealthyTime: time.Millisecond,
	}
	vm := tg.Tasks[0]
	vm.Name, vm.Driver, vm.Services, vm.Config = "machine", vmDriver, nil, map[string]any{"run_for": "10m"}
	resources := alloc.AllocatedResources.Tasks["web"]
	alloc.AllocatedResources.Tasks = map[string]*structs.AllocatedTaskResources{vm.Name: resources}
	for name, lifecycle := range map[string]*structs.TaskLifecycleConfig{
		"before": {Hook: structs.TaskLifecycleHookPrestart},
		"beside": {Hook: structs.TaskLifecycleHookPrestart, Sidecar: true},
	} {
		task := vm.Copy()
		task.Name, task.Driver, task.Lifecycle = name, "mock_driver", lifecycle
		if !lifecycle.Sidecar {
			task.Config = map[string]any{"run_for": "1ms"}
		}
		tg.Tasks = append(tg.Tasks, task)
		alloc.AllocatedResources.Tasks[name] = resources.Copy()
	}

	conf, cleanup := testAllocRunnerConfig(t, alloc)
	defer cleanup()
	conf.StateDB = state.NewMemDB(conf.Logger)
	var ready atomic.Bool
	var asked atomic.Int32
	conf.DriverManager = bootingManager{conf.DriverManager, &ready, &asked}
	create := func() *allocRunner {
		runner, err := NewAllocRunner(conf)
		must.NoError(t, err)
		return runner.(*allocRunner)
	}
	eventually := func(what string, f func() bool) {
		t.Helper()
		must.Wait(t, wait.InitialSuccess(wait.BoolFunc(f), wait.Timeout(20*time.Second), wait.Gap(5*time.Millisecond)), must.Sprint(what))
	}
	// waits checks that the VM was asked again, that everything runs, and that there is no health
	waits := func(ar *allocRunner) {
		t.Helper()
		before := asked.Load()
		eventually("the VM is asked", func() bool { return asked.Load() >= before+2 })
		must.Eq(t, structs.AllocClientStatusRunning, ar.AllocState().ClientStatus)
		must.False(t, ar.AllocState().DeploymentStatus.HasHealth())
		stored, err := conf.StateDB.GetDeploymentStatus(alloc.ID, alloc.DeploymentID)
		must.NoError(t, err)
		must.False(t, stored.HasHealth())
	}

	ar := create()
	defer func() { destroy(ar) }() // the last one
	go ar.Run()
	waits(ar)
	ar.Shutdown()
	<-ar.ShutdownCh()

	ar = create()
	must.NoError(t, ar.Restore())
	go ar.Run()
	waits(ar)
	ready.Store(true)
	eventually("the allocation is healthy", func() bool { return ar.AllocState().DeploymentStatus.IsHealthy() })
	updates := conf.StateUpdater.(*MockStateUpdater)
	eventually("the servers know it", func() bool { return updates.Last().DeploymentStatus.IsHealthy() })
	ar.Shutdown()
	<-ar.ShutdownCh()

	ready.Store(false)
	ar = create()
	must.NoError(t, ar.Restore())
	must.True(t, ar.AllocState().DeploymentStatus.IsHealthy())
	go ar.Run()
}

// readyHook returns the hook of an allocation whose task runs, and whose health its driver
// decides with ready.
func readyHook(t *testing.T, deploymentID string, ready func() (bool, error)) (*allocHealthWatcherHook, *mockHealthSetter, *structs.Allocation) {
	t.Helper()
	alloc := mock.Alloc()
	alloc.DeploymentID = deploymentID
	tg := alloc.Job.TaskGroups[0]
	tg.Update = &structs.UpdateStrategy{
		MaxParallel: 1, HealthCheck: structs.UpdateStrategyHealthCheck_TaskStates, HealthyDeadline: 5 * time.Minute, MinHealthyTime: 10 * time.Second,
	}
	tg.Migrate = &structs.MigrateStrategy{
		HealthCheck: structs.MigrateStrategyHealthStates, HealthyDeadline: 3 * time.Minute, MinHealthyTime: 20 * time.Second,
	}
	alloc.ClientStatus = structs.AllocClientStatusRunning
	alloc.TaskStates = map[string]*structs.TaskState{"web": {State: structs.TaskStateRunning, StartedAt: time.Now()}}
	hs := newMockHealthSetter()
	hs.readiness = map[string]func() (bool, error){"web": ready}
	logger := testlog.HCLogger(t)
	b := cstructs.NewAllocBroadcaster(logger)
	t.Cleanup(b.Close)
	h := newAllocHealthWatcherHook(logger, alloc.Copy(), taskEnvBuilderFactory(alloc), hs, b.Listen(),
		regMock.NewServiceRegistrationHandler(logger), new(mock.CheckShim))
	return h.(*allocHealthWatcherHook), hs, alloc
}

// The task is never ready: the allocation is unhealthy at the deadline. Only a deployment gets
// the event; a drain that waits for the allocation just goes on.
func TestHealthHook_NotReady(t *testing.T) {
	for name, tc := range map[string]struct {
		deploymentID string
		after        time.Duration
		message      string
	}{
		"deployment": {uuid.Generate(), 5 * time.Minute, "Task runs, but was not ready by healthy_deadline of 5m0s: the guest agent does not answer"},
		"migration":  {"", 3 * time.Minute, ""},
	} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				h, hs, _ := readyHook(t, tc.deploymentID, func() (bool, error) { return false, errors.New("the guest agent does not answer") })
				begin := time.Now()
				must.NoError(t, h.Prerun())
				health := <-hs.healthCh
				must.Eq(t, tc.after, time.Since(begin))
				must.False(t, health.healthy)
				if tc.message == "" {
					must.MapEmpty(t, health.taskEvents)
				} else {
					must.MapLen(t, 1, health.taskEvents)
					must.Eq(t, tc.message, health.taskEvents["web"].Message)
				}
				must.NoError(t, h.Postrun())
			})
		})
	}
}

// An allocation without a deployment, such as one that a drain waits for, is healthy only when
// its task is ready too.
func TestHealthHook_ReadyMigration(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		begin := time.Now()
		h, hs, _ := readyHook(t, "", func() (bool, error) { return time.Since(begin) >= time.Minute, nil })
		must.NoError(t, h.Prerun())
		health := <-hs.healthCh
		must.True(t, health.healthy)
		must.Eq(t, time.Minute+20*time.Second, time.Since(begin))
		must.NoError(t, h.Postrun())
	})
}

// A driver that never answers holds up neither an update of the job nor the end of the
// allocation, and after the update it is asked again.
func TestHealthHook_ReadyHangs(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		never := make(chan struct{})
		var asked atomic.Int32
		h, hs, alloc := readyHook(t, uuid.Generate(), func() (bool, error) {
			asked.Add(1)
			<-never
			return true, nil
		})
		must.NoError(t, h.Prerun())
		time.Sleep(time.Minute)
		must.Eq(t, 1, asked.Load())

		begin := time.Now()
		update := alloc.Copy()
		update.DeploymentID = uuid.Generate()
		must.NoError(t, h.Update(&interfaces.RunnerUpdateRequest{Alloc: update}))
		time.Sleep(time.Minute)
		must.Eq(t, 2, asked.Load())
		must.False(t, hs.HasHealth())
		must.NoError(t, h.Postrun())
		must.Eq(t, time.Minute, time.Since(begin))
		close(never)
		synctest.Wait()
		must.False(t, hs.HasHealth())
	})
}
