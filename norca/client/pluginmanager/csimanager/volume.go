// Copyright (c) HashiCorp, Inc.
// Modifications Copyright (c) 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package csimanager

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/bacanoo-io/norca/norca/helper/mount"
	"github.com/bacanoo-io/norca/norca/norca/structs"
	"github.com/bacanoo-io/norca/norca/plugins/csi"
	"github.com/hashicorp/go-hclog"
	"github.com/hashicorp/go-multierror"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

var _ VolumeManager = &volumeManager{}

const (
	StagingDirName       = "staging"
	AllocSpecificDirName = "per-alloc"

	// abandonAfter is how long an operation whose context ended may take to
	// return, see untilDone.
	abandonAfter = 2 * time.Second
)

// volumeManager handles the state of attached volumes for a given CSI Plugin.
//
// volumeManagers outlive the lifetime of a given allocation as volumes may be
// shared by multiple allocations on the same node.
//
// volumes are stored by an enriched volume usage struct as the CSI Spec requires
// slightly different usage based on the given usage model.
type volumeManager struct {
	logger  hclog.Logger
	eventer TriggerNodeEvent
	plugin  csi.CSIPlugin

	claims volumeClaims

	// locks serializes the node operations on each volume
	locks *volumeLocks

	// mountRoot is the root of where plugin directories and mounts may be created
	// e.g /opt/nomad.d/statedir/csi/my-csi-plugin/
	mountRoot string

	// containerMountPoint is the location _inside_ the plugin container that the
	// `mountRoot` is bound in to.
	containerMountPoint string

	// requiresStaging shows whether the plugin requires that the volume manager
	// calls NodeStageVolume and NodeUnstageVolume RPCs during setup and teardown
	requiresStaging bool

	// externalNodeID is the identity of a given nomad client as observed by the
	// storage provider (ex. a hostname, VM instance ID, etc.)
	externalNodeID string
}

func newVolumeManager(logger hclog.Logger, eventer TriggerNodeEvent, plugin csi.CSIPlugin, rootDir, containerRootDir string, requiresStaging bool, externalID string) *volumeManager {

	return &volumeManager{
		logger:              logger.Named("volume_manager"),
		eventer:             eventer,
		plugin:              plugin,
		mountRoot:           rootDir,
		containerMountPoint: containerRootDir,
		requiresStaging:     requiresStaging,
		claims:              volumeClaims{root: filepath.Join(rootDir, ClaimsDirName)},
		locks:               newVolumeLocks(),
		externalNodeID:      externalID,
	}
}

// stagingDirForVolume returns <root>/staging/<namespace>/<volume ID>/<usage>.
func (v *volumeManager) stagingDirForVolume(root string, vol VolumeID, usage *UsageOptions) string {
	return filepath.Join(root, StagingDirName, vol.pathSegments(), usage.ToFS())
}

// allocDirForVolume returns <root>/per-alloc/<alloc ID>/<namespace>/<volume ID>.
func (v *volumeManager) allocDirForVolume(root string, vol VolumeID, allocID string) string {
	return filepath.Join(root, AllocSpecificDirName, allocID, vol.pathSegments())
}

// targetForVolume returns <root>/per-alloc/<alloc ID>/<namespace>/<volume ID>/<usage>.
func (v *volumeManager) targetForVolume(root string, vol VolumeID, allocID string, usage *UsageOptions) string {
	return filepath.Join(root, AllocSpecificDirName, allocID, vol.pathSegments(), usage.ToFS())
}

// ensureStagingDir attempts to create a directory for use when staging a volume
// and then validates that the path is not already a mount point for e.g an
// existing volume stage.
//
// Returns whether the directory is a pre-existing mountpoint, the staging path,
// and any errors that occurred.
func (v *volumeManager) ensureStagingDir(vol *structs.CSIVolume, usage *UsageOptions) (string, bool, error) {
	stagingPath := v.stagingDirForVolume(v.mountRoot, NewVolumeID(vol.Namespace, vol.ID), usage)

	// Make the staging path, owned by the Nomad User
	if err := os.MkdirAll(stagingPath, 0700); err != nil && !os.IsExist(err) {
		return "", false, fmt.Errorf("failed to create staging directory for volume (%s): %v", vol.ID, err)

	}

	// Validate that it is not already a mount point
	m := mount.New()
	isNotMount, err := m.IsNotAMountPoint(stagingPath)
	if err != nil {
		return "", false, fmt.Errorf("mount point detection failed for volume (%s): %v", vol.ID, err)
	}

	return stagingPath, !isNotMount, nil
}

