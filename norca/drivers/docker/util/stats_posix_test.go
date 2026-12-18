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

func cpuSample(total, system, preTotal, preSystem uint64) *docker.Stats {
	s := &docker.Stats{}
	s.CPUStats.CPUUsage.TotalUsage = total
	s.CPUStats.SystemCPUUsage = system
	s.PreCPUStats.CPUUsage.TotalUsage = preTotal
	s.PreCPUStats.SystemCPUUsage = preSystem
	return s
}

func TestDockerStatsToTaskResourceUsage_CPUPercent(t *testing.T) {
	ci.Parallel(t)

	cases := []struct {
		name     string
		sample   *docker.Stats
		measured bool
	}{
		{name: "running", sample: cpuSample(2_000, 20_000, 1_000, 10_000), measured: true},
		{name: "first sample", sample: cpuSample(2_000, 20_000, 0, 0)},
		{name: "stopped container", sample: cpuSample(0, 0, 5_000_000, 90_000_000)},
		{name: "counters went back", sample: cpuSample(1_000, 20_000, 2_000, 10_000)},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			cs := DockerStatsToTaskResourceUsage(tc.sample).ResourceUsage.CpuStats
			must.Eq(t, tc.measured, contains(cs.Measured, "Percent"))
			must.LessEq(t, 100*float64(16*1024), cs.Percent, must.Sprint("a percent per CPU, not an underflow"))
			if !tc.measured {
				must.Zero(t, cs.Percent)
				must.Zero(t, cs.TotalTicks)
			}
		})
	}
}

func contains(list []string, s string) bool {
	for _, v := range list {
		if v == s {
			return true
		}
	}
	return false
}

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
