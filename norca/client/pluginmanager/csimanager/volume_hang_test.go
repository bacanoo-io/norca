// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package csimanager

import (
	"context"
	"os"
	"testing"
	"time"

	"github.com/shoenig/test/must"
	"google.golang.org/grpc"
	"google.golang.org/grpc/status"

	"github.com/bacanoo-io/norca/norca/ci"
	"github.com/bacanoo-io/norca/norca/helper/testlog"
	"github.com/bacanoo-io/norca/norca/norca/mock"
	"github.com/bacanoo-io/norca/norca/norca/structs"
	"github.com/bacanoo-io/norca/norca/plugins/csi"
	csifake "github.com/bacanoo-io/norca/norca/plugins/csi/fake"
)

// hangingPlugin does not answer a publish or an unpublish.
type hangingPlugin struct {
	*csifake.Client
	called  chan struct{} // gets an entry for each call
	release chan struct{} // when set, the calls end with it and not with their context
}

func newHangingPlugin() *hangingPlugin {
	return &hangingPlugin{Client: &csifake.Client{}, called: make(chan struct{}, 10)}
}

func (p *hangingPlugin) hang(ctx context.Context) error {
	p.called <- struct{}{}
	if p.release != nil {
		<-p.release
		return nil
	}
	<-ctx.Done()
	return status.FromContextError(ctx.Err()).Err()
}

func (p *hangingPlugin) NodePublishVolume(ctx context.Context, _ *csi.NodePublishVolumeRequest, _ ...grpc.CallOption) error {
	return p.hang(ctx)
}

func (p *hangingPlugin) NodeUnpublishVolume(ctx context.Context, _, _ string, _ ...grpc.CallOption) error {
	return p.hang(ctx)
}

var hangUsage = &UsageOptions{
	AttachmentMode: structs.CSIVolumeAttachmentModeFilesystem,
	AccessMode:     structs.CSIVolumeAccessModeMultiNodeMultiWriter,
}

func hangVolume() (*structs.CSIVolume, *UnmountRequest) {
	vol := &structs.CSIVolume{ID: "data", Namespace: "default", ExternalID: "ext"}
	return vol, &UnmountRequest{Volume: NewVolumeID("default", "data"), RemoteID: "ext", AllocID: "other", Usage: hangUsage}
}

func within(d time.Duration) (context.Context, context.CancelFunc) {
	return context.WithTimeout(context.Background(), d)
}

// While the plugin does not answer a mount, another request for the volume waits for as long as
// its own limit, and the mount ends when its caller gives up.
func TestVolumeManager_MountHangs(t *testing.T) {
	if !checkMountSupport() {
		t.Skip("mount point detection not supported for this platform")
	}
	ci.Parallel(t)
	plugin := newHangingPlugin()
	manager := newVolumeManager(testlog.HCLogger(t), func(*structs.NodeEvent) {}, plugin, t.TempDir(), "/local/csi", false, "i")
	vol, unmount := hangVolume()

	mountCtx, stop := context.WithCancel(context.Background())
	mounted := make(chan error, 1)
	go func() {
		_, err := manager.MountVolume(mountCtx, vol, mock.Alloc(), hangUsage, nil)
		mounted <- err
	}()
	<-plugin.called

	ctx, cancel := within(100 * time.Millisecond)
	defer cancel()
	start := time.Now()
	must.ErrorIs(t, manager.UnmountVolume(ctx, unmount), context.DeadlineExceeded)
	must.Less(t, abandonAfter, time.Since(start))

	stop()
	select {
	case err := <-mounted:
		must.Error(t, err)
	case <-time.After(abandonAfter):
		t.Fatal("the mount goes on after its caller has gone")
	}
}

// An unmount without an answer is no unmount, also when the target path is an empty directory.
func TestVolumeManager_UnmountHangs(t *testing.T) {
	ci.Parallel(t)
	plugin := newHangingPlugin()
	manager := newVolumeManager(testlog.HCLogger(t), func(*structs.NodeEvent) {}, plugin, t.TempDir(), "/local/csi", false, "i")
	_, unmount := hangVolume()
	target := manager.targetForVolume(manager.mountRoot, unmount.Volume, unmount.AllocID, hangUsage)
	must.NoError(t, os.MkdirAll(target, 0o700))

	ctx, cancel := within(100 * time.Millisecond)
	defer cancel()
	must.Error(t, manager.UnmountVolume(ctx, unmount))
	must.DirExists(t, target)
}

// An operation that not even the end of its context ends, as with a system call on a dead mount,
// lets its caller go. Until it has ended, nothing else is done with the volume.
func TestVolumeManager_OperationStuck(t *testing.T) {
	ci.Parallel(t)
	plugin := newHangingPlugin()
	plugin.release = make(chan struct{})
	manager := newVolumeManager(testlog.HCLogger(t), func(*structs.NodeEvent) {}, plugin, t.TempDir(), "/local/csi", false, "i")
	_, unmount := hangVolume()

	for range 2 {
		ctx, cancel := within(50 * time.Millisecond)
		must.ErrorIs(t, manager.UnmountVolume(ctx, unmount), context.DeadlineExceeded)
		cancel()
	}
	must.Eq(t, 1, len(plugin.called), must.Sprint("the plugin got a second request for the volume"))

	close(plugin.release)
	ctx, cancel := within(10 * time.Second)
	defer cancel()
	must.NoError(t, manager.UnmountVolume(ctx, unmount))
}
