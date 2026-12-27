// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

//go:build linux

package taskrunner

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/shoenig/test/must"

	"github.com/bacanoo-io/norca/norca/ci"
	"github.com/bacanoo-io/norca/norca/client/config"
	"github.com/bacanoo-io/norca/norca/client/lib/fifo"
	ctests "github.com/bacanoo-io/norca/norca/client/testutil"
	"github.com/bacanoo-io/norca/norca/helper/users/dynamic"
	"github.com/bacanoo-io/norca/norca/norca/structs"
)

// The files of a task whose state is lost belong to its dynamic user, so it has to get that one
// again, and no other task may.
func TestTaskRunner_LoseState_DynamicUser(t *testing.T) {
	ci.Parallel(t)
	ctests.RequireRoot(t)
	for _, tc := range []struct {
		name  string
		make  func(path string) error
		owner int
		user  string
	}{
		{"fifo of the task", func(path string) error { f, err := fifo.CreateAndRead(path); _ = f; return err }, 100, "norca:100"},
		{"owner outside of the range", func(path string) error { f, err := fifo.CreateAndRead(path); _ = f; return err }, 0, ""},
		{"not a fifo", func(path string) error { return os.WriteFile(path, nil, 0o600) }, 100, ""},
		{"no fifo", nil, 0, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ids := dynamic.PoolConfig{Min: 100, Max: 101}
			pool := dynamic.New(ids)
			tr := dynamicUserRunner(t, "", true, pool)
			tr.clientConfig = &config.Config{DynamicUserPool: pool, DynamicUsers: ids}
			tr.state = structs.NewTaskState()
			tr.logmonHookConfig = &logmonHookConfig{stdoutFifo: filepath.Join(t.TempDir(), "web.stdout.fifo")}
			if tc.make != nil {
				must.NoError(t, tc.make(tr.logmonHookConfig.stdoutFifo))
				must.NoError(t, os.Chown(tr.logmonHookConfig.stdoutFifo, tc.owner, tc.owner))
			}
			tr.LoseState(false)
			must.Eq(t, tc.user, tr.taskUser())

			next, err := pool.Acquire(other)
			must.NoError(t, err)
			must.Eq(t, tc.user != "", next == 101)
		})
	}
}
