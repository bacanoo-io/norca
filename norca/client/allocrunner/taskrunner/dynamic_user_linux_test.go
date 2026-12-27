// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package taskrunner

import (
	"os"
	"path/filepath"
	"syscall"
	"testing"

	"github.com/bacanoo-io/norca/norca/ci"
	cstate "github.com/bacanoo-io/norca/norca/client/state"
	"github.com/bacanoo-io/norca/norca/helper/testlog"
	"github.com/bacanoo-io/norca/norca/helper/users/dynamic"
	"github.com/bacanoo-io/norca/norca/norca/mock"
	"github.com/bacanoo-io/norca/norca/norca/structs"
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
