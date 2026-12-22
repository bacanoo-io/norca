// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package structs

import (
	"fmt"
	"math"
)

// The largest values a job may ask for. Job.Validate refuses a larger one, and
// the numbers of an allocation are read as if they were no larger (see
// AllocatedTaskResources.bounded), so also a value that was stored without the
// validation is added up as one within the limits.
//
// They lie far above any machine, and are low enough that no sum of them
// leaves the range of an int64 (2^63):
//
//   - CPU and memory are added up per allocation, per node and, for a quota,
//     over all allocations of a region. One task adds at most 2^32, so it
//     takes 2^31 tasks, two thousand million that are not terminal at the
//     same time, to reach 2^63. Every server holds all of them in memory.
//   - Disk is added up per node only: 2^40 for an allocation leaves room for
//     2^23 allocations, eight million, on one node.
//   - Converted to bytes (times 2^20) the largest memory is 2^52 and the
//     largest disk 2^60. Only single values are converted, never a sum over a
//     region.
//   - The cores of a task times the MHz of a core are at most 2^16 * 2^32.
//   - A task times the largest count is 2^32 * 2^24 = 2^56. The demand of a
//     job adds that up over any number of tasks and groups before anything is
//     placed, so JobQuotaDemand stops at a largest value of its own.
const (
	// MaxTaskCPU is the largest cpu of a task in MHz: about a million cores
	// of 4 GHz.
	MaxTaskCPU int64 = 1 << 32

	// MaxTaskCores is the largest number of reserved cores of a task. The
	// cores of a node are numbered with 16 bits.
	MaxTaskCores int64 = math.MaxUint16

	// MaxTaskMemoryMB is the largest memory and memory_max of a task: 4 PiB.
	MaxTaskMemoryMB int64 = 1 << 32

	// MaxGroupDiskMB is the largest ephemeral_disk size of a task group:
	// 1 EiB. It is higher than the memory because the allocation directory
	// can be on a network file system.
	MaxGroupDiskMB int64 = 1 << 40

	// MaxDeviceCount is the largest count of a device block.
	MaxDeviceCount uint64 = 1 << 20

	// MaxNetworkMBits is the largest bandwidth of a network block. The
	// scheduler adds it up per network device of a node.
	MaxNetworkMBits int64 = 1 << 32

	// MaxTaskGroupCount is the largest count of a task group, also for the
	// bounds of its scaling policy, a scale request and the canaries.
	MaxTaskGroupCount int64 = 1 << 24
)

// maxNodeResource is the largest amount a node counts with, of any resource.
// It is not a limit of a job because a node can report the size of a network
// file system. Two of them, the total and the reserved value, can be
// subtracted and added.
const maxNodeResource int64 = 1 << 62

// maxQuotaDemand is where the demand of a job stops to grow: above every sum
// of stored allocations, and low enough to be added to one. A demand is
// compared with a limit and never stored or subtracted.
const maxQuotaDemand int64 = math.MaxInt64 / 2

// boundResource returns the value within 0 and the limit.
func boundResource(value, limit int64) int64 {
	return min(max(value, 0), limit)
}

// boundMBits returns the bandwidth within the range that can be added up.
func boundMBits(mbits int) int {
	return int(boundResource(int64(mbits), MaxNetworkMBits))
}

// bounded returns the resources with CPU, memory and bandwidth within the
// limits of a job. It is where the numbers of an allocation are read to be
// added up. They are bounded there, one by one, and not in the sum: a sum
// that stops at a limit cannot be undone by a subtraction, and the usage of a
// quota is kept by both.
//
// The value in the state is shared and is not changed: a copy is returned if
// there is something to bound.
func (a *AllocatedTaskResources) bounded() *AllocatedTaskResources {
	if a == nil {
		return nil
	}
	cpu := boundResource(a.Cpu.CpuShares, MaxTaskCPU)
	memory := boundResource(a.Memory.MemoryMB, MaxTaskMemoryMB)
	memoryMax := boundResource(a.Memory.MemoryMaxMB, MaxTaskMemoryMB)
	networks := boundNetworks(a.Networks)
	if cpu == a.Cpu.CpuShares && memory == a.Memory.MemoryMB && memoryMax == a.Memory.MemoryMaxMB &&
		networks == nil {
		return a
	}

	b := *a
	b.Cpu.CpuShares = cpu
	b.Memory.MemoryMB, b.Memory.MemoryMaxMB = memory, memoryMax
	if networks != nil {
		b.Networks = networks
	}
	return &b
}

// boundNetworks returns the networks with a bandwidth within the limit, or
// nil if there is nothing to bound.
func boundNetworks(networks Networks) Networks {
	var out Networks
	for i, n := range networks {
		if n == nil || n.MBits == boundMBits(n.MBits) {
			continue
		}
		if out == nil {
			out = append(out, networks...)
		}
		out[i] = n.Copy()
		out[i].MBits = boundMBits(n.MBits)
	}
	return out
}

// bounded returns the resources of an allocation in the form before 0.9 with
// every number within the limits of a job, as
// AllocatedTaskResources.bounded.
func (r *Resources) bounded() *Resources {
	if r == nil {
		return nil
	}
	b := *r
	b.CPU = int(boundResource(int64(r.CPU), MaxTaskCPU))
	b.MemoryMB = int(boundResource(int64(r.MemoryMB), MaxTaskMemoryMB))
	b.MemoryMaxMB = int(boundResource(int64(r.MemoryMaxMB), MaxTaskMemoryMB))
	b.DiskMB = int(boundResource(int64(r.DiskMB), MaxGroupDiskMB))
	if networks := boundNetworks(r.Networks); networks != nil {
		b.Networks = networks
	}
	return &b
}

// validateLimits returns an error for each value above the limits of a task.
func (r *Resources) validateLimits() []error {
	var errs []error
	check := func(name string, value int, limit int64, unit string) {
		if int64(value) > limit {
			errs = append(errs, fmt.Errorf("maximum %s value is %d%s; got %d", name, limit, unit, value))
		}
	}
	check("cpu", r.CPU, MaxTaskCPU, " MHz")
	check("cores", r.Cores, MaxTaskCores, "")
	check("memory", r.MemoryMB, MaxTaskMemoryMB, " MB")
	check("memory_max", r.MemoryMaxMB, MaxTaskMemoryMB, " MB")
	return errs
}

// validateMBits returns an error if the bandwidth of the network is out of
// range.
func (n *NetworkResource) validateMBits() error {
	if n.MBits < 0 {
		return fmt.Errorf("mbits of a network can't be negative; got %d", n.MBits)
	}
	if int64(n.MBits) > MaxNetworkMBits {
		return fmt.Errorf("maximum mbits of a network is %d; got %d", MaxNetworkMBits, n.MBits)
	}
	return nil
}
