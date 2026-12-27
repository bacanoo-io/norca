// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package norca

import (
	"testing"
	"time"

	"github.com/shoenig/test/must"
	"github.com/shoenig/test/wait"

	"github.com/bacanoo-io/norca/norca/ci"
	"github.com/bacanoo-io/norca/norca/norca/structs"
)

// TestDrainer_VolumeReleased drains a node with the job of a CSI node plugin and a service
// that writes to a volume of it. The plugin is stopped once the client has unmounted the
// volume, not when the tasks of the service are dead.
func TestDrainer_VolumeReleased(t *testing.T) {
	ci.Parallel(t)

	for _, tc := range []struct {
		name  string
		spec  structs.DrainSpec
		drain func(*lateServer, structs.DrainSpec)
		wait  func(*lateServer)
	}{
		{name: "drain", drain: (*lateServer).drain},
		{
			// drain_on_shutdown: the client waits until its node does not drain any more
			name: "drain of the client itself",
			spec: structs.DrainSpec{Deadline: time.Hour},
			drain: func(w *lateServer, spec structs.DrainSpec) {
				must.NoError(w.t, w.s.RPC("Node.UpdateDrain", &structs.NodeUpdateDrainRequest{NodeID: w.node.ID,
					DrainStrategy: &structs.DrainStrategy{DrainSpec: spec},
					WriteRequest:  structs.WriteRequest{Region: "global", AuthToken: w.node.SecretID}}, &structs.NodeDrainUpdateResponse{}))
			},
		},
		{
			name: "a new leader", drain: (*lateServer).drain,
			wait: func(w *lateServer) {
				w.s.nodeDrainer.SetEnabled(false, nil)
				w.s.nodeDrainer.SetEnabled(true, w.s.State())
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ci.Parallel(t)
			w := &lateServer{newWaitServer(t)}
			plugin := affJob("plugin")
			plugin.Type = structs.JobTypeSystem
			plugin.TaskGroups[0].ReschedulePolicy, plugin.TaskGroups[0].Migrate = nil, nil
			plugin.TaskGroups[0].Tasks[0].CSIPluginConfig = &structs.TaskCSIPluginConfig{ID: "csi", Type: structs.CSIPluginTypeNode, MountDir: "/csi"}
			owner, _ := w.volumeJobs()
			for _, job := range []*structs.Job{plugin, owner} {
				w.register(job)
				w.placed(job)
				w.client(affLiveAllocs(t, w.s, job)[0].ID, structs.AllocClientStatusRunning)
			}
			pluginID, ownerID := affLiveAllocs(t, w.s, plugin)[0].ID, affLiveAllocs(t, w.s, owner)[0].ID
			w.apply(structs.CSIVolumeClaimRequestType, &structs.CSIVolumeClaimRequest{VolumeID: "data", AllocationID: ownerID, NodeID: w.node.ID,
				Claim: structs.CSIVolumeClaimWrite, AccessMode: structs.CSIVolumeAccessModeSingleNodeWriter,
				AttachmentMode: structs.CSIVolumeAttachmentModeFilesystem, WriteRequest: structs.WriteRequest{Namespace: owner.Namespace}})

			tc.drain(w, tc.spec)
			w.stopped(ownerID)
			w.client(ownerID, structs.AllocClientStatusComplete)

			told := func() (n int) {
				node, err := w.s.State().NodeByID(nil, w.node.ID)
				must.NoError(t, err)
				for _, event := range node.Events {
					if event.Message == structs.NodeDrainEventWaiting {
						n++
					}
				}
				return n
			}
			must.Wait(t, wait.InitialSuccess(wait.BoolFunc(func() bool { return told() > 0 }),
				wait.Timeout(10*time.Second), wait.Gap(20*time.Millisecond)), must.Sprint("the drain does not say that it waits"))
			if tc.wait != nil {
				tc.wait(w)
			}
			must.Wait(t, wait.ContinualSuccess(wait.BoolFunc(func() bool {
				return w.drains() && w.alloc(pluginID).DesiredStatus == structs.AllocDesiredStatusRun
			}), wait.Timeout(1500*time.Millisecond), wait.Gap(20*time.Millisecond)), must.Sprint("the plugin is stopped while the volume is mounted"))
			must.Eq(t, 1, told())

			// The client has unmounted the volume
			must.NoError(t, w.s.RPC("CSIVolume.Unpublish", &structs.CSIVolumeUnpublishRequest{VolumeID: "data",
				Claim:        &structs.CSIVolumeClaim{AllocationID: ownerID, NodeID: w.node.ID, Mode: structs.CSIVolumeClaimWrite, State: structs.CSIVolumeClaimStateNodeDetached},
				WriteRequest: structs.WriteRequest{Region: "global", Namespace: owner.Namespace, AuthToken: w.node.SecretID}},
				&structs.CSIVolumeUnpublishResponse{}))
			w.drained()
			w.stopped(pluginID)
		})
	}
}
