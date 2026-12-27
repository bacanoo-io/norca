// Copyright (c) HashiCorp, Inc.
// SPDX-License-Identifier: MPL-2.0

package stats

import (
	"sync"
	"testing"

	"github.com/bacanoo-io/norca/norca/helper/testlog"
	"github.com/shirou/gopsutil/v3/cpu"
	"github.com/shoenig/test/must"
)

func TestHostCpuStatsCalculator_Nan(t *testing.T) {
	times := cpu.TimesStat{
		User:   0.0,
		Idle:   100.0,
		System: 0.0,
	}

	calculator := NewHostCpuStatsCalculator()
	calculator.Calculate(times)
	idle, user, system, total := calculator.Calculate(times)

	must.Eq(t, 100.0, idle, must.Sprint("unexpected idle stats"))
	must.Eq(t, 0.0, user, must.Sprint("unexpected user stats"))
	must.Eq(t, 0.0, system, must.Sprint("unexpected system stats"))
	must.Eq(t, 0.0, total, must.Sprint("unexpected total stats"))
}

func TestHostCpuStatsCalculator_DecreasedIOWait(t *testing.T) {
	times := cpu.TimesStat{
		CPU:    "cpu0",
		User:   20000,
		Nice:   100,
		System: 9000,
		Idle:   370000,
		Iowait: 700,
	}

	calculator := NewHostCpuStatsCalculator()
	calculator.Calculate(times)

	times = cpu.TimesStat{
		CPU:    "cpu0",
		User:   20000,
		Nice:   100,
		System: 9000,
		Idle:   380000,
		Iowait: 600,
	}

	_, _, _, total := calculator.Calculate(times)
	must.GreaterEq(t, 0.0, total, must.Sprint("total must never be negative"))
}

// Requests before the first collection make it once, whoever comes first (run with -race).
func TestHostStatsCollector_Stats_First(t *testing.T) {
	h := NewHostStatsCollector(testlog.HCLogger(t), t.TempDir(), nil)
	var wg sync.WaitGroup
	got := make([]*HostStats, 8)
	for i := range got {
		wg.Go(func() { got[i] = h.Stats() })
	}
	wg.Wait()
	for _, stats := range got {
		must.NotNil(t, stats)
		must.True(t, stats == got[0], must.Sprint("the statistics were collected more than once"))
	}
}

// The time of a guest is part of that of the user, and nothing works while a disk is
// waited for.
func TestHostCpuStatsCalculator_GuestAndIOWait(t *testing.T) {
	for _, tc := range []struct {
		name        string
		times       cpu.TimesStat
		idle, total float64
	}{
		{name: "guest", times: cpu.TimesStat{User: 50, Guest: 50, Idle: 50}, idle: 50, total: 50},
		{name: "niced guest", times: cpu.TimesStat{Nice: 50, GuestNice: 50, Idle: 50}, idle: 50, total: 50},
		{name: "wait for the disk", times: cpu.TimesStat{User: 25, Iowait: 50, Idle: 25}, idle: 75, total: 25},
	} {
		t.Run(tc.name, func(t *testing.T) {
			calculator := NewHostCpuStatsCalculator()
			calculator.Calculate(cpu.TimesStat{})
			idle, _, _, total := calculator.Calculate(tc.times)
			must.Eq(t, tc.idle, idle)
			must.Eq(t, tc.total, total)
		})
	}
}
