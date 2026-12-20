// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package config

import (
	"testing"

	"github.com/bacanoo-io/norca/norca/ci"
	"github.com/bacanoo-io/norca/norca/helper/pointer"
	agentconfig "github.com/bacanoo-io/norca/norca/norca/structs/config"
	"github.com/shoenig/test/must"
)

func TestAllocMigrateConfigFromAgent(t *testing.T) {
	ci.Parallel(t)

	got := AllocMigrateConfigFromAgent(nil)
	must.NotNil(t, got)
	must.Eq(t, AllocMigrateAuto, got.Mode)
	must.Eq(t, 4651, got.Port)

	got = AllocMigrateConfigFromAgent(&agentconfig.AllocMigrateConfig{})
	must.Eq(t, AllocMigrateAuto, got.Mode)
	must.Eq(t, DefaultAllocMigratePort, got.Port)

	got = AllocMigrateConfigFromAgent(&agentconfig.AllocMigrateConfig{
		Mode: pointer.Of("direct"), Port: pointer.Of(4700),
	})
	must.Eq(t, AllocMigrateDirect, got.Mode)
	must.Eq(t, 4700, got.Port)
}
