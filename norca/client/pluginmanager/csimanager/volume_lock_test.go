// Copyright (c) 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package csimanager

import (
	"context"
	"sync"
	"testing"
	"time"

	"github.com/bacanoo-io/norca/norca/ci"
	"github.com/bacanoo-io/norca/norca/helper/testlog"
	"github.com/bacanoo-io/norca/norca/norca/mock"
	"github.com/bacanoo-io/norca/norca/norca/structs"
	"github.com/bacanoo-io/norca/norca/plugins/csi"
	csifake "github.com/bacanoo-io/norca/norca/plugins/csi/fake"
	"github.com/shoenig/test/must"
	"github.com/shoenig/test/wait"
	"google.golang.org/grpc"
)

// slowPublishPlugin is a node plugin whose publish takes a while; it records
// whether the volume is staged and how many requests run at once.
type slowPublishPlugin struct {
	*csifake.Client
	publishing chan struct{} // closed when the first publish starts

	mu          sync.Mutex
	staged      bool
	inFlight    int
	maxInFlight int
	once        sync.Once
}

func (p *slowPublishPlugin) enter() func() {
	p.mu.Lock()
	p.inFlight++
	p.maxInFlight = max(p.maxInFlight, p.inFlight)
	p.mu.Unlock()
	return func() {
		p.mu.Lock()
		p.inFlight--
		p.mu.Unlock()
	}
}

func (p *slowPublishPlugin) NodeStageVolume(context.Context, *csi.NodeStageVolumeRequest, ...grpc.CallOption) error {
	defer p.enter()()
	p.mu.Lock()
	p.staged = true
	p.mu.Unlock()
	return nil
}

func (p *slowPublishPlugin) NodeUnstageVolume(context.Context, string, string, ...grpc.CallOption) error {
	defer p.enter()()
	p.mu.Lock()
	p.staged = false
	p.mu.Unlock()
	return nil
}

func (p *slowPublishPlugin) NodePublishVolume(context.Context, *csi.NodePublishVolumeRequest, ...grpc.CallOption) error {
	defer p.enter()()
	p.once.Do(func() { close(p.publishing) })
	time.Sleep(200 * time.Millisecond)
	return nil
}

func (p *slowPublishPlugin) NodeUnpublishVolume(context.Context, string, string, ...grpc.CallOption) error {
	defer p.enter()()
	return nil
}

// TestVolumeManager_ConcurrentMountUnmount checks that an unmount of a
// volume by one allocation, beside a mount of the same volume by another,
// does not unstage the volume the other allocation is mounting, and that
// the node plugin gets one request at a time for the volume.
func TestVolumeManager_ConcurrentMountUnmount(t *testing.T) {
	if !checkMountSupport() {
		t.Skip("mount point detection not supported for this platform")
	}
	ci.Parallel(t)

	plugin := &slowPublishPlugin{Client: &csifake.Client{}, publishing: make(chan struct{})}
	manager := newVolumeManager(testlog.HCLogger(t), func(*structs.NodeEvent) {}, plugin,
		t.TempDir(), "/local/csi", true, "i-example")
	ctx := context.Background()
	usage := &UsageOptions{
		AttachmentMode: structs.CSIVolumeAttachmentModeFilesystem,
		AccessMode:     structs.CSIVolumeAccessModeMultiNodeMultiWriter,
	}
	vol := &structs.CSIVolume{ID: "data", Namespace: "default", ExternalID: "ext"}
	volID := NewVolumeID(vol.Namespace, vol.ID)
	allocA, allocB := mock.Alloc(), mock.Alloc()

	// allocB has the volume; its first mount is done before the test
	must.NoError(t, manager.claims.add(allocB.ID, volID, usage, vol.RemoteID()))
	plugin.staged = true

	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		_, err := manager.MountVolume(ctx, vol, allocA, usage, nil)
		must.NoError(t, err)
	}()

	<-plugin.publishing
	must.NoError(t, manager.UnmountVolume(ctx, &UnmountRequest{
		Volume: volID, RemoteID: vol.RemoteID(), AllocID: allocB.ID, Usage: usage,
	}))
	wg.Wait()

	plugin.mu.Lock()
	defer plugin.mu.Unlock()
	must.True(t, plugin.staged, must.Sprint("the volume allocA mounted was unstaged"))
	must.Eq(t, 1, plugin.maxInFlight, must.Sprint("node plugin requests for one volume ran at once"))
}

func TestVolumeLocks(t *testing.T) {
	ci.Parallel(t)

	l := newVolumeLocks()
	a, b := NewVolumeID("ns", "a"), NewVolumeID("ns", "b")

	ctx := context.Background()
	unlockA, err := l.lock(ctx, a)
	must.NoError(t, err)
	// another volume is not held up
	unlockB, err := l.lock(ctx, b)
	must.NoError(t, err)
	unlockB()

	// a caller waits no longer than its context lasts, and takes no lock after it
	short, cancel := context.WithTimeout(ctx, 20*time.Millisecond)
	defer cancel()
	_, err = l.lock(short, a)
	must.ErrorIs(t, err, context.DeadlineExceeded)
	for range 50 {
		_, err = l.lock(short, b)
		must.ErrorIs(t, err, context.DeadlineExceeded)
	}

	locked := make(chan struct{})
	go func() {
		unlock, err := l.lock(ctx, a)
		close(locked)
		if err == nil {
			unlock()
		}
	}()
	select {
	case <-locked:
		t.Fatal("the volume was locked twice")
	case <-time.After(50 * time.Millisecond):
	}
	unlockA()
	<-locked

	must.Wait(t, wait.InitialSuccess(wait.BoolFunc(func() bool {
		l.mu.Lock()
		defer l.mu.Unlock()
		return len(l.locks) == 0
	})), must.Sprint("unused locks are dropped"))
}
