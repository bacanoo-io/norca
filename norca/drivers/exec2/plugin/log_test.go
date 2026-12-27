// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

//go:build linux

package plugin

import (
	"testing"

	"github.com/bacanoo-io/norca/norca/ci"
	"github.com/bacanoo-io/norca/norca/client/lib/cpustats"
	"github.com/bacanoo-io/norca/norca/drivers/exec2/pkg/resources"
	"github.com/bacanoo-io/norca/norca/helper/uuid"
	"github.com/bacanoo-io/norca/norca/plugins/drivers"
	dtestutil "github.com/bacanoo-io/norca/norca/plugins/drivers/testutils"
	"github.com/shoenig/test/must"
)

// The arguments of a task may have secrets in them.
func TestStartTask_ArgsNotLogged(t *testing.T) {
	ci.Parallel(t)
	logger, log := dtestutil.NewLog()
	p := New(logger).(*Plugin)
	resources.SetSpecs(cpustats.Compute{TotalCompute: 4 * 2_000, NumCores: 4}) // as in the other tests
	id := uuid.Generate()
	task := &drivers.TaskConfig{User: "norca:80000", AllocID: id, ID: id, Name: "web", AllocDir: t.TempDir(), Resources: basicResources(id, "web")}
	task.Resources.LinuxResources.CpusetCgroupPath = "/none" // so that nothing starts
	must.NoError(t, task.EncodeConcreteDriverConfig(&TaskConfig{Command: "true", Args: []string{"password-of-the-task"}}))
	_, _, err := p.StartTask(task)
	must.ErrorContains(t, err, "failed to start task")
	log.NotContains(t, task, "password-of-the-task")
}
