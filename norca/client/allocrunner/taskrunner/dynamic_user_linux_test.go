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

	"github.com/bacanoo-io/norca/norca/ci"
	"github.com/bacanoo-io/norca/norca/client/allocrunner/taskrunner/state"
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

// anonymousRunner returns the restored runner of the task, with a driver that runs it as a
// dynamic user of the pool.
func anonymousRunner(t *testing.T, conf *Config, pool dynamic.Pool) *TaskRunner {
	t.Helper()
	conf.ClientConfig.DynamicUserPool = pool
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
	conf := anonymousTask(t, cstate.NewMemDB(testlog.HCLogger(t)))
	pool := dynamic.New(dynamic.PoolConfig{Min: 80_000, Max: 80_010})
	tr := anonymousRunner(t, conf, pool)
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
}

// A task that ended gives its ID back once. After restarts of the client it neither holds the
// ID nor frees it for a third task, while the second one runs with it.
func TestTaskRunner_DynamicUser_ClientRestarts(t *testing.T) {
	ci.Parallel(t)
	db := cstate.NewMemDB(testlog.HCLogger(t))
	newPool := func() dynamic.Pool { return dynamic.New(dynamic.PoolConfig{Min: 100, Max: 100}) }

	ended := anonymousTask(t, db)
	first := anonymousRunner(t, ended, newPool())
	go first.Run()
	testWaitForTaskToStart(t, first)
	must.Eq(t, "norca:100", first.taskUser())
	must.NoError(t, first.Kill(context.Background(), structs.NewTaskEvent(structs.TaskKilling)))
	<-first.WaitCh()

	// The client restarts, and the ID goes to the next task
	pool := newPool()
	first = anonymousRunner(t, ended, pool)
	first.Run()
	running := anonymousTask(t, db)
	second := anonymousRunner(t, running, pool)
	must.NoError(t, second.prestart())
	must.Eq(t, "norca:100", second.taskUser())

	// The client restarts again
	pool = newPool()
	first = anonymousRunner(t, ended, pool)
	second = anonymousRunner(t, running, pool)
	must.Eq(t, "", first.taskUser())
	must.Eq(t, "norca:100", second.taskUser())
	first.Run()
	third := anonymousRunner(t, anonymousTask(t, db), pool)
	must.ErrorContains(t, third.prestart(), dynamic.ErrPoolExhausted.Error())
	must.NoError(t, second.stop())
	must.NoError(t, third.prestart())
	must.NoError(t, third.stop())
}

// The files of an ended task stay until its allocation is collected. After a start of the client
// the next task does not get the ID that they belong to, while there is another one.
func TestTaskRunner_DynamicUser_EndedTask(t *testing.T) {
	ci.Parallel(t)
	db := cstate.NewMemDB(testlog.HCLogger(t))
	newPool := func() dynamic.Pool { return dynamic.New(dynamic.PoolConfig{Min: 100, Max: 101}) }

	conf := anonymousTask(t, db)
	ended := anonymousRunner(t, conf, newPool())
	must.NoError(t, ended.prestart())
	must.Eq(t, "norca:100", ended.taskUser())
	must.NoError(t, ended.stop())

	for range 2 { // the second start knows it too
		pool := newPool()
		must.Eq(t, "", anonymousRunner(t, conf, pool).taskUser())
		id, err := pool.Acquire(other)
		must.NoError(t, err)
		must.Eq(t, dynamic.UGID(101), id)
		id, err = pool.Acquire(other)
		must.NoError(t, err, must.Sprint("no ID is reserved for good"))
		must.Eq(t, dynamic.UGID(100), id)
	}
}

// While processes of the task may be left, or while the release is not saved, nobody else gets
// the ID, also not after a restart of the client.
func TestTaskRunner_DynamicUser_Kept(t *testing.T) {
	ci.Parallel(t)
	for name, tc := range map[string]struct {
		keep func(tr *TaskRunner)
		err  bool
	}{
		"kill failed":           {keep: func(tr *TaskRunner) { tr.setKillErr(errors.New("no")) }},
		"leftover not stopped":  {keep: func(tr *TaskRunner) { tr.localState.PendingStart = &drivers.TaskStart{} }},
		"lost state":            {keep: func(tr *TaskRunner) { tr.EndLost(errors.New("no"), "", false) }},
		"release is not saved":  {keep: func(tr *TaskRunner) { tr.stateDB = noLocalState{tr.stateDB} }, err: true},
		"nothing speaks for it": {keep: func(tr *TaskRunner) {}},
	} {
		t.Run(name, func(t *testing.T) {
			ci.Parallel(t)
			db := cstate.NewMemDB(testlog.HCLogger(t))
			conf := anonymousTask(t, db)
			pool := dynamic.New(dynamic.PoolConfig{Min: 100, Max: 100})
			tr := anonymousRunner(t, conf, pool)
			must.NoError(t, tr.prestart())
			tc.keep(tr)
			must.Eq(t, tc.err, tr.stop() != nil)

			_, err := pool.Acquire(other)
			if name == "nothing speaks for it" {
				must.NoError(t, err)
				must.Eq(t, "", tr.taskUser())
				return
			}
			must.ErrorIs(t, err, dynamic.ErrPoolExhausted)
			next := anonymousRunner(t, conf, dynamic.New(dynamic.PoolConfig{Min: 100, Max: 100}))
			must.Eq(t, "norca:100", next.taskUser())
		})
	}
}

// noLocalState is a state store that cannot save.
type noLocalState struct{ cstate.StateDB }

func (noLocalState) PutTaskRunnerLocalState(string, string, *state.LocalState) error {
	return errors.New("disk full")
}
