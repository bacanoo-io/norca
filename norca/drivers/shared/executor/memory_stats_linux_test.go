// Copyright (c) 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

//go:build linux

package executor

import (
	"testing"

	"github.com/bacanoo-io/norca/norca/ci"
	"github.com/opencontainers/cgroups"
	"github.com/shoenig/test/must"
)

func TestMemoryStatsOf(t *testing.T) {
	ci.Parallel(t)

	t.Run("cgroups v1", func(t *testing.T) {
		ms := memoryStatsOf(&cgroups.MemoryStats{
			Stats: map[string]uint64{"rss": 100, "cache": 50, "mapped_file": 10},
			Usage: cgroups.MemoryData{Usage: 200, MaxUsage: 250},
		}, false)
		must.Eq(t, uint64(100), ms.RSS)
		must.Eq(t, uint64(50), ms.Cache)
		must.Eq(t, uint64(250), ms.MaxUsage)
		must.Eq(t, ExecutorCgroupV1MeasuredMemStats, ms.Measured)
	})

	t.Run("cgroups v2", func(t *testing.T) {
		ms := memoryStatsOf(&cgroups.MemoryStats{
			Stats: map[string]uint64{"anon": 120, "file": 80, "file_mapped": 15},
			Usage: cgroups.MemoryData{Usage: 300},
		}, true)
		must.Eq(t, uint64(120), ms.RSS)
		must.Eq(t, uint64(80), ms.Cache)
		must.Eq(t, uint64(15), ms.MappedFile)
		must.Eq(t, uint64(300), ms.Usage)
		must.SliceContains(t, ms.Measured, "RSS")
	})
}
