// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package taskrunner

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"syscall"
	"testing"
	"time"

	"github.com/bacanoo-io/norca/norca/ci"
	cstate "github.com/bacanoo-io/norca/norca/client/state"
	"github.com/bacanoo-io/norca/norca/helper/testlog"
	"github.com/bacanoo-io/norca/norca/helper/users/dynamic"
	"github.com/bacanoo-io/norca/norca/norca/mock"
	"github.com/bacanoo-io/norca/norca/norca/structs"
	"github.com/bacanoo-io/norca/norca/plugins/drivers"
	"github.com/shoenig/test/must"
)

// anonymousTask returns the configuration of a task without a user.
func anonymousTask(t *testing.T, db cstate.StateDB) *Config {
	t.Helper()
	alloc := mock.BatchAlloc()
	task := alloc.Job.TaskGroups[0].Tasks[0]
	task.Driver, task.User = "mock_driver", ""
	task.Config = map[string]any{"run_for": "60s"}
	task.Identity = &structs.WorkloadIdentity{File: true}
	alloc.SignedIdentities = map[string]string{task.Name: "token"}
	conf, cleanup := testTaskRunnerConfig(t, alloc, task.Name)
	t.Cleanup(cleanup)
	conf.StateDB = db
	return conf
}

// newIDs returns the dynamic users as a client has them after its start.
func newIDs(t *testing.T, db cstate.StateDB) *dynamic.IDs {
	t.Helper()
	ids := dynamic.NewIDs(dynamic.PoolConfig{Min: 80_000, Max: 80_000}, db, "boot", testlog.HCLogger(t))
	records, err := db.GetDynamicUsers()
	must.NoError(t, err)
	ids.Load(records)
	return ids
}

// anonymousRunner returns the restored runner of the task, with a driver that runs it as a
// dynamic user.
func anonymousRunner(t *testing.T, conf *Config, ids *dynamic.IDs) *TaskRunner {
	t.Helper()
	conf.ClientConfig.DynamicIDs = ids
	tr, err := NewTaskRunner(conf)
	must.NoError(t, err)
	caps := *tr.driverCapabilities
	caps.DynamicWorkloadUsers = true
	tr.driverCapabilities = &caps
	tr.initHooks()
	must.NoError(t, tr.Restore())
	return tr
}

// What the client writes for a task belongs to the user of the task from its first start on,
// and is closed to the others.
func TestTaskRunner_DynamicUser_Files(t *testing.T) {
	ci.Parallel(t)
	db := cstate.NewMemDB(testlog.HCLogger(t))
	conf := anonymousTask(t, db)
	ids := newIDs(t, db)
	must.NoError(t, ids.Assign(conf.Alloc.ID, conf.Task.Name))
	tr := anonymousRunner(t, conf, ids)
	check := func(tr *TaskRunner) {
		t.Helper()
		must.NoError(t, tr.prestart())
		must.Eq(t, "norca:80000", tr.taskUser())
		for _, name := range []string{wiTokenFile, "api.sock"} {
			fi, err := os.Stat(filepath.Join(conf.TaskDir.SecretsDir, name))
			must.NoError(t, err)
			must.Eq(t, os.FileMode(0o600), fi.Mode().Perm(), must.Sprint(name))
			must.Eq(t, 80_000, fi.Sys().(*syscall.Stat_t).Uid, must.Sprint(name))
		}
	}
	check(tr) // the first start
	check(tr) // a restart of the task

	must.NoError(t, tr.stop())
	must.Eq(t, "norca:80000", tr.taskUser(), must.Sprint("its files are still there"))
}

// While a process of the task may be left nobody else gets its ID, also when its directory is
// gone, and after a restart of the client. The end of the task alone does not say that.
func TestTaskRunner_DynamicUser_ProcessesLeft(t *testing.T) {
	ci.Parallel(t)
	unstoppable := func(tr *TaskRunner) {
		tr.localState.PendingStart = &drivers.TaskStart{}
		tr.driver = unstoppableDriver{tr.driver}
		tr.leftoverBackoff = time.Millisecond
	}
	for name, tc := range map[string]struct {
		end  func(tr *TaskRunner)
		free bool
	}{
		"kill failed": {end: func(tr *TaskRunner) { tr.setKillErr(errors.New("no")) }},
		"kill worked": {end: func(tr *TaskRunner) { tr.setKillErr(nil) }, free: true},
		"leftover of a start is not stopped": {end: func(tr *TaskRunner) {
			unstoppable(tr)
			must.True(t, tr.stopLeftover())
		}},
		"leftover of a start of an ended task": {end: func(tr *TaskRunner) {
			unstoppable(tr)
			tr.state.State = structs.TaskStateDead
			must.True(t, tr.stopLeftover())
		}},
		"lost state":                 {end: func(tr *TaskRunner) { tr.EndLost(errors.New("no"), "", false) }},
		"lost state of another task": {end: func(tr *TaskRunner) { tr.EndLost(errors.New("no"), "db", false) }, free: true},
	} {
		t.Run(name, func(t *testing.T) {
			ci.Parallel(t)
			db := cstate.NewMemDB(testlog.HCLogger(t))
			conf := anonymousTask(t, db)
			ids := newIDs(t, db)
			must.NoError(t, ids.Assign(conf.Alloc.ID, conf.Task.Name))
			tr := anonymousRunner(t, conf, ids)
			tc.end(tr)
			must.NoError(t, tr.stop())

			for range 2 { // before and after a restart of the client
				must.Eq(t, tc.free, ids.Take(conf.Alloc.ID, "successor") == nil)
				must.NoError(t, ids.Release("successor"))
				must.NoError(t, ids.Release(conf.Alloc.ID))
				must.Eq(t, tc.free, ids.Assign("other", "web") == nil)
				must.NoError(t, ids.Release("other"))
				ids = newIDs(t, db)
			}
		})
	}
}

// unstoppableDriver cannot stop what is left of a start.
type unstoppableDriver struct{ drivers.DriverPlugin }

func (unstoppableDriver) StopLeftover(context.Context, *drivers.TaskStart, time.Duration, string) (bool, error) {
	return true, errors.New("no")
}
