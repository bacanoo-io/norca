// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

//go:build !windows

package rawexec

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/bacanoo-io/norca/norca/ci"
	"github.com/bacanoo-io/norca/norca/helper/uuid"
	"github.com/bacanoo-io/norca/norca/plugins/drivers"
	dtestutil "github.com/bacanoo-io/norca/norca/plugins/drivers/testutils"
	"github.com/shoenig/test/must"
)

// The arguments of a task may have secrets in them: they are neither in a log nor in the error of
// a start, which is an event of the task.
func TestRawExecDriver_ArgsNotLogged(t *testing.T) {
	ci.Parallel(t)
	const secret = "password-of-the-task"
	for _, command := range []string{"/bin/true", "local/broken"} {
		t.Run(command, func(t *testing.T) {
			logger, log := dtestutil.NewLog()
			ctx, cancel := context.WithCancel(context.Background())
			t.Cleanup(cancel)
			d := NewRawExecDriver(ctx, logger).(*Driver)
			d.config.Enabled = true
			d.config.NoCgroups = true
			h := dtestutil.NewDriverHarness(t, d)
			t.Cleanup(h.Kill)
			task := &drivers.TaskConfig{AllocID: uuid.Generate(), ID: uuid.Generate(), Name: "web"}
			must.NoError(t, task.EncodeConcreteDriverConfig(&TaskConfig{Command: command, Args: []string{"--password", secret}}))
			t.Cleanup(h.MkAllocDir(task, false))
			broken := filepath.Join(task.TaskDir().Dir, "local", "broken")
			must.NoError(t, os.MkdirAll(filepath.Dir(broken), 0o755))
			must.NoError(t, os.WriteFile(broken, []byte("\x7fELF"), 0o755))

			_, _, err := h.StartTask(task)
			if command == "/bin/true" {
				must.NoError(t, err)
				t.Cleanup(func() { _ = h.DestroyTask(task.ID, true) })
			} else {
				must.ErrorContains(t, err, "failed to start command")
				must.StrNotContains(t, err.Error(), secret)
			}
			log.NotContains(t, task, secret)
		})
	}
}
