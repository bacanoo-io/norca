// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package norca

import (
	"os"
	"testing"
	"time"

	"github.com/bacanoo-io/norca/norca/ci"
	"github.com/bacanoo-io/norca/norca/norca/mock"
	"github.com/bacanoo-io/norca/norca/norca/structs"
	"github.com/shoenig/test/must"
	"github.com/shoenig/test/wait"
)

// sr6SystemJob returns a system job with one small task, without a network.
func sr6SystemJob() *structs.Job {
	job := mock.SystemJob()
	job.Constraints = nil
	job.TaskGroups[0].Tasks[0].Resources = &structs.Resources{CPU: 100, MemoryMB: 64}
	return job
}

// A system job has no allocation on the only node, which cannot run it. Then one thing
// changes, and the node can. The job runs on all nodes that meet its constraints, so it is
// evaluated again and placed.
func TestSystemJob_NodeCanRunItLater(t *testing.T) {
	ci.Parallel(t)
	change := func(w *waitServer, f func(*structs.Node)) {
		n, err := w.s.State().NodeByID(nil, w.node.ID)
		must.NoError(w.t, err)
		n = n.Copy()
		f(n)
		testRegisterNode(w.t, w.s, n)
	}
	volume := func(w *waitServer) {
		w.apply(structs.CSIVolumeRegisterRequestType, &structs.CSIVolumeRegisterRequest{
			WriteRequest: structs.WriteRequest{Namespace: structs.DefaultNamespace},
			Volumes: []*structs.CSIVolume{{ID: "data", Name: "data", Namespace: structs.DefaultNamespace, PluginID: "csi",
				RequestedCapabilities: []*structs.CSIVolumeCapability{{
					AccessMode: structs.CSIVolumeAccessModeMultiNodeReader, AttachmentMode: structs.CSIVolumeAttachmentModeFilesystem}}}}})
	}
	withVolume := func() *structs.Job {
		job := sr6SystemJob()
		job.TaskGroups[0].Volumes = map[string]*structs.VolumeRequest{"data": {Name: "data", Type: structs.VolumeTypeCSI,
			Source: "data", ReadOnly: true,
			AccessMode: structs.CSIVolumeAccessModeMultiNodeReader, AttachmentMode: structs.CSIVolumeAttachmentModeFilesystem}}
		return job
	}

	for _, tc := range []struct {
		name    string
		finding string // the open finding that the case shows
		waiting func(w *waitServer) *structs.Job
		event   func(w *waitServer)
	}{
		{name: "attribute",
			waiting: func(*waitServer) *structs.Job {
				job := sr6SystemJob()
				job.Constraints = []*structs.Constraint{{LTarget: "${attr.disk}", RTarget: "ssd", Operand: "="}}
				return job
			},
			event: func(w *waitServer) { change(w, func(n *structs.Node) { n.Attributes["disk"] = "ssd" }) }},
		{name: "meta",
			waiting: func(*waitServer) *structs.Job {
				job := sr6SystemJob()
				job.Constraints = []*structs.Constraint{{LTarget: "${meta.role}", RTarget: "web", Operand: "="}}
				return job
			},
			event: func(w *waitServer) { change(w, func(n *structs.Node) { n.Meta["role"] = "web" }) }},
		{name: "driver healthy",
			waiting: func(w *waitServer) *structs.Job {
				change(w, func(n *structs.Node) { n.Drivers["exec"].Healthy = false })
				return sr6SystemJob()
			},
			event: func(w *waitServer) { change(w, func(n *structs.Node) { n.Drivers["exec"].Healthy = true }) }},
		{name: "host volume",
			waiting: func(*waitServer) *structs.Job {
				job := sr6SystemJob()
				job.TaskGroups[0].Volumes = map[string]*structs.VolumeRequest{"disk": {Name: "disk", Type: structs.VolumeTypeHost, Source: "disk"}}
				return job
			},
			event: func(w *waitServer) {
				change(w, func(n *structs.Node) {
					n.HostVolumes = map[string]*structs.ClientHostVolumeConfig{"disk": {Name: "disk", Path: "/disk"}}
				})
			}},
		{name: "datacenter",
			waiting: func(*waitServer) *structs.Job { job := sr6SystemJob(); job.Datacenters = []string{"dc7"}; return job },
			event:   func(w *waitServer) { change(w, func(n *structs.Node) { n.Datacenter = "dc7" }) }},
		{name: "size of the node",
			waiting: func(*waitServer) *structs.Job {
				job := sr6SystemJob()
				job.TaskGroups[0].Tasks[0].Resources.MemoryMB = 9000 // of 8192 - 256 MiB
				return job
			},
			event: func(w *waitServer) {
				change(w, func(n *structs.Node) { n.NodeResources.Memory.MemoryMB = 16384 })
			}},
		{name: "node pool", finding: "SR6-007",
			waiting: func(w *waitServer) *structs.Job {
				w.apply(structs.NodePoolUpsertRequestType, &structs.NodePoolUpsertRequest{NodePools: []*structs.NodePool{{Name: "gpu"}}})
				job := sr6SystemJob()
				job.NodePool = "gpu"
				return job
			},
			event: func(w *waitServer) { change(w, func(n *structs.Node) { n.NodePool = "gpu" }) }},
		{name: "CSI volume registered", finding: "SR6-008",
			waiting: func(*waitServer) *structs.Job { return withVolume() },
			event:   volume},
		{name: "CSI node plugin healthy", finding: "SR6-008",
			waiting: func(w *waitServer) *structs.Job {
				volume(w)
				change(w, func(n *structs.Node) { n.CSINodePlugins["csi"].Healthy = false })
				return withVolume()
			},
			event: func(w *waitServer) { change(w, func(n *structs.Node) { n.CSINodePlugins["csi"].Healthy = true }) }},
		{name: "network policy deleted", finding: "SR6-008",
			waiting: func(w *waitServer) *structs.Job {
				w.apply(structs.NetworkPolicyUpsertRequestType, &structs.NetworkPolicyUpsertRequest{NetworkPolicies: []*structs.NetworkPolicy{{
					Name: "deny", Namespace: structs.DefaultNamespace, Selector: map[string]string{"app": "web"},
					DefaultDeny: []string{"ingress"}, Enforcement: structs.NetworkPolicyEnforcementRequired}}})
				job := sr6SystemJob()
				job.Meta = map[string]string{"app": "web"}
				return job
			},
			event: func(w *waitServer) {
				w.apply(structs.NetworkPolicyDeleteRequestType, &structs.NetworkPolicyDeleteRequest{
					Names: []string{"deny"}, WriteRequest: structs.WriteRequest{Namespace: structs.DefaultNamespace}})
			}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if tc.finding != "" && os.Getenv("NORCA_REVIEW_RED") == "" {
				t.Skip("open finding " + tc.finding)
			}
			w := newWaitServer(t)
			job := tc.waiting(w)
			w.register(job)
			w.settled(job)
			must.Len(t, 0, affLiveAllocs(t, w.s, job))
			tc.event(w)
			w.placed(job)
		})
	}
}

