// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package scheduler

import (
	"testing"

	"github.com/shoenig/test/must"

	"github.com/bacanoo-io/norca/norca/ci"
	"github.com/bacanoo-io/norca/norca/norca/structs"
)

// A system job waits for a node when what is in its way is no property of the node: it is
// queued there, and one evaluation is blocked. All nodes are of one computed class.
func TestSystemSched_RefusedForNow(t *testing.T) {
	ci.Parallel(t)
	const nodes = 3
	volume := func(c *sr6Cluster, id string, mode structs.CSIVolumeAccessMode) {
		must.NoError(c.t, c.State.UpsertCSIVolume(c.NextIndex(), []*structs.CSIVolume{{ID: id, Name: id,
			Namespace: structs.DefaultNamespace, PluginID: "csi", RequestedCapabilities: []*structs.CSIVolumeCapability{{
				AccessMode: mode, AttachmentMode: structs.CSIVolumeAttachmentModeFilesystem}}}}))
	}
	withVolume := func(id string, mode structs.CSIVolumeAccessMode, readOnly bool) func(*structs.Job) {
		return func(job *structs.Job) {
			job.TaskGroups[0].Volumes = map[string]*structs.VolumeRequest{id: {Name: id, Type: structs.VolumeTypeCSI,
				Source: id, ReadOnly: readOnly, AccessMode: mode, AttachmentMode: structs.CSIVolumeAttachmentModeFilesystem}}
		}
	}
	plugin := func(c *sr6Cluster, maxVolumes int64) {
		for i, node := range c.nodes {
			node = node.Copy()
			node.CSINodePlugins = map[string]*structs.CSIInfo{"csi": {PluginID: "csi", Healthy: true,
				NodeInfo: &structs.CSINodeInfo{ID: node.ID, MaxVolumes: maxVolumes}}}
			must.NoError(c.t, c.State.UpsertNode(structs.MsgTypeTestSetup, c.NextIndex(), node))
			c.nodes[i] = node
		}
	}
	const reader, writer = structs.CSIVolumeAccessModeMultiNodeReader, structs.CSIVolumeAccessModeMultiNodeSingleWriter

	for _, tc := range []struct {
		name   string
		setup  func(c *sr6Cluster)
		change func(job *structs.Job)
		queued int
	}{
		{"the volume is not registered", func(c *sr6Cluster) { plugin(c, 10) }, withVolume("data", reader, true), nodes},
		{"the volume is in use", func(c *sr6Cluster) {
			plugin(c, 10)
			volume(c, "data", writer)
			other := sr6Job(structs.JobTypeSystem, "db")
			c.register(other)
			c.evaluate(other, structs.EvalTriggerJobRegister, false)
			holder := c.live(other)[c.nodes[0].ID][0]
			must.NoError(c.t, c.State.CSIVolumeClaim(c.NextIndex(), structs.DefaultNamespace, "data", &structs.CSIVolumeClaim{
				AllocationID: holder.ID, NodeID: holder.NodeID, Mode: structs.CSIVolumeClaimWrite, AccessMode: writer,
				AttachmentMode: structs.CSIVolumeAttachmentModeFilesystem, State: structs.CSIVolumeClaimStateTaken}))
		}, withVolume("data", writer, false), nodes},
		{"the node has its largest number of volumes", func(c *sr6Cluster) {
			plugin(c, 1)
			volume(c, "a", reader)
			volume(c, "data", reader)
			other := sr6Change(sr6Job(structs.JobTypeSystem, "db"), withVolume("a", reader, true))
			c.register(other)
			c.evaluate(other, structs.EvalTriggerJobRegister, false)
			must.MapLen(c.t, nodes, c.live(other))
		}, withVolume("data", reader, true), nodes},
		{"a network policy", func(c *sr6Cluster) {
			must.NoError(c.t, c.State.UpsertNetworkPolicies(structs.MsgTypeTestSetup, c.NextIndex(), []*structs.NetworkPolicy{{
				Name: "deny", Namespace: structs.DefaultNamespace, Selector: map[string]string{"app": "web"},
				DefaultDeny: []string{"ingress"}, Enforcement: structs.NetworkPolicyEnforcementRequired}}))
		}, func(job *structs.Job) { job.Meta = map[string]string{"app": "web"} }, nodes},
		{"no node has the plugin", func(c *sr6Cluster) { volume(c, "data", reader) }, withVolume("data", reader, true), 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Run("new job", func(t *testing.T) {
				c := newSR6Cluster(t, nodes)
				tc.setup(c)
				job := sr6Change(sr6Job(structs.JobTypeSystem, "web"), tc.change)
				c.register(job)
				created := len(c.CreateEvals)
				_, eval := c.evaluate(job, structs.EvalTriggerJobRegister, false)
				must.MapEmpty(t, c.live(job))
				must.Eq(t, tc.queued, eval.QueuedAllocations["web"])
				must.Eq(t, tc.queued > 0, len(c.CreateEvals) > created, must.Sprint("an evaluation is blocked"))
			})
			t.Run("new version", func(t *testing.T) {
				c := newSR6Cluster(t, nodes)
				tc.setup(c)
				job := sr6Job(structs.JobTypeSystem, "web")
				c.register(job)
				c.evaluate(job, structs.EvalTriggerJobRegister, false)
				must.MapLen(t, nodes, c.live(job))
				next := sr6Change(job, tc.change)
				c.register(next)
				created := len(c.CreateEvals)
				_, eval := c.evaluate(next, structs.EvalTriggerJobRegister, false)
				must.MapLen(t, tc.queued, c.live(next), must.Sprint("the old ones run while the new ones wait"))
				must.Eq(t, tc.queued, eval.QueuedAllocations["web"])
				must.Eq(t, tc.queued > 0, len(c.CreateEvals) > created, must.Sprint("an evaluation is blocked"))
			})
		})
	}
}

// job plan counts each node that waits as one that gets an allocation, also when one has no
// room and another is refused by a rule, in whatever order the evaluation looks at them.
func TestSystemSched_PlanCountsNodesThatWait(t *testing.T) {
	ci.Parallel(t)
	for range 10 { // the order of the nodes is another one each time
		c := newSR6Cluster(t, 2)
		other := sr6Job(structs.JobTypeSystem, "web")
		other.Meta = map[string]string{"app": "other"}
		c.register(other)
		full := sr6Job(structs.JobTypeSystem, "web")
		full.Priority = 100
		c.register(full)
		must.NoError(t, c.State.UpsertAllocs(structs.MsgTypeTestSetup, c.NextIndex(), []*structs.Allocation{
			affinityAlloc(other, c.nodes[0], 0, 100), affinityAlloc(full, c.nodes[1], 0, 3800),
		}))
		job := sr6Job(structs.JobTypeSystem, "web")
		job.TaskGroups[0].Separate = []*structs.AllocAffinity{{Selector: map[string]string{"app": "other"}, Scope: "${node.unique.id}", Required: true}}
		c.register(job)
		_, eval := c.evaluate(job, structs.EvalTriggerJobRegister, true)
		must.Eq(t, 2, eval.QueuedAllocations["web"])
		must.Eq(t, uint64(2), c.Plans[0].Annotations.DesiredTGUpdates["web"].Place)
	}
}
