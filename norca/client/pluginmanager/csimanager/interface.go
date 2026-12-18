// Copyright (c) HashiCorp, Inc.
// Modifications Copyright (c) 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package csimanager

import (
	"context"
	"strings"

	"github.com/bacanoo-io/norca/norca/client/pluginmanager"
	"github.com/bacanoo-io/norca/norca/norca/structs"
	"github.com/bacanoo-io/norca/norca/plugins/csi"
)

type MountInfo struct {
	Source   string
	IsDevice bool
}

func (mi *MountInfo) Copy() *MountInfo {
	if mi == nil {
		return nil
	}

	nmi := new(MountInfo)
	*nmi = *mi
	return nmi
}

type UsageOptions struct {
	ReadOnly       bool
	AttachmentMode structs.CSIVolumeAttachmentMode
	AccessMode     structs.CSIVolumeAccessMode
	MountOptions   *structs.CSIMountOptions
}

// ToFS is used by a VolumeManager to construct the path to where a volume
// should be staged/published. It should always return a string that is easy
// enough to manage as a filesystem path segment (e.g avoid starting the string
// with a special character).
func (u *UsageOptions) ToFS() string {
	var sb strings.Builder

	if u.ReadOnly {
		sb.WriteString("ro-")
	} else {
		sb.WriteString("rw-")
	}

	sb.WriteString(string(u.AttachmentMode))
	sb.WriteString("-")
	sb.WriteString(string(u.AccessMode))

	return sb.String()
}

// UnmountRequest names the mount of a volume that UnmountVolume removes:
// the volume, as one allocation uses it.
type UnmountRequest struct {
	// Volume is the volume, by namespace and ID.
	Volume VolumeID

	// RemoteID is the ID of the volume at the storage provider, which the
	// node plugin knows it by.
	RemoteID string

	// AllocID is the allocation that mounted the volume.
	AllocID string

	// Usage is how the allocation mounted the volume; with the volume and
	// the allocation it locates the staging and target paths.
	Usage *UsageOptions
}

// ExpandRequest asks the node plugin to grow a volume that an allocation
// has mounted, to the given capacity.
type ExpandRequest struct {
	// Volume is the volume, by namespace and ID.
	Volume VolumeID

	// RemoteID is the ID of the volume at the storage provider, which the
	// node plugin knows it by.
	RemoteID string

	// AllocID is the allocation that mounted the volume.
	AllocID string

	// Usage is how the allocation mounted the volume; with the volume and
	// the allocation it locates the staging and target paths.
	Usage *UsageOptions

	// Capacity is the size the volume must reach, and may not pass.
	Capacity *csi.CapacityRange
}

type VolumeManager interface {
	MountVolume(ctx context.Context, vol *structs.CSIVolume, alloc *structs.Allocation, usageOpts *UsageOptions, publishContext map[string]string) (*MountInfo, error)

	// UnmountVolume removes the mount of the volume for the allocation of
	// req, and unstages the volume when no other allocation uses it.
	UnmountVolume(ctx context.Context, req *UnmountRequest) error

	HasMount(ctx context.Context, mountInfo *MountInfo) (bool, error)

	// ExpandVolume asks the node plugin to grow the volume of req, and
	// returns the capacity the plugin reports.
	ExpandVolume(ctx context.Context, req *ExpandRequest) (int64, error)

	ExternalID() string
}

type Manager interface {
	// PluginManager returns a PluginManager for use by the node fingerprinter.
	PluginManager() pluginmanager.PluginManager

	// WaitForPlugin waits for the plugin to become available,
	// or until its context is canceled or times out.
	WaitForPlugin(ctx context.Context, pluginType, pluginID string) error

	// ManagerForPlugin returns a VolumeManager for the plugin ID associated
	// with the volume.	Returns an error if this plugin isn't registered.
	ManagerForPlugin(ctx context.Context, pluginID string) (VolumeManager, error)

	// VolumeStats returns the latest usage and condition of the volumes the
	// node plugins of the node have published (Norca).
	VolumeStats() []*structs.CSIVolumeNodeUsage

	// Shutdown shuts down the Manager and unmounts any locally attached volumes.
	Shutdown()
}
