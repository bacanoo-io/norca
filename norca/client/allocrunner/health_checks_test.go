// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package allocrunner

import (
	"net/http"
	"sync/atomic"
	"testing"
	"time"

	"github.com/shoenig/test/must"

	"github.com/bacanoo-io/norca/norca/ci"
	"github.com/bacanoo-io/norca/norca/client/allocrunner/interfaces"
	"github.com/bacanoo-io/norca/norca/client/serviceregistration/checks/checkstore"
	regMock "github.com/bacanoo-io/norca/norca/client/serviceregistration/mock"
	cstate "github.com/bacanoo-io/norca/norca/client/state"
	cstructs "github.com/bacanoo-io/norca/norca/client/structs"
	"github.com/bacanoo-io/norca/norca/helper/pointer"
	"github.com/bacanoo-io/norca/norca/helper/testlog"
	"github.com/bacanoo-io/norca/norca/helper/uuid"
	"github.com/bacanoo-io/norca/norca/norca/mock"
	"github.com/bacanoo-io/norca/norca/norca/structs"
)

// deployedAlloc returns an allocation of a deployment with a task that runs until it is killed.
func deployedAlloc(minHealthyTime time.Duration, healthCheck string) *structs.Allocation {
	alloc := mock.Alloc()
	alloc.DeploymentID = uuid.Generate()
	tg := alloc.Job.TaskGroups[0]
	tg.Update = structs.DefaultUpdateStrategy.Copy()
	tg.Update.HealthCheck, tg.Update.MinHealthyTime = healthCheck, minHealthyTime
	tg.Update.HealthyDeadline = time.Minute
	tg.Services, tg.Tasks[0].Services = nil, nil
	tg.Tasks[0].Driver, tg.Tasks[0].Config = "mock_driver", map[string]any{"run_for": "1h"}
	return alloc
}

// The servers stop an allocation before its health is decided, and one of its tasks takes
// longer to end than the other. It gets no health, as this says nothing about the deployment.
func TestAllocRunner_StoppedAllocHasNoHealth(t *testing.T) {
	ci.Parallel(t)
	alloc := deployedAlloc(time.Minute, structs.UpdateStrategyHealthCheck_TaskStates)
	tg := alloc.Job.TaskGroups[0]
	slow := tg.Tasks[0].Copy()
	slow.Name, slow.KillTimeout = "slow", 5*time.Second
	slow.Config = map[string]any{"run_for": "1h", "kill_after": "500ms"}
	tg.Tasks = append(tg.Tasks, slow)
	alloc.AllocatedResources.Tasks["slow"] = alloc.AllocatedResources.Tasks["web"].Copy()

	conf, cleanup := testAllocRunnerConfig(t, alloc)
	defer cleanup()
	ar, err := NewAllocRunner(conf)
	must.NoError(t, err)
	go ar.Run()
	defer destroy(ar)
	// A task that did not start yet ends at once
	waitForCheck(t, "both tasks run", func() bool {
		states := ar.AllocState().TaskStates
		return len(states) == 2 && states["web"].State == structs.TaskStateRunning && states["slow"].State == structs.TaskStateRunning
	})

	stop := ar.Alloc().Copy()
	stop.DesiredStatus = structs.AllocDesiredStatusStop
	stop.AllocModifyIndex++
	ar.Update(stop)
	waitForEnd(t, ar.(*allocRunner))
	must.Eq(t, stop.DesiredStatus, ar.(*allocRunner).clientAlloc(nil).DesiredStatus,
		must.Sprint("the tracker hears of the stop"))
	waitForCheck(t, "the end is reported", func() bool {
		return conf.StateUpdater.(*MockStateUpdater).Last().ClientTerminalStatus()
	})
	must.False(t, conf.StateUpdater.(*MockStateUpdater).Last().DeploymentStatus.HasHealth())
}

// A decision that comes when the allocation was told to stop, or has another deployment, is
// not kept.
func TestAllocHealthSetter_SetHealth(t *testing.T) {
	ci.Parallel(t)
	for name, change := range map[string]func(*structs.Allocation){
		"none":             nil,
		"stopped":          func(a *structs.Allocation) { a.DesiredStatus = structs.AllocDesiredStatusStop },
		"other deployment": func(a *structs.Allocation) { a.DeploymentID = uuid.Generate() },
	} {
		t.Run(name, func(t *testing.T) {
			alloc := deployedAlloc(time.Minute, structs.UpdateStrategyHealthCheck_TaskStates)
			ar, cleanup := TestAllocRunnerFromAlloc(t, alloc)
			defer cleanup()
			if change != nil {
				next := alloc.Copy()
				change(next)
				ar.setAlloc(next)
			}
			hs := &allocHealthSetter{ar}
			hs.SetHealth(true, alloc.DeploymentID, nil)
			must.Eq(t, change == nil, hs.HasHealth())
		})
	}
}

