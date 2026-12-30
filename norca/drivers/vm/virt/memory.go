// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package virt

import "fmt"

// Sizes in bytes.
const (
	MiB int64 = 1 << 20
	GiB int64 = 1 << 30
)

// What a VM needs on the host beside the memory of its guest: a fixed part, a
// part that grows with the guest, and one for the tables of each qcow2 disk,
// which grows with the disk up to a limit.
const (
	overheadFixed    = 96 * MiB
	overheadPerGiB   = 4 * MiB
	overheadDiskStep = 8 * GiB // each started step of a disk needs 1 MiB
	overheadDiskMax  = 32 * MiB

	// leastGuest is the smallest guest that a job can have.
	leastGuest = 128 * MiB
)

// OverheadBytes returns what a VM needs on the host beside the memory of its
// guest. It takes the virtual sizes of the qcow2 disks.
func OverheadBytes(guest int64, qcow2Disks ...int64) int64 {
	return overheadFixed + started(guest, GiB)*overheadPerGiB + disksOverhead(qcow2Disks)
}

// GuestBytes returns the largest guest that fits with its overhead into the
// memory that the job reserves, in whole MiB. It returns an error if that is
// less than 128 MiB.
func GuestBytes(reserved int64, qcow2Disks ...int64) (int64, error) {
	least := leastGuest + OverheadBytes(leastGuest, qcow2Disks...)
	if reserved < least {
		return 0, fmt.Errorf("a VM with these disks needs at least %d MiB of memory, and the job reserves %d MiB",
			least/MiB, reserved/MiB)
	}

	// Each GiB of the guest takes its own part of the overhead along. The last
	// one is not full and takes the same part. If the rest is not even enough for
	// that part, the guest ends at the full GiB before.
	room := reserved - overheadFixed - disksOverhead(qcow2Disks)
	guest := room / (GiB + overheadPerGiB) * GiB
	if rest := room%(GiB+overheadPerGiB) - overheadPerGiB; rest > 0 {
		guest += rest
	}
	return guest / MiB * MiB, nil
}

func disksOverhead(disks []int64) int64 {
	var sum int64
	for _, size := range disks {
		sum += min(started(size, overheadDiskStep)*MiB, overheadDiskMax)
	}
	return sum
}

// started returns how many steps n has begun.
func started(n, step int64) int64 {
	steps := n / step
	if n%step > 0 {
		steps++
	}
	return steps
}