// ensureAllocDir attempts to create a directory for use when publishing a volume
// and then validates that the path is not already a mount point (e.g when reattaching
// to existing allocs).
//
// Returns whether the directory is a pre-existing mountpoint, the publish path,
// and any errors that occurred.
func (v *volumeManager) ensureAllocDir(vol *structs.CSIVolume, alloc *structs.Allocation, usage *UsageOptions) (string, bool, error) {
	volID := NewVolumeID(vol.Namespace, vol.ID)
	allocPath := v.allocDirForVolume(v.mountRoot, volID, alloc.ID)

	// Make the alloc path, owned by the Nomad User
	if err := os.MkdirAll(allocPath, 0700); err != nil && !os.IsExist(err) {
		return "", false, fmt.Errorf("failed to create allocation directory for volume (%s): %v", vol.ID, err)
	}

	// Validate that the target is not already a mount point
	targetPath := v.targetForVolume(v.mountRoot, volID, alloc.ID, usage)

	m := mount.New()
	isNotMount, err := m.IsNotAMountPoint(targetPath)

	switch {
	case errors.Is(err, os.ErrNotExist):
		// ignore; path does not exist and as such is not a mount
	case err != nil:
		return "", false, fmt.Errorf("mount point detection failed for volume (%s): %v", vol.ID, err)
	}

	return targetPath, !isNotMount, nil
}

func volumeCapability(vol *structs.CSIVolume, usage *UsageOptions) (*csi.VolumeCapability, error) {
	var opts *structs.CSIMountOptions
	if vol.MountOptions == nil {
		opts = usage.MountOptions
	} else {
		opts = vol.MountOptions.Copy()
		opts.Merge(usage.MountOptions)
	}

	capability, err := csi.VolumeCapabilityFromStructs(usage.AttachmentMode, usage.AccessMode, opts)
	if err != nil {
		return nil, err
	}

	return capability, nil
}

// stageVolume prepares a volume for use by allocations. When a plugin exposes
// the STAGE_UNSTAGE_VOLUME capability it MUST be called once-per-volume for a
// given usage mode before the volume can be NodePublish-ed.
func (v *volumeManager) stageVolume(ctx context.Context, vol *structs.CSIVolume, usage *UsageOptions, publishContext map[string]string) error {
	logger := hclog.FromContext(ctx)
	logger.Trace("preparing volume staging environment")
	hostStagingPath, isMount, err := v.ensureStagingDir(vol, usage)
	if err != nil {
		return err
	}
	pluginStagingPath := v.stagingDirForVolume(v.containerMountPoint, NewVolumeID(vol.Namespace, vol.ID), usage)

	logger.Trace("volume staging environment", "pre_existing_mount", isMount, "host_staging_path", hostStagingPath, "plugin_staging_path", pluginStagingPath)

	if isMount {
		logger.Debug("re-using existing staging mount for volume", "staging_path", hostStagingPath)
		return nil
	}

	capability, err := volumeCapability(vol, usage)
	if err != nil {
		return err
	}

	req := &csi.NodeStageVolumeRequest{
		ExternalID:        vol.RemoteID(),
		PublishContext:    publishContext,
		StagingTargetPath: pluginStagingPath,
		VolumeCapability:  capability,
		Secrets:           vol.Secrets,
		VolumeContext:     vol.Context,
	}

	return v.plugin.NodeStageVolume(ctx, req)
}

func (v *volumeManager) publishVolume(ctx context.Context, vol *structs.CSIVolume, alloc *structs.Allocation, usage *UsageOptions, publishContext map[string]string) (*MountInfo, error) {
	logger := hclog.FromContext(ctx)
	volID := NewVolumeID(vol.Namespace, vol.ID)
	var pluginStagingPath string
	if v.requiresStaging {
		pluginStagingPath = v.stagingDirForVolume(v.containerMountPoint, volID, usage)
	}

	hostTargetPath, isMount, err := v.ensureAllocDir(vol, alloc, usage)
	if err != nil {
		return nil, err
	}
	pluginTargetPath := v.targetForVolume(v.containerMountPoint, volID, alloc.ID, usage)

	if isMount {
		logger.Debug("re-using existing published volume for allocation")
		return &MountInfo{Source: hostTargetPath}, nil
	}

	capabilities, err := volumeCapability(vol, usage)
	if err != nil {
		return nil, err
	}

	err = v.plugin.NodePublishVolume(ctx, &csi.NodePublishVolumeRequest{
		ExternalID:        vol.RemoteID(),
		PublishContext:    publishContext,
		StagingTargetPath: pluginStagingPath,
		TargetPath:        pluginTargetPath,
		VolumeCapability:  capabilities,
		Readonly:          usage.ReadOnly,
		Secrets:           vol.Secrets,
		VolumeContext:     vol.Context,
	})

	return &MountInfo{Source: hostTargetPath}, err
}