// An update was made before the servers knew that the task runs. The tracker goes by what the
// runner knows.
func TestHealthHook_Update_OldTaskStates(t *testing.T) {
	ci.Parallel(t)
	alloc := deployedAlloc(50*time.Millisecond, structs.UpdateStrategyHealthCheck_TaskStates)
	alloc.TaskStates = map[string]*structs.TaskState{"web": {State: structs.TaskStatePending}}
	logger := testlog.HCLogger(t)
	b := cstructs.NewAllocBroadcaster(logger)
	defer b.Close()
	hs := newMockHealthSetter()
	h := newAllocHealthWatcherHook(logger, alloc.Copy(), taskEnvBuilderFactory(alloc), hs, b.Listen(),
		regMock.NewServiceRegistrationHandler(logger), new(mock.CheckShim)).(*allocHealthWatcherHook)
	must.NoError(t, h.Prerun())
	defer func() { _ = h.Postrun() }()

	hs.taskStates = map[string]*structs.TaskState{"web": {State: structs.TaskStateRunning, StartedAt: time.Now()}}
	must.NoError(t, h.Update(&interfaces.RunnerUpdateRequest{Alloc: alloc.Copy()}))
	select {
	case result := <-hs.healthCh:
		must.True(t, result.healthy)
	case <-time.After(20 * time.Second):
		t.Fatal("no decision")
	}
}

// At the deadline the event of the task names the check that does not pass.
func TestHealthHook_Deadline_FailingCheck(t *testing.T) {
	ci.Parallel(t)
	alloc := deployedAlloc(time.Millisecond, structs.UpdateStrategyHealthCheck_Checks)
	tg := alloc.Job.TaskGroups[0]
	tg.Update.HealthyDeadline = 100 * time.Millisecond
	tg.Services = []*structs.Service{serviceWithCheck("api", "127.0.0.1", "80")}
	alloc.TaskStates = map[string]*structs.TaskState{"web": {State: structs.TaskStateRunning, StartedAt: time.Now().Add(-time.Hour)}}
	logger := testlog.HCLogger(t)
	b := cstructs.NewAllocBroadcaster(logger)
	defer b.Close()
	hs := newMockHealthSetter()
	h := newAllocHealthWatcherHook(logger, alloc.Copy(), taskEnvBuilderFactory(alloc), hs, b.Listen(),
		regMock.NewServiceRegistrationHandler(logger), makeCheckStore(logger)).(*allocHealthWatcherHook)
	must.NoError(t, h.Prerun())
	defer func() { _ = h.Postrun() }()
	result := <-hs.healthCh
	must.False(t, result.healthy)
	must.MapContainsKey(t, result.taskEvents, "web")
	must.Eq(t, `Checks not passing by healthy_deadline of 100ms: check "alive" of service "api" has no result yet`, result.taskEvents["web"].Message)
}

// checkedAlloc is an allocation of a deployment without a min_healthy_time, with a group
// service whose name is interpolated and whose check is answered by handler.
func checkedAlloc(t *testing.T, handler http.HandlerFunc) *structs.Allocation {
	addr, port := startCheckServer(t, handler)
	alloc := deployedAlloc(0, structs.UpdateStrategyHealthCheck_Checks)
	service := serviceWithCheck("api-${NORCA_ALLOC_INDEX}-${NORCA_GROUP_NAME}", addr, port)
	alloc.Job.TaskGroups[0].Services = []*structs.Service{service}
	return alloc
}

