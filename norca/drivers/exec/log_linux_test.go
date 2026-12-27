// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package exec

import (
	"testing"

	ctestutils "github.com/bacanoo-io/norca/norca/client/testutil"
	dtestutil "github.com/bacanoo-io/norca/norca/plugins/drivers/testutils"
	"github.com/shoenig/test/must"
)

// The arguments of a task may have secrets in them.
func TestExecDriver_ArgsNotLogged(t *testing.T) {
	ctestutils.RequireCgroupsWritable(t)
	task := newTask(t, nil)
	logger, log := dtestutil.NewLog()
	d := NewExecDriver(t.Context(), logger).(*Driver)
	d.config = Config{DefaultModePID: "private", DefaultModeIPC: "private", AllowCaps: []string{"all"}}
	task.harness = dtestutil.NewDriverHarness(t, d)
	must.NoError(t, task.start(t, &TaskConfig{}, "echo password-of-the-task"))
	log.NotContains(t, task.TaskConfig, "password-of-the-task")
}
