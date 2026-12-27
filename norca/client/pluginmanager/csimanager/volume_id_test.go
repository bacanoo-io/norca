// Copyright (c) 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package csimanager

import (
	"context"
	"path/filepath"
	"sync"
	"testing"

	"github.com/bacanoo-io/norca/norca/ci"
	"github.com/bacanoo-io/norca/norca/helper/testlog"
	"github.com/bacanoo-io/norca/norca/norca/mock"
	"github.com/bacanoo-io/norca/norca/norca/structs"
	"github.com/bacanoo-io/norca/norca/plugins/csi"
	csifake "github.com/bacanoo-io/norca/norca/plugins/csi/fake"
	"github.com/shoenig/test/must"
	"google.golang.org/grpc"
)

// pathRecordingPlugin records the staging and target paths the volume
// manager sends to the node plugin.
type pathRecordingPlugin struct {
	*csifake.Client
	mu       sync.Mutex
	staged   []string
	unstaged []string
	targets  []string
}

func (p *pathRecordingPlugin) NodeStageVolume(ctx context.Context, req *csi.NodeStageVolumeRequest, opts ...grpc.CallOption) error {
	p.mu.Lock()
	p.staged = append(p.staged, req.StagingTargetPath)
	p.mu.Unlock()
	return p.Client.NodeStageVolume(ctx, req, opts...)
}

func (p *pathRecordingPlugin) NodeUnstageVolume(ctx context.Context, volumeID, stagingTargetPath string, opts ...grpc.CallOption) error {
	p.mu.Lock()
	p.unstaged = append(p.unstaged, stagingTargetPath)
	p.mu.Unlock()
	return p.Client.NodeUnstageVolume(ctx, volumeID, stagingTargetPath, opts...)
}

func (p *pathRecordingPlugin) NodePublishVolume(ctx context.Context, req *csi.NodePublishVolumeRequest, opts ...grpc.CallOption) error {
	p.mu.Lock()
	p.targets = append(p.targets, req.TargetPath)
	p.mu.Unlock()
	return p.Client.NodePublishVolume(ctx, req, opts...)
}

// TestVolumeManager_SameIDInTwoNamespaces checks that two volumes of the same
// ID in two namespaces, used on one client, are staged and published at
// paths of their own, and that each is unstaged when its last user is gone.
func TestVolumeManager_SameIDInTwoNamespaces(t *testing.T) {
	if !checkMountSupport() {
		t.Skip("mount point detection not supported for this platform")
	}
	ci.Parallel(t)

	root := t.TempDir()
	plugin := &pathRecordingPlugin{Client: &csifake.Client{}}
	manager := newVolumeManager(testlog.HCLogger(t), func(*structs.NodeEvent) {}, plugin,
		root, "/local/csi", true, "i-example")
	ctx := context.Background()
	usage := &UsageOptions{
		AttachmentMode: structs.CSIVolumeAttachmentModeFilesystem,
		AccessMode:     structs.CSIVolumeAccessModeMultiNodeMultiWriter,
	}

	volA := &structs.CSIVolume{ID: "data", Namespace: "team-a", ExternalID: "ext-a"}
	volB := &structs.CSIVolume{ID: "data", Namespace: "team-b", ExternalID: "ext-b"}
	allocA, allocB := mock.Alloc(), mock.Alloc()
	allocA.Namespace, allocB.Namespace = volA.Namespace, volB.Namespace

	infoA, err := manager.MountVolume(ctx, volA, allocA, usage, nil)
	must.NoError(t, err)
	infoB, err := manager.MountVolume(ctx, volB, allocB, usage, nil)
	must.NoError(t, err)

	must.Len(t, 2, plugin.staged)
	must.NotEq(t, plugin.staged[0], plugin.staged[1], must.Sprint("each volume has a staging path of its own"))
	must.Eq(t, filepath.Join("/local/csi", StagingDirName, "team-a", "data", usage.ToFS()), plugin.staged[0])
	must.Eq(t, filepath.Join("/local/csi", AllocSpecificDirName, allocB.ID, "team-b", "data", usage.ToFS()), plugin.targets[1])
	must.Eq(t, filepath.Join(root, AllocSpecificDirName, allocA.ID, "team-a", "data", usage.ToFS()), infoA.Source)
	must.Eq(t, filepath.Join(root, AllocSpecificDirName, allocB.ID, "team-b", "data", usage.ToFS()), infoB.Source)

	// the volume of team-a has no user left once allocA is gone, though the
	// volume of the same ID in team-b is still in use
	must.NoError(t, manager.UnmountVolume(ctx, &UnmountRequest{
		Volume: NewVolumeID(volA.Namespace, volA.ID), RemoteID: volA.RemoteID(), AllocID: allocA.ID, Usage: usage,
	}))
	must.Eq(t, []string{plugin.staged[0]}, plugin.unstaged)

	must.NoError(t, manager.UnmountVolume(ctx, &UnmountRequest{
		Volume: NewVolumeID(volB.Namespace, volB.ID), RemoteID: volB.RemoteID(), AllocID: allocB.ID, Usage: usage,
	}))
	must.Eq(t, plugin.staged, plugin.unstaged)
}

// The directories of a volume are its own, directly below its namespace, whatever its ID is.
func TestVolumeManager_DirectoriesOfVolume(t *testing.T) {
	ci.Parallel(t)
	manager := newVolumeManager(testlog.HCLogger(t), func(*structs.NodeEvent) {}, &csifake.Client{},
		"/root", "/local/csi", true, "i-example")
	usage := &UsageOptions{}

	seen := map[string]string{}
	for _, id := range []string{"data", "group/data", "group", "../b/data", "..", ".", "../..", "/data", "data/", "group%2Fdata"} {
		vol := NewVolumeID("a", id)
		staging := manager.stagingDirForVolume("/root", vol, usage)
		must.Eq(t, filepath.Join("/root", StagingDirName, "a"), filepath.Dir(filepath.Dir(staging)), must.Sprint(id))
		target := manager.targetForVolume("/root", vol, "alloc", usage)
		must.Eq(t, filepath.Join("/root", AllocSpecificDirName, "alloc", "a"), filepath.Dir(filepath.Dir(target)), must.Sprint(id))
		must.Eq(t, "", seen[staging], must.Sprintf("%q has the directory of another volume", id))
		seen[staging] = id
	}
}