// untilDone runs op and returns its result. A call to the plugin ends with the
// context, but a system call on a mount whose storage is away can wait for as
// long as the storage does: then untilDone returns shortly after the end of
// the context, and op goes on alone. It keeps the lock of the volume, so
// nothing else is done with the volume before op has ended.
func untilDone[T any](ctx context.Context, op func() (T, error)) (T, error) {
	type result struct {
		value T
		err   error
	}
	done := make(chan result, 1)
	go func() {
		value, err := op()
		done <- result{value, err}
	}()

	select {
	case r := <-done:
		return r.value, r.err
	case <-ctx.Done():
	}
	select {
	case r := <-done:
		return r.value, r.err
	case <-time.After(abandonAfter):
		var none T
		return none, fmt.Errorf("the file system of the volume does not answer: %w", ctx.Err())
	}
}

// MountVolume performs the steps required for using a given volume
// configuration for the provided allocation.
// It is passed the publishContext from remote attachment, and specific usage
// modes from the CSI Hook.
// It then uses this state to stage and publish the volume as required for use
// by the given allocation.
func (v *volumeManager) MountVolume(ctx context.Context, vol *structs.CSIVolume, alloc *structs.Allocation, usage *UsageOptions, publishContext map[string]string) (*MountInfo, error) {
	return untilDone(ctx, func() (*MountInfo, error) {
		return v.mountVolume(ctx, vol, alloc, usage, publishContext)
	})
}

func (v *volumeManager) mountVolume(ctx context.Context, vol *structs.CSIVolume, alloc *structs.Allocation, usage *UsageOptions, publishContext map[string]string) (mountInfo *MountInfo, err error) {
	logger := v.logger.With("volume_id", vol.ID, "namespace", vol.Namespace, "alloc_id", alloc.ID)
	ctx = hclog.WithContext(ctx, logger)

	volID := NewVolumeID(vol.Namespace, vol.ID)
	unlock, err := v.locks.lock(ctx, volID)
	if err != nil {
		return nil, err
	}
	defer unlock()

	// The claim comes first and stays when the mount fails: the volume may be mounted
	// all the same. The unmount that follows takes it back.
	if err = v.claims.add(alloc.ID, volID, usage, vol.RemoteID()); err != nil {
		err = fmt.Errorf("failed to record the use of volume (%s): %w", vol.ID, err)
	}

	if err == nil && v.requiresStaging {
		err = v.stageVolume(ctx, vol, usage, publishContext)
	}

	if err == nil {
		mountInfo, err = v.publishVolume(ctx, vol, alloc, usage, publishContext)
	}

	event := structs.NewNodeEvent().
		SetSubsystem(structs.NodeEventSubsystemStorage).
		SetMessage("Mount volume").
		AddDetail("volume_id", vol.ID)
	if err == nil {
		event.AddDetail("success", "true")
	} else {
		event.AddDetail("success", "false")
		event.AddDetail("error", err.Error())
	}

	v.eventer(event)

	return mountInfo, err
}

// unstageVolume is the inverse operation of `stageVolume` and must be called
// once for each staging path that a volume has been staged under.
// It is safe to call multiple times and a plugin is required to return OK if
// the volume has been unstaged or was never staged on the node.
func (v *volumeManager) unstageVolume(ctx context.Context, volID VolumeID, remoteID string, usage *UsageOptions) error {
	logger := hclog.FromContext(ctx)
	logger.Trace("unstaging volume")
	stagingPath := v.stagingDirForVolume(v.containerMountPoint, volID, usage)

	return v.plugin.NodeUnstageVolume(ctx,
		remoteID,
		stagingPath)
}

func combineErrors(maybeErrs ...error) error {
	var result *multierror.Error
	for _, err := range maybeErrs {
		if err == nil {
			continue
		}

		result = multierror.Append(result, err)
	}

	return result.ErrorOrNil()
}

func (v *volumeManager) unpublishVolume(ctx context.Context, volID VolumeID, remoteID, allocID string, usage *UsageOptions) error {
	pluginTargetPath := v.targetForVolume(v.containerMountPoint, volID, allocID, usage)

	rpcErr := v.plugin.NodeUnpublishVolume(ctx, remoteID, pluginTargetPath)

	switch status.Code(rpcErr) {
	case codes.DeadlineExceeded, codes.Canceled:
		// The plugin gave no answer and may still be at it, so the volume
		// is in use whatever the path looks like.
		return rpcErr
	}

	hostTargetPath := v.targetForVolume(v.mountRoot, volID, allocID, usage)
	if _, err := os.Stat(hostTargetPath); os.IsNotExist(err) {
		if rpcErr != nil && strings.Contains(rpcErr.Error(), "no mount point") {
			// host target path was already destroyed, nothing to do here.
			// this helps us in the case that a previous GC attempt cleaned
			// up the volume on the node but the controller RPCs failed
			rpcErr = fmt.Errorf("%w: %v", structs.ErrCSIClientRPCIgnorable, rpcErr)
		}
		return rpcErr
	}

	// Host Target Path was not cleaned up, attempt to do so here. If it's still
	// a mount then removing the dir will fail and we'll return any rpcErr and the
	// file error.
	rmErr := os.Remove(hostTargetPath)
	if rmErr != nil {
		return combineErrors(rpcErr, rmErr)
	}

	// We successfully removed the directory, return any rpcErrors that were
	// encountered, but because we got here, they were probably flaky or was
	// cleaned up externally.
	return fmt.Errorf("%w: %v", structs.ErrCSIClientRPCIgnorable, rpcErr)
}

