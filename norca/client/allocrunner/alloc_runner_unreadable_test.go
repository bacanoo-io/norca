// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package allocrunner

import (
	"errors"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/shoenig/test/must"
	"github.com/shoenig/test/wait"

	trstate "github.com/bacanoo-io/norca/norca/client/allocrunner/taskrunner/state"
	cstate "github.com/bacanoo-io/norca/norca/client/state"
	"github.com/bacanoo-io/norca/norca/norca/mock"
	"github.com/bacanoo-io/norca/norca/norca/structs"
)

var errUnreadable = errors.New("the entry does not decode")

// damagedDB is a state store of which one entry of an allocation does not read.
type damagedDB struct {
	cstate.StateDB
	task          string // whose state does not read
	networkStatus bool
}

func (d *damagedDB) GetTaskRunnerState(allocID, task string) (*trstate.LocalState, *structs.TaskState, error) {
	if task == d.task {
		return nil, nil, errUnreadable
	}
	return d.StateDB.GetTaskRunnerState(allocID, task)
}

func (d *damagedDB) GetNetworkStatus(allocID string) (*structs.AllocNetworkStatus, error) {
	if d.networkStatus {
		return nil, errUnreadable
	}
	return d.StateDB.GetNetworkStatus(allocID)
}

// gateGoroutines counts the goroutines of the lifecycle gates of all runners.
func gateGoroutines() int {
	buf := make([]byte, 8<<20)
	return strings.Count(string(buf[:runtime.Stack(buf, true)]), "tasklifecycle.(*Gate).run(")
}

// The state of an allocation with a running task does not read in full: the restore says so,
// attaches to nothing, writes nothing, and leaves no goroutine behind.
func TestAllocRunner_Restore_Unreadable(t *testing.T) {
	alloc := mock.Alloc()
	tg := alloc.Job.TaskGroups[0]
	tg.Tasks[0].Driver, tg.Tasks[0].Config = "mock_driver", map[string]any{"run_for": "1h"}
	other := tg.Tasks[0].Copy()
	other.Name, other.Services = "other", nil
	tg.Tasks = append(tg.Tasks, other)
	alloc.AllocatedResources.Tasks["other"] = alloc.AllocatedResources.Tasks[tg.Tasks[0].Name].Copy()

	conf, cleanup := testAllocRunnerConfig(t, alloc)
	defer cleanup()
	db := cstate.NewMemDB(conf.Logger)
	conf.StateDB = db
	first, err := NewAllocRunner(conf)
	must.NoError(t, err)
	go first.Run()
	must.Wait(t, wait.InitialSuccess(wait.BoolFunc(func() bool {
		for _, state := range first.AllocState().TaskStates {
			if state.State != structs.TaskStateRunning {
				return false
			}
		}
		return true
	}), wait.Timeout(20*time.Second), wait.Gap(20*time.Millisecond)))
	first.Shutdown()
	<-first.ShutdownCh()
	stored := func(task string) *trstate.LocalState {
		ls, _, err := db.GetTaskRunnerState(alloc.ID, task)
		must.NoError(t, err)
		return ls
	}
	must.NotNil(t, stored("other").TaskHandle)

	for name, damaged := range map[string]*damagedDB{
		"task":           {StateDB: db, task: "other"},
		"network status": {StateDB: db, networkStatus: true},
	} {
		t.Run(name, func(t *testing.T) {
			gates := gateGoroutines()
			next := *conf
			next.StateDB = damaged
			next.StateUpdater = &MockStateUpdater{}
			restored, err := NewAllocRunner(&next)
			must.NoError(t, err)
			must.ErrorIs(t, restored.Restore(), errUnreadable)
			for name, tr := range restored.(*allocRunner).tasks {
				must.False(t, tr.HasDriverHandle(), must.Sprint(name))
			}
			must.NotNil(t, stored("other").TaskHandle)
			must.NotNil(t, stored(tg.Tasks[0].Name).TaskHandle)
			must.Wait(t, wait.InitialSuccess(wait.BoolFunc(func() bool { return gateGoroutines() <= gates }),
				wait.Timeout(10*time.Second), wait.Gap(20*time.Millisecond)))
		})
	}
}

// A runner that cannot be made leaves no goroutine behind.
func TestNewAllocRunner_FailureLeavesNothing(t *testing.T) {
	alloc := mock.Alloc()
	alloc.Job.TaskGroups[0].Tasks[0].Driver = "no such driver"
	conf, cleanup := testAllocRunnerConfig(t, alloc)
	defer cleanup()
	gates := gateGoroutines()
	_, err := NewAllocRunner(conf)
	must.Error(t, err)
	must.Wait(t, wait.InitialSuccess(wait.BoolFunc(func() bool { return gateGoroutines() <= gates }),
		wait.Timeout(10*time.Second), wait.Gap(20*time.Millisecond)))
}
