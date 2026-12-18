// Copyright (c) HashiCorp, Inc.
// Modifications Copyright (c) 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package fingerprint

import (
	"strconv"
	"testing"

	"github.com/bacanoo-io/norca/norca/ci"
	"github.com/bacanoo-io/norca/norca/client/config"
	"github.com/bacanoo-io/norca/norca/helper/testlog"
	"github.com/bacanoo-io/norca/norca/norca/structs"
	"github.com/shoenig/test/must"
)

func TestStorageFingerprint(t *testing.T) {
	ci.Parallel(t)

	fp := NewStorageFingerprint(testlog.HCLogger(t))
	node := &structs.Node{
		Attributes: make(map[string]string),
	}

	response := assertFingerprintOK(t, fp, node)

	if !response.Detected {
		t.Fatalf("expected response to be applicable")
	}

	assertNodeAttributeContains(t, response.Attributes, "unique.storage.volume")
	assertNodeAttributeContains(t, response.Attributes, "unique.storage.bytestotal")
	assertNodeAttributeContains(t, response.Attributes, "unique.storage.bytesfree")

	total, err := strconv.ParseInt(response.Attributes["unique.storage.bytestotal"], 10, 64)
	if err != nil {
		t.Fatalf("Failed to parse unique.storage.bytestotal: %s", err)
	}
	free, err := strconv.ParseInt(response.Attributes["unique.storage.bytesfree"], 10, 64)
	if err != nil {
		t.Fatalf("Failed to parse unique.storage.bytesfree: %s", err)
	}

	if free > total {
		t.Fatalf("unique.storage.bytesfree %d is larger than unique.storage.bytestotal %d", free, total)
	}

	// COMPAT(0.10): Remove in 0.10
	if response.Resources == nil {
		t.Fatalf("Node Resources was nil")
	}
	if response.Resources.DiskMB == 0 {
		t.Errorf("Expected node.Resources.DiskMB to be non-zero")
	}

	if response.NodeResources == nil || response.NodeResources.Disk.DiskMB == 0 {
		t.Errorf("Expected node.Resources.DiskMB to be non-zero")
	}
}

// TestStorageFingerprint_CapacityIsTotal checks that the node advertises the
// size of the volume, not the space free at fingerprint time: the data of the
// allocations on the node is already counted by the scheduler as used, and
// the configured reserved disk is subtracted once, by the scheduler.
func TestStorageFingerprint_CapacityIsTotal(t *testing.T) {
	ci.Parallel(t)

	fp := NewStorageFingerprint(testlog.HCLogger(t))
	cfg := &config.Config{DiskTotalMB: 10000, DiskFreeMB: 4000}
	node := &structs.Node{
		Attributes: make(map[string]string),
		ReservedResources: &structs.NodeReservedResources{
			Disk: structs.NodeReservedDiskResources{DiskMB: 1000},
		},
	}
	var resp FingerprintResponse
	must.NoError(t, fp.Fingerprint(&FingerprintRequest{Config: cfg, Node: node}, &resp))

	must.Eq(t, 10000, resp.NodeResources.Disk.DiskMB)
	must.Eq(t, 10000, resp.Resources.DiskMB)
	must.Eq(t, strconv.FormatUint(4000*bytesPerMegabyte, 10), resp.Attributes["unique.storage.bytesfree"])

	// What the scheduler can place: the total less the reserved disk.
	node.NodeResources = resp.NodeResources
	node.NodeResources.Cpu.CpuShares = 1000
	node.NodeResources.Memory.MemoryMB = 1000
	diskAlloc := func(mb int64) *structs.Allocation {
		return &structs.Allocation{AllocatedResources: &structs.AllocatedResources{
			Shared: structs.AllocatedSharedResources{DiskMB: mb},
		}}
	}
	fit, _, _, err := structs.AllocsFit(node, []*structs.Allocation{diskAlloc(9000)}, nil, false)
	must.NoError(t, err)
	must.True(t, fit)
	fit, dim, _, err := structs.AllocsFit(node, []*structs.Allocation{diskAlloc(9001)}, nil, false)
	must.NoError(t, err)
	must.False(t, fit)
	must.Eq(t, "disk", dim)
}
