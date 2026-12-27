// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package docker

import (
	"context"
	"testing"

	"github.com/shoenig/test/must"

	"github.com/bacanoo-io/norca/norca/ci"
	"github.com/bacanoo-io/norca/norca/plugins/drivers"
	dtestutil "github.com/bacanoo-io/norca/norca/plugins/drivers/testutils"
)

// The arguments, the environment and the labels of a task can have values of secrets.
func TestDriver_LogHasNoSecrets(t *testing.T) {
	ci.Parallel(t)
	logger, log := dtestutil.NewLog()
	d := NewDockerDriver(context.Background(), logger).(*Driver)
	d.config = &DriverConfig{}
	const secret = "s3cr3t"
	task := &drivers.TaskConfig{Name: "web", AllocID: "a", AllocDir: t.TempDir(), Resources: basicResources,
		Env: map[string]string{"TOKEN": secret}}
	for _, tc := range []*TaskConfig{
		{Command: "server", Args: []string{"-token", secret}},
		{Args: []string{"-token", secret}},
		{Entrypoint: []string{"server", "-token=" + secret}},
		{Labels: map[string]string{"auth": secret}},
	} {
		tc.CapDrop = []string{"all"}
		_, err := d.createContainerConfig(task, tc, "org/repo:1")
		must.NoError(t, err)
	}
	log.NotContains(t, task, secret)
}