// The agent of a node starts again with another node pool. The system job of the old pool
// does not run on it any more.
func TestSystemJob_NodeLeavesPool(t *testing.T) {
	ci.Parallel(t)
	if os.Getenv("NORCA_REVIEW_RED") == "" {
		t.Skip("open finding SR6-007")
	}
	w := newWaitServer(t)
	job := sr6SystemJob()
	w.register(job)
	w.placed(job)
	n := w.node.Copy()
	n.NodePool = "gpu"
	testRegisterNode(t, w.s, n)
	must.Wait(t, wait.InitialSuccess(wait.BoolFunc(func() bool { return len(affLiveAllocs(t, w.s, job)) == 0 }),
		wait.Timeout(5*time.Second), wait.Gap(20*time.Millisecond)), must.Sprint("the job still runs outside its pool"))
}

// An allocation of a system job is stopped with `norca alloc stop`. Its documentation:
// "When the allocation has been shut down, it is rescheduled."
func TestSystemJob_StoppedAllocIsReplaced(t *testing.T) {
	ci.Parallel(t)
	for _, tc := range []struct{ name, finding string }{{"service", ""}, {"system", "SR6-009"}} {
		t.Run(tc.name, func(t *testing.T) {
			if tc.finding != "" && os.Getenv("NORCA_REVIEW_RED") == "" {
				t.Skip("open finding " + tc.finding)
			}
			w := newWaitServer(t)
			job := sr6SystemJob()
			if tc.name == "service" {
				job = affJob("web")
			}
			w.register(job)
			w.placed(job)
			first := affLiveAllocs(t, w.s, job)[0]
			var resp structs.AllocStopResponse
			must.NoError(t, w.s.RPC("Alloc.Stop", &structs.AllocStopRequest{AllocID: first.ID,
				WriteRequest: structs.WriteRequest{Region: "global", Namespace: job.Namespace}}, &resp))
			stopped := func() bool {
				a, err := w.s.State().AllocByID(nil, first.ID)
				must.NoError(t, err)
				return a.ServerTerminalStatus()
			}
			must.Wait(t, wait.InitialSuccess(wait.BoolFunc(stopped), wait.Timeout(5*time.Second), wait.Gap(20*time.Millisecond)))
			// The client reports the end
			ended := first.Copy()
			ended.ClientStatus = structs.AllocClientStatusComplete
			must.NoError(t, w.s.RPC("Node.UpdateAlloc", &structs.AllocUpdateRequest{Alloc: []*structs.Allocation{ended},
				WriteRequest: structs.WriteRequest{Region: "global", AuthToken: w.node.SecretID}}, &structs.GenericResponse{}))
			w.placed(job)
		})
	}
}

// A sysbatch job runs "on all clients that meet the job's constraints", scheduled "similarly
// to the system scheduler", which is invoked when a client joins.
func TestSysBatchJob_NewNode(t *testing.T) {
	ci.Parallel(t)
	if os.Getenv("NORCA_REVIEW_RED") == "" {
		t.Skip("open finding SR6-015")
	}
	w := newWaitServer(t)
	job := sr6SystemJob()
	job.Type = structs.JobTypeSysBatch
	job.TaskGroups[0].ReschedulePolicy = structs.DefaultBatchJobReschedulePolicy.Copy()
	w.register(job)
	w.placed(job)
	n := mock.Node()
	n.Status = structs.NodeStatusReady
	testRegisterNode(t, w.s, n)
	must.Wait(t, wait.InitialSuccess(wait.BoolFunc(func() bool { return len(affLiveAllocs(t, w.s, job)) == 2 }),
		wait.Timeout(5*time.Second), wait.Gap(20*time.Millisecond)), must.Sprint("the job does not run on the new node"))
}