// The checks that the tracker waits for are those that the checks hook runs. When the task
// starts again, its check has to pass again.
func TestAllocRunner_ChecksOfTheProcess(t *testing.T) {
	ci.Parallel(t)
	var down atomic.Bool
	alloc := checkedAlloc(t, func(w http.ResponseWriter, _ *http.Request) {
		if down.Load() {
			w.WriteHeader(http.StatusInternalServerError)
		}
	})
	task := alloc.Job.TaskGroups[0].Tasks[0]
	task.RestartPolicy = &structs.RestartPolicy{Attempts: 10, Interval: time.Hour, Delay: 10 * time.Millisecond, Mode: structs.RestartPolicyModeFail}
	conf, cleanup := testAllocRunnerConfig(t, alloc)
	defer cleanup()
	db := cstate.NewMemDB(conf.Logger)
	conf.StateDB, conf.CheckStore = db, checkstore.NewStore(conf.Logger, db)
	ar, err := NewAllocRunner(conf)
	must.NoError(t, err)
	go ar.Run()
	defer destroy(ar)

	status := func() structs.CheckStatus {
		for _, result := range conf.CheckStore.List(alloc.ID) {
			return result.Status
		}
		return ""
	}
	waitForCheck(t, "the allocation is healthy", func() bool { return ar.AllocState().DeploymentStatus.IsHealthy() })
	must.Eq(t, structs.CheckSuccess, status())

	down.Store(true)
	starts := ar.AllocState().TaskStates["web"].StartedAt
	must.NoError(t, ar.RestartTask("web", structs.NewTaskEvent(structs.TaskRestartSignal)))
	waitForCheck(t, "the task runs again", func() bool {
		state := ar.AllocState().TaskStates["web"]
		return state.State == structs.TaskStateRunning && state.StartedAt.After(starts)
	})
	must.NotEq(t, structs.CheckSuccess, status())
}

// After a restart of the machine no process of the allocation is left, and no result counts,
// also before its tasks start. After one of the client alone all goes on.
func TestAllocRunner_Restore_CheckResults(t *testing.T) {
	ci.Parallel(t)
	for name, reboot := range map[string]bool{"client": false, "machine": true} {
		t.Run(name, func(t *testing.T) {
			alloc := checkedAlloc(t, func(http.ResponseWriter, *http.Request) {})
			alloc.Job.TaskGroups[0].Services[0].Checks[0].Interval = 20 * time.Millisecond
			conf, cleanup := testAllocRunnerConfig(t, alloc)
			defer cleanup()
			db := cstate.NewMemDB(conf.Logger)
			conf.StateDB, conf.CheckStore = db, checkstore.NewStore(conf.Logger, db)
			ar, err := NewAllocRunner(conf)
			must.NoError(t, err)
			go ar.Run()
			defer destroy(ar)
			status := func(store checkstore.Shim) structs.CheckStatus {
				for _, result := range store.List(alloc.ID) {
					return result.Status
				}
				return ""
			}
			WaitForClientState(t, ar, structs.AllocClientStatusRunning)
			waitForCheck(t, "the check passes", func() bool { return status(conf.CheckStore) == structs.CheckSuccess })
			ar.Shutdown()
			<-ar.ShutdownCh()

			if reboot {
				ls, _, err := db.GetTaskRunnerState(alloc.ID, "web")
				must.NoError(t, err)
				ls = ls.Copy()
				ls.TaskHandle.DriverState = []byte{0xc1} // the driver cannot find its process
				must.NoError(t, db.PutTaskRunnerLocalState(alloc.ID, "web", ls))
			}
			next := *conf
			next.CheckStore = checkstore.NewStore(conf.Logger, db)
			must.Eq(t, structs.CheckSuccess, status(next.CheckStore))
			restored, err := NewAllocRunner(&next)
			must.NoError(t, err)
			must.NoError(t, restored.Restore())
			expected := structs.CheckSuccess
			if reboot {
				expected = structs.CheckPending
			}
			must.Eq(t, expected, status(next.CheckStore))
			if !reboot {
				go restored.Run()
				defer destroy(restored)
				WaitForClientState(t, restored, structs.AllocClientStatusRunning)
				must.Eq(t, structs.CheckSuccess, status(next.CheckStore), must.Sprint("the process goes on, and so do its results"))
			}
		})
	}
}

// The stored health is of the deployment before: the allocation is watched for the new one.
func TestAllocRunner_Restore_HealthOfOtherDeployment(t *testing.T) {
	ci.Parallel(t)
	alloc := deployedAlloc(time.Minute, structs.UpdateStrategyHealthCheck_TaskStates)
	conf, cleanup := testAllocRunnerConfig(t, alloc)
	defer cleanup()
	conf.StateDB = cstate.NewMemDB(conf.Logger)
	for deployment, healthy := range map[string]bool{alloc.DeploymentID: true, "before": false} {
		must.NoError(t, conf.StateDB.PutDeploymentStatus(alloc.ID, deployment, &structs.AllocDeploymentStatus{Healthy: pointer.Of(true)}))
		ar, err := NewAllocRunner(conf)
		must.NoError(t, err)
		must.NoError(t, ar.Restore())
		must.Eq(t, healthy, ar.AllocState().DeploymentStatus.IsHealthy())
	}
}
