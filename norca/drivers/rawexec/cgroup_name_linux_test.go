// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package rawexec

import (
	"strings"
	"testing"
	"time"

	"github.com/bacanoo-io/norca/norca/client/lib/cgutil"
	ctestutil "github.com/bacanoo-io/norca/norca/client/testutil"
	"github.com/bacanoo-io/norca/norca/helper/uuid"
	"github.com/bacanoo-io/norca/norca/plugins/drivers"
	dtestutil "github.com/bacanoo-io/norca/norca/plugins/drivers/testutils"
	"github.com/shoenig/test/must"
)

// TestRawExecDriver_CgroupOfTaskName checks that a task runs in the cgroup that the
// client makes for it, whatever its name is.
func TestRawExecDriver_CgroupOfTaskName(t *testing.T) {
	ctestutil.ExecCompatible(t)
	ctestutil.CgroupsCompatibleV2(t)

	for _, name := range []string{"api", "API", "STORE"} {
		t.Run(name, func(t *testing.T) {
			harness := dtestutil.NewDriverHarness(t, newEnabledRawExecDriver(t))
			defer harness.Kill()
			task := &drivers.TaskConfig{AllocID: uuid.Generate(), ID: uuid.Generate(), Name: name, Env: defaultEnv()}
			defer harness.MkAllocDir(task, false)()
			must.NoError(t, task.EncodeConcreteDriverConfig(&TaskConfig{Command: "/bin/sleep", Args: []string{"600"}}))
			_, _, err := harness.StartTask(task)
			must.NoError(t, err)
			defer harness.DestroyTask(task.ID, true)

			res, err := harness.ExecTask(task.ID, []string{"/bin/cat", "/proc/self/cgroup"}, 10*time.Second)
			must.NoError(t, err)
			must.StrHasSuffix(t, "/"+cgutil.CgroupScope(task.AllocID, name), strings.TrimSpace(string(res.Stdout)))
		})
	}
}
