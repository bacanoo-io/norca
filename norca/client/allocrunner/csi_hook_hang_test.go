// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package allocrunner

import (
	"context"
	"testing"
	"time"

	"github.com/shoenig/test/must"

	"github.com/bacanoo-io/norca/norca/ci"
	"github.com/bacanoo-io/norca/norca/client/pluginmanager/csimanager"
	cstructs "github.com/bacanoo-io/norca/norca/client/structs"
	"github.com/bacanoo-io/norca/norca/helper/pointer"
	"github.com/bacanoo-io/norca/norca/helper/testlog"
	"github.com/bacanoo-io/norca/norca/norca/mock"
	"github.com/bacanoo-io/norca/norca/norca/structs"
	"github.com/bacanoo-io/norca/norca/plugins/drivers"
	"github.com/bacanoo-io/norca/norca/testutil"
)

// hangingCSI is a manager whose mounts and unmounts wait for back, or for the end of their
// context.
type hangingCSI struct {
	*csimanager.FakeManager
	*csimanager.FakeVolumeManager
	mounting chan struct{} // gets an entry for each mount
	back     chan struct{}
}

func (h *hangingCSI) ManagerForPlugin(context.Context, string) (csimanager.VolumeManager, error) {
	return hangingVolumes{h.FakeVolumeManager, h}, nil
}

type hangingVolumes struct {
	*csimanager.FakeVolumeManager
	h *hangingCSI
}

func (v hangingVolumes) wait(ctx context.Context) error {
	select {
	case <-v.h.back:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (v hangingVolumes) MountVolume(ctx context.Context, vol *structs.CSIVolume, alloc *structs.Allocation, usage *csimanager.UsageOptions, publish map[string]string) (*csimanager.MountInfo, error) {
	v.h.mounting <- struct{}{}
	if err := v.wait(ctx); err != nil {
		return nil, err
	}
	return v.FakeVolumeManager.MountVolume(ctx, vol, alloc, usage, publish)
}

func (v hangingVolumes) UnmountVolume(ctx context.Context, req *csimanager.UnmountRequest) error {
	if err := v.wait(ctx); err != nil {
		return err
	}
	return v.FakeVolumeManager.UnmountVolume(ctx, req)
}

// hangingHook returns the hook of an allocation with one volume, and the states of the claims it
// releases. inUse makes the first claim fail, as with a volume that another allocation has.
func hangingHook(t *testing.T, ctx context.Context, inUse bool) (*csiHook, *hangingCSI, chan structs.CSIVolumeClaimState) {
	alloc := mock.Alloc()
	alloc.Job.TaskGroups[0].Volumes = map[string]*structs.VolumeRequest{"vol0": {
		Name: "vol0", Type: structs.VolumeTypeCSI, Source: "testvolume0", ReadOnly: true,
		AccessMode:     structs.CSIVolumeAccessModeSingleNodeReader,
		AttachmentMode: structs.CSIVolumeAttachmentModeFilesystem,
		MountOptions:   &structs.CSIMountOptions{},
	}}
	mgr := &hangingCSI{FakeManager: csimanager.NewFakeManager(), FakeVolumeManager: &csimanager.FakeVolumeManager{},
		mounting: make(chan struct{}, 10), back: make(chan struct{})}
	released := make(chan structs.CSIVolumeClaimState, 10)
	rpcer := mockRPCer{alloc: alloc, callCounts: testutil.NewCallCounter(),
		hasExistingClaim: pointer.Of(inUse), schedulable: pointer.Of(true),
		released: func(c *structs.CSIVolumeClaim) { released <- c.State }}
	ar := mockAllocRunner{res: &cstructs.AllocHookResources{},
		caps: &drivers.Capabilities{FSIsolation: drivers.FSIsolationChroot, MountConfigs: drivers.MountConfigSupportAll}}
	hook := newCSIHook(ctx, alloc, testlog.HCLogger(t), mgr, rpcer, ar, ar.res, "secret")
	hook.minBackoffInterval, hook.maxBackoffInterval = time.Millisecond, 10*time.Millisecond
	t.Cleanup(hook.Shutdown)
	return hook, mgr, released
}

func returned(t *testing.T, ch <-chan error) error {
	t.Helper()
	select {
	case err := <-ch:
		return err
	case <-time.After(10 * time.Second):
		t.Fatal("still waiting")
		return nil
	}
}

// The stop of the allocation ends a mount that hangs, as a stop and not as a failure.
func TestCSIHook_MountHangs_Stop(t *testing.T) {
	ci.Parallel(t)
	ctx, stop := context.WithCancel(context.Background())
	defer stop()
	hook, mgr, _ := hangingHook(t, ctx, false)
	prerun := make(chan error, 1)
	go func() { prerun <- hook.Prerun() }()
	<-mgr.mounting
	stop()
	must.ErrorIs(t, returned(t, prerun), context.Canceled)
}

// The same while the volume belongs to another allocation, and the hook waits for it.
func TestCSIHook_ClaimWaits_Stop(t *testing.T) {
	ci.Parallel(t)
	ctx, stop := context.WithCancel(context.Background())
	defer stop()
	hook, _, _ := hangingHook(t, ctx, true)
	hook.minBackoffInterval, hook.maxBackoffInterval = time.Hour, time.Hour
	prerun := make(chan error, 1)
	go func() { prerun <- hook.Prerun() }()
	time.AfterFunc(50*time.Millisecond, stop)
	must.ErrorIs(t, returned(t, prerun), context.Canceled)
}

// A mount that does not end fails the start, and the reason names the volume and the plugin.
func TestCSIHook_MountHangs_Timeout(t *testing.T) {
	ci.Parallel(t)
	hook, _, _ := hangingHook(t, context.Background(), false)
	hook.mountTimeout = 50 * time.Millisecond
	prerun := make(chan error, 1)
	go func() { prerun <- hook.Prerun() }()
	err := returned(t, prerun)
	must.ErrorContains(t, err, `volume "testvolume0" with plugin "plugin-testvolume0" was not mounted within 50ms`)
	must.ErrorIs(t, err, context.DeadlineExceeded)
}

// An unmount that hangs lets the stop go on. The claim is released as unmounted only once the
// volume is.
func TestCSIHook_UnmountHangs(t *testing.T) {
	ci.Parallel(t)
	hook, mgr, released := hangingHook(t, context.Background(), false)
	hook.mountTimeout, hook.unmountTimeout = 50*time.Millisecond, 50*time.Millisecond
	must.Error(t, hook.Prerun())
	postrun := make(chan error, 1)
	go func() { postrun <- hook.Postrun() }()
	must.NoError(t, returned(t, postrun))
	must.Eq(t, structs.CSIVolumeClaimStateUnpublishing, <-released)
	time.Sleep(200 * time.Millisecond) // several attempts in the background
	must.Eq(t, 0, len(released))

	close(mgr.back)
	select {
	case state := <-released:
		must.Eq(t, structs.CSIVolumeClaimStateNodeDetached, state)
	case <-time.After(10 * time.Second):
		t.Fatal("the volume is not released after its unmount")
	}
}
