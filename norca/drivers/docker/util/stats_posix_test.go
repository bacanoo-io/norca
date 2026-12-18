// Copyright (c) 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

//go:build !windows

package util

import (
	"testing"

	"github.com/bacanoo-io/norca/norca/ci"
	docker "github.com/fsouza/go-dockerclient"
	"github.com/shoenig/test/must"
)

// TestDockerStatsToTaskResourceUsage_MemoryCgroupV2 checks that a sample of
// cgroups v2 reports the anon and file memory as RSS and Cache.
func TestDockerStatsToTaskResourceUsage_MemoryCgroupV2(t *testing.T) {
	ci.Parallel(t)

	s := &docker.Stats{}
	s.MemoryStats.Usage = 300 << 20
	s.MemoryStats.Stats.ActiveAnon = 100 << 20
	s.MemoryStats.Stats.InactiveAnon = 20 << 20
	s.MemoryStats.Stats.ActiveFile = 50 << 20
	s.MemoryStats.Stats.InactiveFile = 30 << 20

	ms := DockerStatsToTaskResourceUsage(s).ResourceUsage.MemoryStats
	must.Eq(t, uint64(120<<20), ms.RSS)
	must.Eq(t, uint64(80<<20), ms.Cache)
	must.Eq(t, []string{"RSS", "Cache", "Usage"}, ms.Measured)
}
