// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package csimanager

import (
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/bacanoo-io/norca/norca/ci"
	"github.com/bacanoo-io/norca/norca/helper/testlog"
	"github.com/bacanoo-io/norca/norca/norca/structs"
	"github.com/bacanoo-io/norca/norca/plugins/csi"
	csifake "github.com/bacanoo-io/norca/norca/plugins/csi/fake"
	"github.com/shoenig/test/must"
)

func claimUsage(flags ...string) *UsageOptions {
	usage := &UsageOptions{
		AttachmentMode: structs.CSIVolumeAttachmentModeFilesystem,
		AccessMode:     structs.CSIVolumeAccessModeMultiNodeMultiWriter,
	}
	if len(flags) > 0 {
		usage.MountOptions = &structs.CSIMountOptions{MountFlags: flags}
	}
	return usage
}

// A volume is unstaged when the last allocation of the node that uses it is gone, and has
// statistics until then.
func TestVolumeManager_UnstageAfterLastUser(t *testing.T) {
	if !checkMountSupport() {
		t.Skip("mount point detection not supported for this platform")
	}
	ci.Parallel(t)

	for _, tc := range []struct {
		name                 string
		usageA, usageB, stop *UsageOptions
		restart              bool // of the client, or the plugin has a new allocation
	}{
		{name: "no mount options", usageA: claimUsage(), usageB: claimUsage(), stop: claimUsage()},
		{name: "equal mount options", usageA: claimUsage("noatime"), usageB: claimUsage("noatime"), stop: claimUsage("noatime")},
		// they share the staging directory
		{name: "other mount options", usageA: claimUsage("noatime"), usageB: claimUsage(), stop: claimUsage("noatime")},
		// the servers do not know the mount options
		{name: "stopped by the servers", usageA: claimUsage("noatime"), usageB: claimUsage("noatime"), stop: claimUsage()},
		{name: "new volume manager", usageA: claimUsage(), usageB: claimUsage(), stop: claimUsage(), restart: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ci.Parallel(t)
			root, plugin := t.TempDir(), &csifake.Client{}
			newManager := func() *volumeManager {
				return newVolumeManager(testlog.HCLogger(t), func(*structs.NodeEvent) {}, plugin, root, "/local/csi", true, "i-example")
			}
			manager := newManager()
			vol := &structs.CSIVolume{ID: "group/data", Namespace: "default", ExternalID: "ext"}
			volID := NewVolumeID(vol.Namespace, vol.ID)
			allocA, allocB := structs.MockAlloc(), structs.MockAlloc()
			stop := func(alloc *structs.Allocation) {
				t.Helper()
				must.NoError(t, manager.UnmountVolume(t.Context(), &UnmountRequest{
					Volume: volID, RemoteID: vol.RemoteID(), AllocID: alloc.ID, Usage: tc.stop,
				}))
			}

			_, err := manager.MountVolume(t.Context(), vol, allocA, tc.usageA, nil)
			must.NoError(t, err)
			_, err = manager.MountVolume(t.Context(), vol, allocB, tc.usageB, nil)
			must.NoError(t, err)
			if tc.restart {
				manager = newManager()
			}

			stop(allocA)
			must.Eq(t, 0, plugin.NodeUnstageVolumeCallCount)
			plugin.NextNodeGetVolumeStatsResponse = &csi.NodeGetVolumeStatsResponse{}
			stats := manager.collectStats(t.Context(), "plug", time.Now())
			must.Len(t, 1, stats)
			must.Eq(t, volID, NewVolumeID(stats[0].Namespace, stats[0].VolumeID))
			must.Eq(t, "ext", plugin.LastNodeGetVolumeStatsRequest.ExternalVolumeID)
			must.Eq(t, manager.targetForVolume("/local/csi", volID, allocB.ID, tc.usageB),
				plugin.LastNodeGetVolumeStatsRequest.VolumePath)

			stop(allocB)
			must.Eq(t, 1, plugin.NodeUnstageVolumeCallCount)
			must.SliceEmpty(t, manager.collectStats(t.Context(), "plug", time.Now()))
		})
	}
}

