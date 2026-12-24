// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package autoscaler

import (
	"testing"

	"github.com/bacanoo-io/norca/norca/ci"
	"github.com/bacanoo-io/norca/norca/norca/structs"
	"github.com/shoenig/test/must"
)

// The nodes have 8000 MB, and the work asks for 6000. A system job of 3000 MB leaves too
// little on a new node when it is sure to run there.
func TestSystemWork(t *testing.T) {
	ci.Parallel(t)
	constraint := func(target, value string) func(*structs.Job) {
		return func(job *structs.Job) {
			job.Constraints = []*structs.Constraint{{LTarget: target, RTarget: value, Operand: "="}}
		}
	}
	devices := func(job *structs.Job) {
		job.TaskGroups[0].Tasks[0].Resources.Devices = structs.ResourceDevices{{Name: "gpu", Count: 1}}
	}
	network := func(mode string) func(*structs.Job) {
		return func(job *structs.Job) { job.TaskGroups[0].Networks = structs.Networks{{Mode: mode}} }
	}
	volume := func(kind string, isPerAlloc bool) func(*structs.Job) {
		return func(job *structs.Job) {
			job.TaskGroups[0].Volumes = map[string]*structs.VolumeRequest{"v": {Name: "v", Type: kind, Source: "v", PerAlloc: isPerAlloc}}
		}
	}
	for _, tc := range []struct {
		name  string
		setup func(*structs.Job)
		want  int64 // the scale: 1, or 2 with a node for the work
	}{
		{name: "it runs on each node", want: 1},
		{name: "another datacenter", want: 2, setup: func(job *structs.Job) { job.Datacenters = []string{"dc-b"} }},
		{name: "a pattern of datacenters", want: 1, setup: func(job *structs.Job) { job.Datacenters = []string{"dc-*"} }},
		{name: "any pool", want: 1, setup: func(job *structs.Job) { job.NodePool = structs.NodePoolAll }},
		{name: "another pool", want: 2, setup: func(job *structs.Job) { job.NodePool = structs.NodePoolDefault }},
		{name: "another class", want: 2, setup: constraint("${node.class}", "big")},
		{name: "an attribute that the nodes have", want: 1, setup: constraint("${attr.kernel.name}", "linux")},
		{name: "an attribute that they have not", want: 2, setup: constraint("${attr.kernel.name}", "darwin")},
		{name: "one node by its name", want: 2, setup: constraint("${node.unique.name}", "n0")},
		{name: "a driver they have not", want: 2, setup: func(job *structs.Job) { job.TaskGroups[0].Tasks[0].Driver = "qemu" }},
		{name: "a device they have not", want: 2, setup: devices},
		{name: "a network they have not", want: 2, setup: network("cni/mesh")},
		{name: "the network of the node", want: 1, setup: network("host")},
		{name: "a host volume they have not", want: 2, setup: volume(structs.VolumeTypeHost, false)},
		{name: "a volume for each allocation", want: 2, setup: volume(structs.VolumeTypeHost, true)},
		{name: "a volume of a plugin", want: 2, setup: volume(structs.VolumeTypeCSI, false)},
		{name: "stopped", want: 2, setup: func(job *structs.Job) { job.Stop = true }},
		{name: "no count", want: 2, setup: func(job *structs.Job) { job.TaskGroups[0].Count = 0 }},
		{name: "sysbatch", want: 2, setup: func(job *structs.Job) { job.Type = structs.JobTypeSysBatch }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h, objects, _ := demandHarness(t, []testGroup{{name: "workers-a", dc: "dc-a"}}, bigWork(1, "dc-a"))
			c := newMoveCluster(t, h, 1)
			c.run("agent", 3000, func(job *structs.Job) {
				job.Type, job.TaskGroups[0].Count = structs.JobTypeSystem, 1
				if tc.setup != nil {
					tc.setup(job)
				}
			})
			must.Eq(t, tc.want, (&raisedCluster{t: t, h: h, objects: objects}).looks(1))
		})
	}
}
