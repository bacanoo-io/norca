// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package scheduler

import (
	"fmt"
	"testing"

	"github.com/shoenig/test/must"

	"github.com/bacanoo-io/norca/norca/ci"
	"github.com/bacanoo-io/norca/norca/norca/structs"
)

// sr6CSIPlugin gives a node the plugin csi for so many volumes.
func (c *sr6Cluster) sr6CSIPlugin(i int, maxVolumes int64) {
	node := c.nodes[i].Copy()
	node.CSINodePlugins = map[string]*structs.CSIInfo{"csi": {PluginID: "csi", Healthy: true,
		NodeInfo: &structs.CSINodeInfo{ID: node.ID, MaxVolumes: maxVolumes}}}
	must.NoError(c.t, c.State.UpsertNode(structs.MsgTypeTestSetup, c.NextIndex(), node))
	c.nodes[i] = node
}

func (c *sr6Cluster) sr6CSIVolume(id string, mode structs.CSIVolumeAccessMode) {
	must.NoError(c.t, c.State.UpsertCSIVolume(c.NextIndex(), []*structs.CSIVolume{{ID: id, Name: id,
		Namespace: structs.DefaultNamespace, PluginID: "csi", RequestedCapabilities: []*structs.CSIVolumeCapability{{
			AccessMode: mode, AttachmentMode: structs.CSIVolumeAttachmentModeFilesystem}}}}))
}

func withVolume(id string, mode structs.CSIVolumeAccessMode, readOnly bool) func(*structs.Job) {
	return func(job *structs.Job) {
		job.TaskGroups[0].Volumes = map[string]*structs.VolumeRequest{id: {Name: id, Type: structs.VolumeTypeCSI,
			Source: id, ReadOnly: readOnly, AccessMode: mode, AttachmentMode: structs.CSIVolumeAttachmentModeFilesystem}}
	}
}

// A system job waits for a node when what is in its way is no property of the node: it is
// queued there, and one evaluation is blocked. All nodes are of one computed class.
func TestSystemSched_RefusedForNow(t *testing.T) {
	ci.Parallel(t)
	const nodes = 3
	plugin := func(c *sr6Cluster, maxVolumes int64) {
		for i := range c.nodes {
			c.sr6CSIPlugin(i, maxVolumes)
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
			c.sr6CSIVolume("data", writer)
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
			c.sr6CSIVolume("a", reader)
			c.sr6CSIVolume("data", reader)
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
		{"no node has the plugin", func(c *sr6Cluster) { c.sr6CSIVolume("data", reader) }, withVolume("data", reader, true), 0},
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

// The job waits also when one node has no room and another is refused by something else, in
// whatever order the evaluation looks at them: both reasons are there, and job plan counts
// each node as one that gets an allocation.
func TestSystemSched_WaitsForTwoReasons(t *testing.T) {
	ci.Parallel(t)
	const reader = structs.CSIVolumeAccessModeMultiNodeReader
	for range 10 { // the order of the nodes is another one each time
		c := newSR6Cluster(t, 3)
		c.sr6CSIVolume("data", reader)
		for i := range c.nodes {
			c.sr6CSIPlugin(i, []int64{0, 10, 10}[i])
		}
		full := sr6Job(structs.JobTypeSystem, "web")
		full.Priority = 100
		c.register(full)
		must.NoError(t, c.State.UpsertAllocs(structs.MsgTypeTestSetup, c.NextIndex(), []*structs.Allocation{
			affinityAlloc(full, c.nodes[1], 0, 3800), affinityAlloc(full, c.nodes[2], 0, 3800)}))
		job := sr6Change(sr6Job(structs.JobTypeSystem, "web"), withVolume("data", reader, true))
		cpu := job.TaskGroups[0].Tasks[0].Resources.CPU
		c.register(job)
		_, eval := c.evaluate(job, structs.EvalTriggerJobRegister, true)
		must.Eq(t, 3, eval.QueuedAllocations["web"])
		must.Eq(t, uint64(3), c.Plans[0].Annotations.DesiredTGUpdates["web"].Place)
		must.Len(t, 1, c.CreateEvals)
		must.Eq(t, structs.EvalStatusBlocked, c.CreateEvals[0].Status)
		for _, failed := range []*structs.AllocMetric{c.CreateEvals[0].FailedTGAllocs["web"], eval.FailedTGAllocs["web"]} {
			must.NotNil(t, failed)
			must.Eq(t, 1, failed.ConstraintFiltered[fmt.Sprintf(FilterConstraintCSIPluginMaxVolumesTemplate, "csi", c.nodes[0].ID)])
			must.Eq(t, 2, failed.NodesExhausted)
			must.Eq(t, 2, failed.CoalescedFailures)
			// What is refused is not short of CPU: the gauges of the blocked evaluations
			// come from this
			short := 0
			for _, r := range failed.ResourcesExhausted {
				short += r.CPU
			}
			must.Eq(t, 2*cpu, short)
		}
	}
}
