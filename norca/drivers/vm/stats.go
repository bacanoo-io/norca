// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package vm

import (
	"context"
	"fmt"
	"time"

	cstructs "github.com/bacanoo-io/norca/norca/client/structs"
	"github.com/bacanoo-io/norca/norca/drivers/vm/virt"
	"github.com/bacanoo-io/norca/norca/helper/stats"
)

// TaskStats sends what a VM uses, in each interval. The CPU time is that of the whole VM on
// the host. RSS is the memory of the host that it has, and Usage what the guest says that it
// uses, or the same as RSS if it does not say it.
func (d *Driver) TaskStats(ctx context.Context, id string, interval time.Duration) (<-chan *cstructs.TaskResourceUsage, error) {
	t, err := d.taskOf(id)
	if err != nil {
		return nil, err
	}
	limited, cancel := context.WithTimeout(ctx, d.times.call)
	defer cancel()
	host, _, err := d.awaitOpen(limited, d.hostOpen)
	if err != nil {
		return nil, err
	}
	meter, ok := host.Hypervisor.(virt.Meter)
	if !ok {
		return nil, cstructs.DriverStatsNotImplemented
	}
	if interval <= 0 {
		return nil, fmt.Errorf("%s is no interval", interval)
	}
	all := make(chan *cstructs.TaskResourceUsage)
	go func() {
		defer close(all)
		cpu := stats.NewCpuStats()
		tick := time.NewTicker(interval)
		defer tick.Stop()
		for {
			if usage := d.usage(ctx, meter, t, cpu); usage != nil {
				select {
				case all <- usage:
				case <-t.done:
					return
				case <-ctx.Done():
					return
				case <-d.ctx.Done():
					return
				}
			}
			select {
			case <-tick.C:
			case <-t.done:
				return
			case <-ctx.Done():
				return
			case <-d.ctx.Done():
				return
			}
		}
	}()
	return all, nil
}

// usage returns nil if the host does not say it now.
func (d *Driver) usage(ctx context.Context, meter virt.Meter, t *task, cpu *stats.CpuStats) *cstructs.TaskResourceUsage {
	ctx, cancel := context.WithTimeout(ctx, d.times.call)
	defer cancel()
	now, err := meter.Usage(ctx, t.vm.VMID)
	if err != nil {
		d.log.Debug("no statistics of a VM", "vm", t.vm.VMID, "error", err)
		return nil
	}
	percent := cpu.Percent(float64(now.CPUTime.Nanoseconds()))
	used := now.GuestUsedBytes
	if used == 0 {
		used = now.HostBytes
	}
	return &cstructs.TaskResourceUsage{
		Timestamp: time.Now().UTC().UnixNano(),
		ResourceUsage: &cstructs.ResourceUsage{
			CpuStats: &cstructs.CpuStats{
				Percent: percent, TotalTicks: cpu.TicksConsumed(percent), Measured: []string{"Percent", "Total Ticks"},
			},
			MemoryStats: &cstructs.MemoryStats{
				RSS: now.HostBytes, Usage: used, Measured: []string{"RSS", "Usage"},
			},
		},
	}
}