// removeAllocDirs removes the directories of an unpublished volume, and those of the
// allocation with its last volume. A directory that is not empty is still in use.
func (v *volumeManager) removeAllocDirs(volID VolumeID, allocID string) {
	top := filepath.Join(v.mountRoot, AllocSpecificDirName)
	for dir := v.allocDirForVolume(v.mountRoot, volID, allocID); dir != top; dir = filepath.Dir(dir) {
		if err := os.Remove(dir); err != nil && !errors.Is(err, os.ErrNotExist) {
			return
		}
	}
}

func (v *volumeManager) UnmountVolume(ctx context.Context, req *UnmountRequest) error {
	_, err := untilDone(ctx, func() (struct{}, error) {
		return struct{}{}, v.unmountVolume(ctx, req)
	})
	return err
}

func (v *volumeManager) unmountVolume(ctx context.Context, req *UnmountRequest) (err error) {
	logger := v.logger.With("volume_id", req.Volume.ID, "namespace", req.Volume.Namespace, "alloc_id", req.AllocID)
	ctx = hclog.WithContext(ctx, logger)

	unlock, err := v.locks.lock(ctx, req.Volume)
	if err != nil {
		return err
	}
	defer unlock()

	err = v.unpublishVolume(ctx, req.Volume, req.RemoteID, req.AllocID, req.Usage)

	if err == nil || errors.Is(err, structs.ErrCSIClientRPCIgnorable) {
		v.removeAllocDirs(req.Volume, req.AllocID)
		last, claimErr := v.claims.remove(req.AllocID, req.Volume, req.Usage)
		switch {
		case claimErr != nil:
			err = fmt.Errorf("failed to see whether volume (%s) is still used: %w", req.Volume.ID, claimErr)
		case last && v.requiresStaging:
			err = v.unstageVolume(ctx, req.Volume, req.RemoteID, req.Usage)
		}
	}

	if errors.Is(err, structs.ErrCSIClientRPCIgnorable) {
		logger.Trace("unmounting volume failed with ignorable error", "error", err)
		err = nil
	}

	event := structs.NewNodeEvent().
		SetSubsystem(structs.NodeEventSubsystemStorage).
		SetMessage("Unmount volume").
		AddDetail("volume_id", req.Volume.ID)
	if err == nil {
		event.AddDetail("success", "true")
	} else {
		event.AddDetail("success", "false")
		event.AddDetail("error", err.Error())
	}

	v.eventer(event)

	return err
}

// ExpandVolume sends a NodeExpandVolume request to the node plugin
func (v *volumeManager) ExpandVolume(ctx context.Context, req *ExpandRequest) (newCapacity int64, err error) {
	unlock, err := v.locks.lock(ctx, req.Volume)
	if err != nil {
		return 0, err
	}
	defer unlock()

	usage := req.Usage
	capability, err := csi.VolumeCapabilityFromStructs(usage.AttachmentMode, usage.AccessMode, usage.MountOptions)
	if err != nil {
		// nil may be acceptable, so let the node plugin decide.
		v.logger.Warn("ExpandVolume: unable to detect volume capability",
			"volume_id", req.Volume, "alloc_id", req.AllocID, "error", err)
	}

	pluginReq := &csi.NodeExpandVolumeRequest{
		ExternalVolumeID: req.RemoteID,
		CapacityRange:    req.Capacity,
		Capability:       capability,
		TargetPath:       v.targetForVolume(v.containerMountPoint, req.Volume, req.AllocID, usage),
		StagingPath:      v.stagingDirForVolume(v.containerMountPoint, req.Volume, usage),
	}
	resp, err := v.plugin.NodeExpandVolume(ctx, pluginReq)
	if err != nil {
		return 0, err
	}
	if resp == nil {
		return 0, errors.New("nil response from plugin.NodeExpandVolume")
	}
	return resp.CapacityBytes, nil
}

func (v *volumeManager) ExternalID() string {
	return v.externalNodeID
}

func (v *volumeManager) HasMount(ctx context.Context, mountInfo *MountInfo) (bool, error) {
	return untilDone(ctx, func() (bool, error) {
		m := mount.New()
		isNotMount, err := m.IsNotAMountPoint(mountInfo.Source)
		return !isNotMount, err
	})
}
