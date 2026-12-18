// Copyright (c) HashiCorp, Inc.
// Modifications Copyright (c) 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package fingerprint

import (
	"fmt"
	"os"
	"strconv"

	"github.com/bacanoo-io/norca/norca/norca/structs"
	log "github.com/hashicorp/go-hclog"
)

const bytesPerMegabyte = 1024 * 1024

// StorageFingerprint is used to measure the amount of storage free for
// applications that the Nomad agent will run on this machine.
type StorageFingerprint struct {
	StaticFingerprinter
	logger log.Logger
}

func NewStorageFingerprint(logger log.Logger) Fingerprint {
	fp := &StorageFingerprint{logger: logger.Named("storage")}
	return fp
}

func (f *StorageFingerprint) Fingerprint(req *FingerprintRequest, resp *FingerprintResponse) error {
	cfg := req.Config

	// Guard against unset AllocDir
	storageDir := cfg.AllocDir
	if storageDir == "" {
		var err error
		storageDir, err = os.Getwd()
		if err != nil {
			return fmt.Errorf("unable to get CWD from filesystem: %s", err)
		}
	}

	volume, total, free, err := f.diskFree(storageDir)
	if err != nil {
		return fmt.Errorf("failed to determine disk space for %s: %v", storageDir, err)
	}

	if cfg.DiskTotalMB > 0 {
		total = uint64(cfg.DiskTotalMB) * bytesPerMegabyte
	}
	if cfg.DiskFreeMB > 0 {
		free = uint64(cfg.DiskFreeMB) * bytesPerMegabyte
	}

	if total < free {
		return fmt.Errorf("detected more free disk space (%d) than total disk space (%d), use disk_total_mb and disk_free_mb to correct", free, total)
	}

	resp.AddAttribute("unique.storage.volume", volume)
	resp.AddAttribute("unique.storage.bytestotal", strconv.FormatUint(total, 10))
	resp.AddAttribute("unique.storage.bytesfree", strconv.FormatUint(free, 10))

	capacityMB := storageCapacityMB(total)
	if reserved := reservedDiskMB(req.Node); reserved >= capacityMB {
		f.logger.Warn("reserved disk is not less than the size of the alloc dir volume; no disk is left for allocations",
			"volume", volume, "size_mb", capacityMB, "reserved_mb", reserved)
	}

	// COMPAT(0.10): Remove in 0.10
	resp.Resources = &structs.Resources{
		DiskMB: int(capacityMB),
	}
	resp.NodeResources = &structs.NodeResources{
		Disk: structs.NodeDiskResources{
			DiskMB: capacityMB,
		},
	}
	resp.Detected = true

	return nil
}

// storageCapacityMB is the disk a node advertises for allocations: the size
// of the volume of the alloc dir. It is not the space free at fingerprint
// time, because that already lacks the data of the allocations on the node,
// which the scheduler counts as used a second time. The reserved disk of the
// client config is subtracted from this capacity once, where the scheduler
// and the client compare usage with it (structs.AllocsFit, the client's
// unallocated disk metric and its garbage collector).
func storageCapacityMB(totalBytes uint64) int64 {
	return int64(totalBytes / bytesPerMegabyte)
}

// reservedDiskMB returns the disk the client config reserves on the node.
func reservedDiskMB(node *structs.Node) int64 {
	if node == nil || node.ReservedResources == nil {
		return 0
	}
	return node.ReservedResources.Disk.DiskMB
}