// Nothing is left on the node of an allocation whose volumes are unmounted.
func TestVolumeManager_RemovesAllocDirs(t *testing.T) {
	if !checkMountSupport() {
		t.Skip("mount point detection not supported for this platform")
	}
	ci.Parallel(t)
	root := t.TempDir()
	manager := newVolumeManager(testlog.HCLogger(t), func(*structs.NodeEvent) {}, &csifake.Client{}, root, "/local/csi", false, "i-example")
	alloc := structs.MockAlloc()
	first := &structs.CSIVolume{ID: "group/data", Namespace: "default"}
	second := &structs.CSIVolume{ID: "logs", Namespace: "default"}
	for _, vol := range []*structs.CSIVolume{first, second} {
		_, err := manager.MountVolume(t.Context(), vol, alloc, claimUsage(), nil)
		must.NoError(t, err)
	}
	unmount := func(vol *structs.CSIVolume) {
		must.NoError(t, manager.UnmountVolume(t.Context(), &UnmountRequest{
			Volume: NewVolumeID(vol.Namespace, vol.ID), RemoteID: vol.ID, AllocID: alloc.ID, Usage: claimUsage(),
		}))
	}

	unmount(first)
	must.DirNotExists(t, manager.allocDirForVolume(root, NewVolumeID("default", first.ID), alloc.ID))
	must.DirExists(t, manager.allocDirForVolume(root, NewVolumeID("default", second.ID), alloc.ID))
	unmount(second)
	must.DirNotExists(t, filepath.Join(root, AllocSpecificDirName, alloc.ID))
	must.DirExists(t, root)
	unmount(second)
}

// A volume may be in use when the claims can't be read, so it is not unstaged then.
func TestVolumeManager_ClaimsUnknown(t *testing.T) {
	if !checkMountSupport() {
		t.Skip("mount point detection not supported for this platform")
	}
	ci.Parallel(t)
	plugin := &csifake.Client{}
	manager := newVolumeManager(testlog.HCLogger(t), func(*structs.NodeEvent) {}, plugin, t.TempDir(), "/local/csi", true, "i-example")
	vol, alloc, usage := NewVolumeID("default", "data"), structs.MockAlloc(), claimUsage()
	unmount := &UnmountRequest{Volume: vol, RemoteID: "ext", AllocID: alloc.ID, Usage: usage}

	// something that is no claim, and can't be removed like one
	claim := filepath.Join(manager.claims.dir(vol, usage), alloc.ID)
	must.NoError(t, os.MkdirAll(filepath.Join(claim, "x"), 0o700))
	must.Error(t, manager.UnmountVolume(t.Context(), unmount))
	must.Eq(t, 0, plugin.NodeUnstageVolumeCallCount)

	must.NoError(t, os.RemoveAll(claim))
	must.NoError(t, manager.UnmountVolume(t.Context(), unmount))
	must.Eq(t, 1, plugin.NodeUnstageVolumeCallCount)
}

// A claim outlasts a mount that failed, since the plugin may have mounted the volume all
// the same, until the unmount that follows.
func TestVolumeManager_ClaimOfFailedMount(t *testing.T) {
	if !checkMountSupport() {
		t.Skip("mount point detection not supported for this platform")
	}
	ci.Parallel(t)
	plugin := &csifake.Client{NextNodePublishVolumeErr: errors.New("publish failed")}
	manager := newVolumeManager(testlog.HCLogger(t), func(*structs.NodeEvent) {}, plugin, t.TempDir(), "/local/csi", true, "i-example")
	vol := &structs.CSIVolume{ID: "data", Namespace: "default"}
	alloc, usage := structs.MockAlloc(), claimUsage()

	_, err := manager.MountVolume(t.Context(), vol, alloc, usage, nil)
	must.ErrorContains(t, err, "publish failed")
	claims, err := manager.claims.list()
	must.NoError(t, err)
	must.Eq(t, []volumeClaim{{vol: NewVolumeID("default", "data"), usage: usage.ToFS(), allocID: alloc.ID, remoteID: "data"}}, claims)

	must.NoError(t, manager.UnmountVolume(t.Context(), &UnmountRequest{
		Volume: NewVolumeID("default", "data"), RemoteID: "data", AllocID: alloc.ID, Usage: usage}))
	must.Eq(t, 1, plugin.NodeUnstageVolumeCallCount)
	claims, err = manager.claims.list()
	must.NoError(t, err)
	must.SliceEmpty(t, claims)
}
