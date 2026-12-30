// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package virt

import (
	"math"
	"testing"

	"github.com/shoenig/test/must"
)

func TestOverheadBytes(t *testing.T) {
	cases := []struct {
		name  string
		guest int64
		disks []int64
		exp   int64
	}{
		{"example of the design", 8 * GiB, []int64{100 * GiB}, 141 * MiB},
		{"one disk counts at most 32 MiB", 1 * GiB, []int64{512 * GiB}, (96 + 4 + 32) * MiB},
		{"the limit is for each disk", 1 * GiB, []int64{512 * GiB, 512 * GiB, 1}, (96 + 4 + 32 + 32 + 1) * MiB},
		{"a started GiB counts whole", 256 * MiB, nil, (96 + 4) * MiB},
		{"one byte more is a new GiB", 1*GiB + 1, nil, (96 + 8) * MiB},
		{"a full step of a disk", 1 * GiB, []int64{8 * GiB}, (96 + 4 + 1) * MiB},
		{"one byte more is a new step", 1 * GiB, []int64{8*GiB + 1}, (96 + 4 + 2) * MiB},
		{"largest disk", 1 * GiB, []int64{math.MaxInt64}, (96 + 4 + 32) * MiB},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			must.Eq(t, tc.exp, OverheadBytes(tc.guest, tc.disks...))
		})
	}
}

func TestGuestBytes(t *testing.T) {
	guest, err := GuestBytes(4096*MiB, 20*GiB)
	must.NoError(t, err)
	must.Eq(t, 3981*MiB, guest)
	must.LessEq(t, 4096*MiB, guest+OverheadBytes(guest, 20*GiB))
}

// TestGuestBytes_IsTheLargest compares each size around the steps of the
// formula with the rule itself: this guest fits, and one with 1 MiB more does not.
func TestGuestBytes_IsTheLargest(t *testing.T) {
	disks := []int64{20 * GiB, 100 * GiB}
	for reserved := 300 * MiB; reserved < 5*GiB; reserved += MiB {
		guest, err := GuestBytes(reserved, disks...)
		must.NoError(t, err)
		must.Eq(t, 0, guest%MiB)
		must.LessEq(t, reserved, guest+OverheadBytes(guest, disks...))
		must.Greater(t, reserved, guest+MiB+OverheadBytes(guest+MiB, disks...))
	}

	// What is not a whole MiB is left over.
	whole, err := GuestBytes(4096 * MiB)
	must.NoError(t, err)
	part, err := GuestBytes(4096*MiB + MiB - 1)
	must.NoError(t, err)
	must.Eq(t, whole, part)
}

func TestGuestBytes_TooSmall(t *testing.T) {
	// 128 MiB for the guest, 96 + 4 for QEMU, 3 for the disk.
	const least = (128 + 96 + 4 + 3) * MiB

	guest, err := GuestBytes(least, 20*GiB)
	must.NoError(t, err)
	must.Eq(t, 128*MiB, guest)

	for _, reserved := range []int64{least - 1, 200 * MiB, 0, -1, math.MinInt64} {
		_, err = GuestBytes(reserved, 20*GiB)
		must.ErrorContains(t, err, "at least 231 MiB")
	}
}
