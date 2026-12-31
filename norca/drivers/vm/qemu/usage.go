// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package qemu

import (
	"context"
	"errors"
	"fmt"
	"os"
	"strconv"
	"strings"
	"time"

	golibvirt "github.com/digitalocean/go-libvirt"

	"github.com/bacanoo-io/norca/norca/drivers/vm/virt"
)

// The numbers of the statistics of the balloon in the protocol of libvirt.
const (
	statUnused    = 4
	statAvailable = 5
	statUsable    = 8
	statCount     = 13
)

// Usage reads the control group of the VM. Only the values of the guest need
// libvirt and QEMU, and without them they are 0.
func (h *Hypervisor) Usage(ctx context.Context, id virt.VMID) (*virt.Usage, error) {
	pid, err := h.running(ctx, id)
	if err != nil {
		return nil, named("measuring", id, err)
	}
	u, err := h.sys.groupUsage(pid)
	if err != nil {
		return nil, named("measuring", id, err)
	}
	var stats []golibvirt.DomainMemoryStat
	err = h.pool.guest(ctx, id, func(l *golibvirt.Libvirt) error {
		dom, err := l.DomainLookupByName(string(id))
		if err != nil {
			return err
		}
		stats, err = l.DomainMemoryStats(dom, statCount, 0)
		return err
	})
	if ctx.Err() != nil {
		return nil, named("measuring", id, ctx.Err())
	}
	if err == nil {
		u.GuestUsedBytes, u.GuestTotalBytes = guestMemory(stats)
	}
	return u, nil
}

// guestMemory returns 0 for both if the driver of the balloon in the guest does
// not run yet.
func guestMemory(stats []golibvirt.DomainMemoryStat) (used, total uint64) {
	kib := map[int32]uint64{}
	for _, s := range stats {
		kib[s.Tag] = s.Val
	}
	free, ok := kib[statUsable]
	if !ok {
		free, ok = kib[statUnused] // an old guest
	}
	if total = kib[statAvailable]; !ok || total < free {
		return 0, 0
	}
	return (total - free) << 10, total << 10
}

func (s system) groupUsage(pid int) (*virt.Usage, error) {
	group, err := s.group(pid)
	if err != nil {
		return nil, err
	}
	memory, err1 := os.ReadFile(group + "/memory.current")
	cpu, err2 := os.ReadFile(group + "/cpu.stat")
	if err := errors.Join(err1, err2); err != nil {
		return nil, err
	}
	u := &virt.Usage{}
	if u.HostBytes, err = strconv.ParseUint(strings.TrimSpace(string(memory)), 10, 64); err != nil {
		return nil, err
	}
	for line := range strings.Lines(string(cpu)) {
		if text, ok := strings.CutPrefix(line, "usage_usec "); ok {
			n, err := strconv.ParseInt(strings.TrimSpace(text), 10, 64)
			u.CPUTime = time.Duration(n) * time.Microsecond
			return u, err
		}
	}
	return nil, errors.New("the control group does not say how much CPU time the VM used")
}

// SetCPUs changes the running VM and its definition.
func (h *Hypervisor) SetCPUs(ctx context.Context, id virt.VMID, cpu virt.CPU) error {
	if err := checkCPU(cpu, len(cpu.Dedicated)); err != nil {
		return err
	}
	find := h.finder(id)
	refused := make(chan error, 1)
	err := h.pool.guest(ctx, id, func(l *golibvirt.Libvirt) error {
		dom, err := find(l)
		if err != nil {
			return err
		}
		a, err := describe(l, dom)
		if err != nil {
			return err
		}
		_, _, _, vcpus, _, err := l.DomainGetInfo(dom)
		if err != nil {
			return err
		}
		if err := checkCPU(cpu, int(vcpus)); err != nil {
			refused <- err
			return nil
		}
		online, _, size, err := l.NodeGetCPUMap(1, 1, 0)
		if err != nil {
			return err
		}
		shared, err := coreMap(cpu.Shared, online, int(size))
		if err != nil {
			refused <- err
			return nil
		}
		flags := golibvirt.DomainAffectConfig
		if !a.off() {
			flags |= golibvirt.DomainAffectLive
		}
		weight := golibvirt.TypedParam{Field: "cpu_shares", Value: *golibvirt.NewTypedParamValueUllong(shares(cpu.Weight))}
		if err := l.DomainSetSchedulerParametersFlags(dom, []golibvirt.TypedParam{weight}, uint32(flags)); err != nil {
			return err
		}
		if err := l.DomainPinEmulator(dom, shared, flags); err != nil {
			return err
		}
		for i := range int(vcpus) {
			cores := shared
			if len(cpu.Dedicated) > 0 {
				if cores, err = coreMap(cpu.Dedicated[i:i+1], online, int(size)); err != nil {
					refused <- err
					return nil
				}
			}
			if err := l.DomainPinVcpuFlags(dom, uint32(i), cores, uint32(flags)); err != nil {
				return err
			}
		}
		return nil
	})
	return named("changing the cores of", id, orRefused(err, refused))
}

// coreMap has one bit for each core. No cores mean all that the host has.
func coreMap(cores []int, online []byte, size int) ([]byte, error) {
	if len(cores) == 0 {
		return online, nil
	}
	bits := make([]byte, (size+7)/8)
	for _, core := range cores {
		if core >= size {
			return nil, fmt.Errorf("the host has no core %d", core)
		}
		bits[core/8] |= 1 << (core % 8)
	}
	return bits, nil
}
