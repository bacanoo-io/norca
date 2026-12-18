// Copyright (c) HashiCorp, Inc.
// Modifications Copyright (c) 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

//go:build !windows

package util

import (
	"runtime"

	cstructs "github.com/bacanoo-io/norca/norca/client/structs"
	"github.com/bacanoo-io/norca/norca/helper/stats"
	docker "github.com/fsouza/go-dockerclient"
)

var (
	DockerMeasuredCPUStats = []string{"Throttled Periods", "Throttled Time", "Percent"}

	// cgroup-v2 only exposes a subset of memory stats
	DockerCgroupV1MeasuredMemStats = []string{"RSS", "Cache", "Swap", "Usage", "Max Usage"}
	// (on cgroup-v2, RSS and Cache are its anon and file memory)
	DockerCgroupV2MeasuredMemStats = []string{"RSS", "Cache", "Usage"}
)

func DockerStatsToTaskResourceUsage(s *docker.Stats) *cstructs.TaskResourceUsage {
	ms := &cstructs.MemoryStats{
		RSS:        s.MemoryStats.Stats.Rss,
		Cache:      s.MemoryStats.Stats.Cache,
		Swap:       s.MemoryStats.Stats.Swap,
		MappedFile: s.MemoryStats.Stats.MappedFile,
		Usage:      s.MemoryStats.Usage,
		MaxUsage:   s.MemoryStats.MaxUsage,
		Measured:   DockerCgroupV1MeasuredMemStats,
	}

	// use a simple heuristic to check if cgroup-v2 is used.
	// go-dockerclient doesn't distinguish between 0 and not-present value
	if s.MemoryStats.Stats.Rss == 0 && s.MemoryStats.MaxUsage == 0 && s.MemoryStats.Usage != 0 {
		// cgroups v2 has no rss and cache in memory.stat: they are the anon
		// and file memory, each split into its active and inactive lists
		st := s.MemoryStats.Stats
		ms.RSS = st.ActiveAnon + st.InactiveAnon
		ms.Cache = st.ActiveFile + st.InactiveFile
		ms.Measured = DockerCgroupV2MeasuredMemStats
	}

	cs := &cstructs.CpuStats{
		ThrottledPeriods: s.CPUStats.ThrottlingData.ThrottledPeriods,
		ThrottledTime:    s.CPUStats.ThrottlingData.ThrottledTime,
		Measured:         DockerMeasuredCPUStats,
	}

	// The CPU percentages are rates between this sample and the previous
	// one; without a previous sample, or for a container that no longer runs
	// (its counters are zero), there is no rate, and the sample reports none.
	if !cpuStatsAdvanced(s) {
		cs.Measured = dockerMeasuredCPUStatsNoRate
		return &cstructs.TaskResourceUsage{
			ResourceUsage: &cstructs.ResourceUsage{
				MemoryStats: ms,
				CpuStats:    cs,
			},
			Timestamp: s.Read.UTC().UnixNano(),
		}
	}

	// Calculate percentage
	cs.Percent = CalculateCPUPercent(
		s.CPUStats.CPUUsage.TotalUsage, s.PreCPUStats.CPUUsage.TotalUsage,
		s.CPUStats.SystemCPUUsage, s.PreCPUStats.SystemCPUUsage, runtime.NumCPU())
	cs.SystemMode = CalculateCPUPercent(
		s.CPUStats.CPUUsage.UsageInKernelmode, s.PreCPUStats.CPUUsage.UsageInKernelmode,
		s.CPUStats.CPUUsage.TotalUsage, s.PreCPUStats.CPUUsage.TotalUsage, runtime.NumCPU())
	cs.UserMode = CalculateCPUPercent(
		s.CPUStats.CPUUsage.UsageInUsermode, s.PreCPUStats.CPUUsage.UsageInUsermode,
		s.CPUStats.CPUUsage.TotalUsage, s.PreCPUStats.CPUUsage.TotalUsage, runtime.NumCPU())
	cs.TotalTicks = (cs.Percent / 100) * float64(stats.CpuTotalTicks()) / float64(runtime.NumCPU())

	return &cstructs.TaskResourceUsage{
		ResourceUsage: &cstructs.ResourceUsage{
			MemoryStats: ms,
			CpuStats:    cs,
		},
		Timestamp: s.Read.UTC().UnixNano(),
	}
}

// dockerMeasuredCPUStatsNoRate are the CPU stats of a sample without a rate.
var dockerMeasuredCPUStatsNoRate = []string{"Throttled Periods", "Throttled Time"}

// cpuStatsAdvanced reports whether the sample has a previous one and its CPU
// counters advanced since then, so that rates can be computed from them.
func cpuStatsAdvanced(s *docker.Stats) bool {
	cur, pre := s.CPUStats, s.PreCPUStats
	return pre.SystemCPUUsage != 0 &&
		cur.SystemCPUUsage > pre.SystemCPUUsage &&
		cur.CPUUsage.TotalUsage >= pre.CPUUsage.TotalUsage
}
