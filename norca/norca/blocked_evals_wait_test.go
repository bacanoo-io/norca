// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package norca

import (
	"fmt"
	"maps"
	"math/rand"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/bacanoo-io/norca/norca/ci"
	"github.com/bacanoo-io/norca/norca/helper/pointer"
	"github.com/bacanoo-io/norca/norca/norca/mock"
	"github.com/bacanoo-io/norca/norca/norca/structs"
	"github.com/bacanoo-io/norca/norca/scheduler"
	"github.com/bacanoo-io/norca/norca/testutil"
	"github.com/shoenig/test/must"
	"github.com/shoenig/test/wait"
)

// waitServer is a server with one node, which runs the CSI plugin "csi", and
// helpers to register a job, to wait until it waits, and until it is placed.
type waitServer struct {
	t    *testing.T
	s    *Server
	node *structs.Node
}

func newWaitServer(t *testing.T) *waitServer {
	s, cleanup := TestServer(t, nil)
	t.Cleanup(cleanup)
	testutil.WaitForLeader(t, s.RPC)

	node := mock.Node()
	node.CSINodePlugins = map[string]*structs.CSIInfo{
		"csi": {PluginID: "csi", Healthy: true, NodeInfo: &structs.CSINodeInfo{MaxVolumes: 10}},
	}
	must.NoError(t, node.ComputeClass())
	testRegisterNode(t, s, node)
	return &waitServer{t: t, s: s, node: node}
}

func (w *waitServer) apply(kind structs.MessageType, req any) {
	w.t.Helper()
	resp, _, err := w.s.raftApply(kind, req)
	must.NoError(w.t, err)
	if err, ok := resp.(error); ok {
		must.NoError(w.t, err)
	}
}

func (w *waitServer) register(job *structs.Job) {
	w.t.Helper()
	req := &structs.JobRegisterRequest{Job: job, WriteRequest: structs.WriteRequest{Region: "global", Namespace: job.Namespace}}
	must.NoError(w.t, w.s.RPC("Job.Register", req, &structs.JobRegisterResponse{}))
}

// settled waits until no evaluation of the job is pending.
func (w *waitServer) settled(job *structs.Job) {
	w.t.Helper()
	must.Wait(w.t, wait.InitialSuccess(
		wait.BoolFunc(func() bool {
			evals, err := w.s.State().EvalsByJob(nil, job.Namespace, job.ID)
			must.NoError(w.t, err)
			return len(evals) > 0 && !slices.ContainsFunc(evals, func(e *structs.Evaluation) bool { return e.Status == structs.EvalStatusPending })
		}),
		wait.Timeout(10*time.Second), wait.Gap(20*time.Millisecond)))
}

func (w *waitServer) blocked() {
	w.t.Helper()
	must.Wait(w.t, wait.InitialSuccess(
		wait.BoolFunc(func() bool { return w.s.blockedEvals.Stats().TotalBlocked == 1 }),
		wait.Timeout(10*time.Second), wait.Gap(20*time.Millisecond)))
}

// sleepsOn asserts that the write does not wake the evaluation that waits. One
// that was woken blocks again as another object.
func (w *waitServer) sleepsOn(write func()) {
	w.t.Helper()
	before := w.s.blockedEvals.Evals()
	must.Len(w.t, 1, before)
	write()
	time.Sleep(200 * time.Millisecond)
	after := w.s.blockedEvals.Evals()
	must.Len(w.t, 1, after)
	must.True(w.t, before[0] == after[0], must.Sprint("the evaluation was woken"))
}

// whileOff makes the change while no tracker is on, as around a change of the leader,
// and restores the evaluations.
func (w *waitServer) whileOff(change func()) {
	w.t.Helper()
	w.s.blockedEvals.SetEnabled(false)
	change()
	w.s.blockedEvals.SetEnabled(true)
	must.NoError(w.t, w.s.restoreEvals())
}

func (w *waitServer) placed(job *structs.Job) {
	w.t.Helper()
	must.Wait(w.t, wait.InitialSuccess(
		wait.BoolFunc(func() bool { return len(affLiveAllocs(w.t, w.s, job)) == 1 }),
		wait.Timeout(10*time.Second), wait.Gap(20*time.Millisecond)),
		must.Sprint("the job still waits"))
}

// setConfig changes the scheduler configuration.
func (w *waitServer) setConfig(change func(*structs.SchedulerConfiguration)) {
	w.t.Helper()
	_, config, err := w.s.State().SchedulerConfig()
	must.NoError(w.t, err)
	config = config.Copy()
	change(config)
	req := &structs.SchedulerSetConfigRequest{Config: *config, WriteRequest: structs.WriteRequest{Region: "global"}}
	must.NoError(w.t, w.s.RPC("Operator.SchedulerSetConfiguration", req, &structs.SchedulerSetConfigurationResponse{}))
}

// volumeJobs registers a volume with one writer, and returns two jobs that write to it.
func (w *waitServer) volumeJobs() (*structs.Job, *structs.Job) {
	w.t.Helper()
	vol := &structs.CSIVolume{ID: "data", Name: "data", Namespace: structs.DefaultNamespace, PluginID: "csi",
		RequestedCapabilities: []*structs.CSIVolumeCapability{{
			AccessMode: structs.CSIVolumeAccessModeSingleNodeWriter, AttachmentMode: structs.CSIVolumeAttachmentModeFilesystem}}}
	w.apply(structs.CSIVolumeRegisterRequestType, &structs.CSIVolumeRegisterRequest{
		Volumes: []*structs.CSIVolume{vol}, WriteRequest: structs.WriteRequest{Namespace: vol.Namespace}})

	withVolume := func(app string) *structs.Job {
		job := affJob(app)
		job.TaskGroups[0].Volumes = map[string]*structs.VolumeRequest{"data": {Name: "data", Type: structs.VolumeTypeCSI, Source: "data",
			AccessMode: structs.CSIVolumeAccessModeSingleNodeWriter, AttachmentMode: structs.CSIVolumeAttachmentModeFilesystem}}
		return job
	}
	return withVolume("owner"), withVolume("waiting")
}

// volumeWaiter registers a job that waits for a volume with one writer, and returns
// it and the claim that is in its way.
func (w *waitServer) volumeWaiter() (*structs.Job, structs.CSIVolumeClaimRequest) {
	w.t.Helper()
	owner, waiting := w.volumeJobs()
	w.register(owner)
	w.placed(owner)
	alloc := affLiveAllocs(w.t, w.s, owner)[0]
	claim := structs.CSIVolumeClaimRequest{VolumeID: "data", AllocationID: alloc.ID, NodeID: w.node.ID,
		Claim: structs.CSIVolumeClaimWrite, AccessMode: structs.CSIVolumeAccessModeSingleNodeWriter,
		AttachmentMode: structs.CSIVolumeAttachmentModeFilesystem, WriteRequest: structs.WriteRequest{Namespace: owner.Namespace}}
	w.apply(structs.CSIVolumeClaimRequestType, &claim)
	// Its tasks start after the claim. Before that it would claim the volume again.
	running := alloc.Copy()
	running.ClientStatus = structs.AllocClientStatusRunning
	w.apply(structs.AllocClientUpdateRequestType, &structs.AllocUpdateRequest{Alloc: []*structs.Allocation{running}})
	w.register(waiting)
	w.blocked()
	return waiting, claim
}

// Some nodes cannot enforce a required network policy, and the others take only one of the two
// allocations. The second one is placed when the policy is deleted: the evaluation still has to know
// that it waits for that, after the first placement has marked the class of the nodes.
func TestBlockedEvals_WokenByPolicyDelete(t *testing.T) {
	ci.Parallel(t)
	for name, tc := range map[string]struct {
		able, unable int // nodes that can enforce the policy, and that cannot
		constraint   *structs.Constraint
	}{
		"one node can": {1, 8, &structs.Constraint{Operand: structs.ConstraintDistinctHosts}},
		"one rack can": {10, 20, &structs.Constraint{LTarget: "${meta.rack}", Operand: structs.ConstraintDistinctProperty}},
	} {
		t.Run(name, func(t *testing.T) {
			ci.Parallel(t)
			w := newWaitServer(t)
			w.apply(structs.NodeUpdateEligibilityRequestType, &structs.NodeUpdateEligibilityRequest{NodeID: w.node.ID,
				Eligibility: structs.NodeSchedulingIneligible})
			for i := range tc.able + tc.unable {
				node := mock.Node()
				node.Meta["rack"] = "able"
				node.Attributes[structs.NetworkPolicyNftablesAttr] = "true"
				if i >= tc.able {
					node.Meta["rack"] = "unable"
					delete(node.Attributes, structs.NetworkPolicyNftablesAttr)
				}
				must.NoError(t, node.ComputeClass())
				w.apply(structs.NodeRegisterRequestType, &structs.NodeRegisterRequest{Node: node})
			}
			w.apply(structs.NetworkPolicyUpsertRequestType, &structs.NetworkPolicyUpsertRequest{NetworkPolicies: []*structs.NetworkPolicy{{
				Name: "deny", Namespace: structs.DefaultNamespace, Selector: map[string]string{"app": "web"},
				DefaultDeny: []string{"ingress"}, Enforcement: structs.NetworkPolicyEnforcementRequired}}})
			job := affJob("web")
			job.TaskGroups[0].Count = 2
			job.TaskGroups[0].Networks = []*structs.NetworkResource{{Mode: "bridge"}}
			job.Constraints = append(job.Constraints, tc.constraint)
			w.register(job)
			w.blocked()
			must.Len(t, 1, affLiveAllocs(t, w.s, job))

			w.apply(structs.NetworkPolicyDeleteRequestType, &structs.NetworkPolicyDeleteRequest{
				Names: []string{"deny"}, WriteRequest: structs.WriteRequest{Namespace: structs.DefaultNamespace}})
			must.Wait(t, wait.InitialSuccess(
				wait.BoolFunc(func() bool { return len(affLiveAllocs(t, w.s, job)) == 2 }),
				wait.Timeout(10*time.Second), wait.Gap(20*time.Millisecond)), must.Sprint("the job still waits"))
		})
	}
}

// A job waits for a volume with one writer. The allocation that has it gives it
// back, and nothing else happens.
func TestBlockedEvals_WokenByVolumeRelease(t *testing.T) {
	ci.Parallel(t)
	for _, batch := range []bool{false, true} {
		w := newWaitServer(t)
		waiting, claim := w.volumeWaiter()
		claim.State = structs.CSIVolumeClaimStateReadyToFree
		if batch {
			w.apply(structs.CSIVolumeClaimBatchRequestType, &structs.CSIVolumeClaimBatchRequest{Claims: []structs.CSIVolumeClaimRequest{claim}})
		} else {
			w.apply(structs.CSIVolumeClaimRequestType, &claim)
		}
		w.placed(waiting)
	}
}

// The claim is released while no tracker is on, as around a change of the leader.
// The restored evaluation is tried again. One whose volume did not change since it
// was tried is not.
func TestBlockedEvals_VolumeReleasedBeforeRestore(t *testing.T) {
	ci.Parallel(t)
	for _, released := range []bool{false, true} {
		w := newWaitServer(t)
		waiting, claim := w.volumeWaiter()

		w.whileOff(func() {
			if released {
				claim.State = structs.CSIVolumeClaimStateReadyToFree
				w.apply(structs.CSIVolumeClaimRequestType, &claim)
			}
		})
		if released {
			w.placed(waiting)
		} else {
			must.Eq(t, 1, w.s.blockedEvals.Stats().TotalBlocked)
			w.sleepsOn(func() {})
		}
	}
}

// Each allocation of a job has a volume of its own. The first one cannot have it, and
// the second one waits for the job that has it. Only the first failure is recorded, and
// the release of the second volume still wakes the job, also around a change of the leader.
func TestBlockedEvals_WokenByVolumeOfAnother(t *testing.T) {
	ci.Parallel(t)
	for _, first := range []string{"missing", "in use", "out of reach"} {
		for _, off := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s, off %v", first, off), func(t *testing.T) {
				ci.Parallel(t)
				w := newWaitServer(t)
				ids := []string{"data[1]", "log[1]"}
				if first == "in use" {
					ids = append(ids, "data[0]")
				}
				if first == "out of reach" { // the failure names no volume
					w.apply(structs.CSIVolumeRegisterRequestType, &structs.CSIVolumeRegisterRequest{
						Volumes: []*structs.CSIVolume{{ID: "data[0]", Name: "data[0]", Namespace: structs.DefaultNamespace, PluginID: "csi",
							Topologies: []*structs.CSITopology{{Segments: map[string]string{"rack": "none"}}},
							RequestedCapabilities: []*structs.CSIVolumeCapability{{
								AccessMode: structs.CSIVolumeAccessModeSingleNodeWriter, AttachmentMode: structs.CSIVolumeAttachmentModeFilesystem}}}},
						WriteRequest: structs.WriteRequest{Namespace: structs.DefaultNamespace}})
				}
				owner := affJob("owner")
				w.register(owner)
				w.placed(owner)
				claims := map[string]*structs.CSIVolumeClaimRequest{}
				for _, id := range ids {
					w.apply(structs.CSIVolumeRegisterRequestType, &structs.CSIVolumeRegisterRequest{
						Volumes: []*structs.CSIVolume{{ID: id, Name: id, Namespace: structs.DefaultNamespace, PluginID: "csi",
							RequestedCapabilities: []*structs.CSIVolumeCapability{{
								AccessMode: structs.CSIVolumeAccessModeSingleNodeWriter, AttachmentMode: structs.CSIVolumeAttachmentModeFilesystem}}}},
						WriteRequest: structs.WriteRequest{Namespace: structs.DefaultNamespace}})
					claims[id] = &structs.CSIVolumeClaimRequest{VolumeID: id, AllocationID: affLiveAllocs(t, w.s, owner)[0].ID, NodeID: w.node.ID,
						Claim: structs.CSIVolumeClaimWrite, AccessMode: structs.CSIVolumeAccessModeSingleNodeWriter,
						AttachmentMode: structs.CSIVolumeAttachmentModeFilesystem, WriteRequest: structs.WriteRequest{Namespace: structs.DefaultNamespace}}
					w.apply(structs.CSIVolumeClaimRequestType, claims[id])
				}

				job := affJob("waiting")
				job.TaskGroups[0].Count = 2
				job.TaskGroups[0].Volumes = map[string]*structs.VolumeRequest{"data": {Name: "data", Type: structs.VolumeTypeCSI, Source: "data",
					PerAlloc: true, AccessMode: structs.CSIVolumeAccessModeSingleNodeWriter, AttachmentMode: structs.CSIVolumeAttachmentModeFilesystem}}
				w.register(job)
				w.blocked()

				release := func(id string) {
					claims[id].State = structs.CSIVolumeClaimStateReadyToFree
					w.apply(structs.CSIVolumeClaimRequestType, claims[id])
				}
				w.sleepsOn(func() { release("log[1]") })
				if off {
					w.whileOff(func() { release("data[1]") })
				} else {
					release("data[1]")
				}
				w.placed(job)
				must.Eq(t, job.ID+".web[1]", affLiveAllocs(t, w.s, job)[0].Name)
			})
		}
	}
}

// Only the claim that is in the way wakes who waits for the volume: not a step
// of its release, not another volume, and not a reader that leaves others.
func TestFSM_CSIVolumeClaim_Unblocks(t *testing.T) {
	ci.Parallel(t)
	const (
		writer    = structs.CSIVolumeAccessModeMultiNodeSingleWriter
		oneReader = structs.CSIVolumeAccessModeSingleNodeReader
		reader    = structs.CSIVolumeAccessModeMultiNodeReader
		oneNode   = structs.CSIVolumeAccessModeSingleNodeMultiWriter
	)
	type claims map[string]structs.CSIVolumeClaimMode
	read, write := structs.CSIVolumeClaimRead, structs.CSIVolumeClaimWrite
	for name, tc := range map[string]struct {
		mode    structs.CSIVolumeAccessMode
		held    claims
		volume  string
		state   structs.CSIVolumeClaimState
		reason  string
		unblock bool
	}{
		"the writer":                   {writer, claims{"a": write}, "data", structs.CSIVolumeClaimStateReadyToFree, scheduler.FilterConstraintCSIVolumeInUseTemplate, true},
		"the writer, readers stay":     {writer, claims{"a": write, "b": read}, "data", structs.CSIVolumeClaimStateReadyToFree, scheduler.FilterConstraintCSIVolumeInUseTemplate, true},
		"a reader, the writer stays":   {writer, claims{"a": read, "b": write}, "data", structs.CSIVolumeClaimStateReadyToFree, scheduler.FilterConstraintCSIVolumeInUseTemplate, false},
		"the reader, for another one":  {oneReader, claims{"a": read}, "data", structs.CSIVolumeClaimStateReadyToFree, scheduler.FilterConstraintCSIVolumeNoReadTemplate, true},
		"a step":                       {writer, claims{"a": write}, "data", structs.CSIVolumeClaimStateNodeDetached, scheduler.FilterConstraintCSIVolumeInUseTemplate, false},
		"another volume":               {writer, claims{"a": write}, "other", structs.CSIVolumeClaimStateReadyToFree, scheduler.FilterConstraintCSIVolumeInUseTemplate, false},
		"the last reader":              {reader, claims{"a": read}, "data", structs.CSIVolumeClaimStateReadyToFree, scheduler.FilterConstraintCSIVolumeNoWriteTemplate, true},
		"a reader, another one stays":  {reader, claims{"a": read, "b": read}, "data", structs.CSIVolumeClaimStateReadyToFree, scheduler.FilterConstraintCSIVolumeNoWriteTemplate, false},
		"the last one of the node":     {oneNode, claims{"a": write}, "data", structs.CSIVolumeClaimStateReadyToFree, scheduler.FilterConstraintCSIVolumeOtherNodeTemplate, true},
		"one of the node, others stay": {oneNode, claims{"a": write, "b": write}, "data", structs.CSIVolumeClaimStateReadyToFree, scheduler.FilterConstraintCSIVolumeOtherNodeTemplate, false},
		"not waiting for a volume":     {writer, claims{"a": write}, "data", structs.CSIVolumeClaimStateReadyToFree, "missing drivers", false},
	} {
		t.Run(name, func(t *testing.T) {
			fsm := testFSM(t)
			fsm.blockedEvals.SetEnabled(true)
			st := fsm.State()
			node := mock.Node()
			node.CSINodePlugins = map[string]*structs.CSIInfo{
				"csi": {PluginID: "csi", Healthy: true, NodeInfo: &structs.CSINodeInfo{}},
			}
			must.NoError(t, st.UpsertNode(structs.MsgTypeTestSetup, 9, node))
			for i, id := range []string{"data", "other"} {
				must.NoError(t, st.UpsertCSIVolume(uint64(10+i), []*structs.CSIVolume{{ID: id, Name: id, Namespace: "default", PluginID: "csi", Schedulable: true,
					RequestedCapabilities: []*structs.CSIVolumeCapability{{AccessMode: tc.mode, AttachmentMode: structs.CSIVolumeAttachmentModeFilesystem}}}}))
			}
			ids := map[string]string{}
			index := uint64(20)
			for holder, mode := range tc.held {
				alloc := mock.Alloc()
				ids[holder] = alloc.ID
				must.NoError(t, st.UpsertAllocs(structs.MsgTypeTestSetup, index, []*structs.Allocation{alloc}))
				must.NoError(t, st.CSIVolumeClaim(index+1, "default", tc.volume, &structs.CSIVolumeClaim{AllocationID: alloc.ID, NodeID: "node",
					Mode: mode, AccessMode: tc.mode, AttachmentMode: structs.CSIVolumeAttachmentModeFilesystem}))
				index += 2
			}
			eval := mock.BlockedEval()
			eval.SnapshotIndex = 90
			eval.ClassEligibility = map[string]bool{"v1:1": true}
			eval.FailedTGAllocs = map[string]*structs.AllocMetric{"web": {ConstraintFiltered: map[string]int{strings.ReplaceAll(tc.reason, "%s", "data"): 1}}}
			fsm.blockedEvals.Block(eval)
			must.Eq(t, 1, fsm.blockedEvals.Stats().TotalBlocked)

			buf, err := structs.Encode(structs.CSIVolumeClaimRequestType, structs.CSIVolumeClaimRequest{VolumeID: tc.volume, AllocationID: ids["a"],
				NodeID: "node", State: tc.state, WriteRequest: structs.WriteRequest{Namespace: "default"}})
			must.NoError(t, err)
			log := makeLog(buf)
			log.Index = 100
			must.Nil(t, fsm.Apply(log))
			must.Eq(t, map[bool]int{false: 1}[tc.unblock], fsm.blockedEvals.Stats().TotalBlocked)
		})
	}
}

// A job waits for the room that a job of a lower priority has. Preemption is
// switched on for its type.
func TestBlockedEvals_WokenByPreemption(t *testing.T) {
	ci.Parallel(t)
	w := newWaitServer(t)
	w.setConfig(func(c *structs.SchedulerConfiguration) { c.PreemptionConfig = structs.PreemptionConfig{} })

	low, high := affJob("low"), affJob("high")
	low.Priority, high.Priority = 20, 80
	for _, job := range []*structs.Job{low, high} {
		job.TaskGroups[0].Tasks[0].Resources.CPU = 3000 // of 3900 MHz
	}
	w.register(low)
	w.placed(low)
	w.register(high)
	w.blocked()

	// Another algorithm and preemption for another type make no room.
	w.sleepsOn(func() {
		w.setConfig(func(c *structs.SchedulerConfiguration) {
			c.SchedulerAlgorithm = structs.SchedulerAlgorithmSpread
			c.PreemptionConfig.BatchSchedulerEnabled = true
			c.MemoryOversubscriptionEnabled = true
		})
	})

	w.setConfig(func(c *structs.SchedulerConfiguration) { c.PreemptionConfig.ServiceSchedulerEnabled = true })
	w.placed(high)
}

// A job waits for the memory_max of its quota. Without memory oversubscription
// it counts with its memory, which fits.
func TestBlockedEvals_WokenByMemoryOversubscription(t *testing.T) {
	ci.Parallel(t)
	for _, ofPool := range []bool{false, true} {
		w := newWaitServer(t)
		pool := func(on bool) {
			w.apply(structs.NodePoolUpsertRequestType, &structs.NodePoolUpsertRequest{NodePools: []*structs.NodePool{{
				Name: w.node.NodePool, SchedulerConfiguration: &structs.NodePoolSchedulerConfiguration{MemoryOversubscriptionEnabled: &on}}}})
		}
		if !ofPool {
			w.setConfig(func(c *structs.SchedulerConfiguration) { c.MemoryOversubscriptionEnabled = true })
		} else {
			w.node = w.node.Copy()
			w.node.NodePool = "over"
			pool(true)
			testRegisterNode(t, w.s, w.node)
		}
		w.apply(structs.QuotaSpecUpsertRequestType, &structs.QuotaSpecUpsertRequest{Quotas: []*structs.QuotaSpec{{Name: "q",
			Limits: []*structs.QuotaLimit{{Region: "global", RegionLimit: &structs.Resources{MemoryMaxMB: 1000}, Allocations: pointer.Of(5)}}}}})
		w.apply(structs.NamespaceUpsertRequestType, &structs.NamespaceUpsertRequest{Namespaces: []*structs.Namespace{{Name: "team", Quota: "q"}}})

		job := affJob("large")
		job.Namespace, job.NodePool = "team", w.node.NodePool
		job.TaskGroups[0].Tasks[0].Resources.MemoryMB, job.TaskGroups[0].Tasks[0].Resources.MemoryMaxMB = 500, 2000
		w.register(job)
		w.blocked()

		if !ofPool {
			w.setConfig(func(c *structs.SchedulerConfiguration) { c.MemoryOversubscriptionEnabled = false })
		} else {
			pool(false)
		}
		w.placed(job)
	}
}

// What an evaluation waits for is read once, when it blocks. The state machine
// finds who waits by it, and nothing is left of an evaluation that is gone.
func TestBlockedEvals_WaitsReadOnce(t *testing.T) {
	ci.Parallel(t)

	for _, escaped := range []bool{false, true} {
		for _, wait := range []blockedWait{volumeWait("default", "data"), colocateWait("default"), {}} {
			blocked, broker := testBlockedEvals(t)
			eval := mock.BlockedEval()
			eval.ClassEligibility, eval.EscapedComputedClass = map[string]bool{"v1:1": true}, escaped
			eval.FailedTGAllocs = map[string]*structs.AllocMetric{"web": {ConstraintFiltered: map[string]int{
				"CSI volume data has exhausted its available writer claims": 1,
				"colocate {app=db} by ${node.unique.id}":                    1,
			}}}
			blocked.Block(eval)
			must.MapLen(t, 2, blocked.waiting)
			eval.FailedTGAllocs = nil

			if wait == (blockedWait{}) {
				blocked.Untrack(eval.JobID, eval.Namespace)
				must.Eq(t, 0, broker.Stats().TotalReady)
			} else {
				blocked.UnblockWaiting([]blockedWait{wait}, 1000)
				must.Eq(t, 1, broker.Stats().TotalReady)
			}
			must.Eq(t, 0, blocked.Stats().TotalBlocked)
			must.MapEmpty(t, blocked.waiting)
		}
	}
}

// An evaluation that was in the scheduler when what it waits for happened is
// put back at once when it blocks.
func TestBlockedEvals_MissedWakeUp(t *testing.T) {
	ci.Parallel(t)
	metric := &structs.AllocMetric{
		ConstraintFiltered: map[string]int{"CSI volume data[1] has exhausted its available writer claims": 1},
		NodesExhausted:     1,
		QuotaExhausted:     []string{"memory_max exhausted (2000 > 1000)"},
	}
	for name, tc := range map[string]struct {
		key  blockedWait
		wake bool
	}{
		"volume":           {volumeWait("default", "data[1]"), true},
		"other volume":     {volumeWait("default", "data"), false},
		"other namespace":  {volumeWait("web", "data[1]"), false},
		"preemption":       {preemptionWait(structs.JobTypeService), true},
		"other preemption": {preemptionWait(structs.JobTypeBatch), false},
		"memory_max":       {memoryMaxWait, true},
	} {
		t.Run(name, func(t *testing.T) {
			blocked, broker := testBlockedEvals(t)
			eval := mock.BlockedEval()
			eval.ClassEligibility = map[string]bool{"v1:1": true}
			eval.SnapshotIndex = 100
			eval.FailedTGAllocs = map[string]*structs.AllocMetric{"web": metric}
			blocked.UnblockWaiting([]blockedWait{tc.key}, 101)
			blocked.Block(eval)
			ready := map[bool]int{true: 1}[tc.wake]
			must.Eq(t, ready, broker.Stats().TotalReady)
			must.Eq(t, 1-ready, blocked.Stats().TotalBlocked)

			// One that saw it waits.
			later := eval.Copy()
			later.ID, later.JobID, later.SnapshotIndex = "later", "later", 101
			blocked.Block(later)
			must.Eq(t, 2-ready, blocked.Stats().TotalBlocked)
		})
	}
}

// A job is kept out of a rack by a required separate rule: the neighbour runs there
// on a node of a class that the job excludes. Its end changes no node that the job
// can use. The neighbour ends, or its node is lost and a plan marks it so, or an update
// in place takes away what the rule selects it by.
func TestBlockedEvals_WokenByEndOfNeighbour(t *testing.T) {
	ci.Parallel(t)
	for _, end := range []string{"ended", "lost", "updated"} {
		t.Run(end, func(t *testing.T) {
			ci.Parallel(t)
			w := newWaitServer(t)
			other := mock.Node()
			w.node = w.node.Copy()
			for node, role := range map[*structs.Node]string{w.node: "web", other: "db"} {
				node.Meta["role"], node.Meta["rack"] = role, "r1"
				must.NoError(t, node.ComputeClass())
				w.apply(structs.NodeRegisterRequestType, &structs.NodeRegisterRequest{Node: node})
			}
			on := func(job *structs.Job, role string) *structs.Job {
				job.Constraints = []*structs.Constraint{{LTarget: "${meta.role}", RTarget: role, Operand: "="}}
				return job
			}
			db := on(affJob("db"), "db")
			db.TaskGroups[0].ReschedulePolicy = &structs.ReschedulePolicy{}
			for _, task := range db.TaskGroups[0].Tasks {
				task.Meta = map[string]string{"app": "task"} // not touched by the meta of the job
			}
			w.register(db)
			w.placed(db)

			job := on(affJob("web"), "web")
			job.TaskGroups[0].Separate = []*structs.AllocAffinity{{
				Selector: map[string]string{"app": "db"}, Scope: "${meta.rack}", Required: true}}
			w.register(job)
			w.settled(job)
			must.SliceEmpty(t, affLiveAllocs(t, w.s, job))
			must.Eq(t, 1, w.s.blockedEvals.Stats().TotalBlocked)

			neighbour := affLiveAllocs(t, w.s, db)[0]
			switch end {
			case "ended":
				done := neighbour.Copy()
				done.ClientStatus = structs.AllocClientStatusComplete
				w.apply(structs.AllocClientUpdateRequestType, &structs.AllocUpdateRequest{Alloc: []*structs.Allocation{done}})
			case "updated":
				next := db.Copy()
				next.Meta = map[string]string{"app": "other"}
				w.register(next)
				w.settled(next)
				must.Eq(t, neighbour.ID, affLiveAllocs(t, w.s, db)[0].ID)
			default:
				must.NoError(t, w.s.RPC("Node.UpdateStatus", &structs.NodeUpdateStatusRequest{NodeID: other.ID, Status: structs.NodeStatusDown,
					WriteRequest: structs.WriteRequest{Region: "global", AuthToken: other.SecretID}}, &structs.NodeUpdateResponse{}))
			}
			w.placed(job)
		})
	}
}

// What wakes who waits for the end of a neighbour: what ends in the namespace of the
// rule, by the report of its client or by a plan, and nothing else.
func TestFSM_EndOfNeighbour_Unblocks(t *testing.T) {
	ci.Parallel(t)
	plan := func(change func(*structs.ApplyPlanResultsRequest, *structs.Allocation)) func(*structs.Allocation) (structs.MessageType, any) {
		return func(a *structs.Allocation) (structs.MessageType, any) {
			req := &structs.ApplyPlanResultsRequest{AllocUpdateRequest: structs.AllocUpdateRequest{Job: a.Job}}
			change(req, a)
			return structs.ApplyPlanResultsRequestType, req
		}
	}
	report := func(status string) func(*structs.Allocation) (structs.MessageType, any) {
		return func(a *structs.Allocation) (structs.MessageType, any) {
			a.ClientStatus = status
			return structs.AllocClientUpdateRequestType, &structs.AllocUpdateRequest{Alloc: []*structs.Allocation{a}}
		}
	}
	stop := func(status string) func(*structs.Allocation) (structs.MessageType, any) {
		return plan(func(req *structs.ApplyPlanResultsRequest, a *structs.Allocation) {
			req.AllocsStopped = []*structs.AllocationDiff{{ID: a.ID, ClientStatus: status, DesiredDescription: "test"}}
		})
	}
	// The plan has the job once, not in each allocation.
	update := func(change func(*structs.Job)) func(*structs.Allocation) (structs.MessageType, any) {
		return plan(func(req *structs.ApplyPlanResultsRequest, a *structs.Allocation) {
			req.Job = a.Job.Copy()
			req.Job.Version++
			req.Job.JobModifyIndex++
			change(req.Job)
			a.Job = nil
			req.AllocsUpdated = []*structs.Allocation{a}
		})
	}
	const rule, elsewhere = "separate {app=db} by ${meta.rack}", "separate {data/app=db} by ${meta.rack}"
	const others = "separate {app=web} by ${meta.rack}"
	for _, tc := range []struct {
		name, rule, was string
		write           func(*structs.Allocation) (structs.MessageType, any)
		unblock         bool
	}{
		{"complete", rule, "running", report("complete"), true},
		{"failed", rule, "running", report("failed"), true},
		{"a key with a slash", "separate {example.com/role=db} by ${meta.rack}", "running", report("complete"), true},
		{"runs", rule, "pending", report("running"), false},
		{"unknown", rule, "running", report("unknown"), false},
		{"reported again", rule, "complete", report("complete"), false},
		{"another selector", others, "running", report("complete"), false},
		{"another selector, stopped by a plan", others, "running", stop(""), false},
		{"another value of the group", "separate {app=db,tier=job} by ${meta.rack}", "running", report("complete"), false},
		{"the value of the group", "separate {app=db,tier=group} by ${meta.rack}", "running", report("complete"), true},
		{"another namespace", elsewhere, "running", report("complete"), false},
		{"another reason", "missing drivers", "running", report("complete"), false},
		{"a colocate rule", "colocate {app=db} by ${meta.rack}", "running", report("complete"), false},
		{"stopped by a plan", rule, "running", stop(""), true},
		{"lost by a plan", rule, "running", stop("lost"), true},
		{"stopped by a plan in another namespace", elsewhere, "running", stop("lost"), false},
		{"preempted", rule, "running", plan(func(req *structs.ApplyPlanResultsRequest, a *structs.Allocation) {
			req.AllocsPreempted = []*structs.AllocationDiff{{ID: a.ID, PreemptedByAllocation: "other"}}
		}), true},
		{"updated by a plan", rule, "running", update(func(*structs.Job) {}), false},
		{"updated by a plan, the meta of the job", rule, "running", update(func(j *structs.Job) { j.Meta["app"] = "x" }), true},
		{"updated by a plan, the meta of the group", rule, "running", update(func(j *structs.Job) { j.TaskGroups[0].Meta["app"] = "x" }), true},
		{"updated by a plan, another selector", others, "running", update(func(j *structs.Job) { delete(j.Meta, "app") }), false},
		{"ended before the update", rule, "complete", update(func(j *structs.Job) { delete(j.Meta, "app") }), false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fsm := testFSM(t)
			fsm.blockedEvals.SetEnabled(true)
			st := fsm.State()
			node := mock.Node()
			must.NoError(t, st.UpsertNode(structs.MsgTypeTestSetup, 10, node))
			alloc := mock.Alloc()
			alloc.NodeID, alloc.ClientStatus = node.ID, tc.was
			alloc.Job.Meta = map[string]string{"app": "db", "example.com/role": "db", "tier": "job"}
			alloc.Job.TaskGroups[0].Meta = map[string]string{"tier": "group"}
			must.NoError(t, st.UpsertJob(structs.MsgTypeTestSetup, 11, nil, alloc.Job))
			must.NoError(t, st.UpsertAllocs(structs.MsgTypeTestSetup, 12, []*structs.Allocation{alloc}))

			eval := mock.BlockedEval()
			eval.ClassEligibility = map[string]bool{node.ComputedClass: false}
			eval.EscapedComputedClass, eval.SnapshotIndex = false, 20
			eval.FailedTGAllocs = map[string]*structs.AllocMetric{"web": {ConstraintFiltered: map[string]int{tc.rule: 1}}}
			fsm.blockedEvals.Block(eval)
			must.Eq(t, 1, fsm.blockedEvals.Stats().TotalBlocked)

			kind, req := tc.write(alloc.Copy())
			buf, err := structs.Encode(kind, req)
			must.NoError(t, err)
			log := makeLog(buf)
			log.Index = 30
			if err, ok := fsm.Apply(log).(error); ok {
				must.NoError(t, err)
			}
			want := 1
			if tc.unblock {
				want = 0
			}
			must.Eq(t, want, fsm.blockedEvals.Stats().TotalBlocked)

			// One that was in the scheduler meanwhile does not wait either. What ended
			// is not known any more, so another selector is tried once too.
			late := eval.Copy()
			late.ID, late.JobID, late.SnapshotIndex = "late", "late", 29
			fsm.blockedEvals.Block(late)
			if !strings.Contains(tc.name, "another selector") && !strings.Contains(tc.name, "another value") {
				want *= 2
			}
			must.Eq(t, want, fsm.blockedEvals.Stats().TotalBlocked)
		})
	}
}

// Many wait for the end of a neighbour, each with a rule of its own. The end of one wakes
// those whose rule selects it, and an allocation without its job wakes them all.
func TestBlockedEvals_UnblockSeparated(t *testing.T) {
	ci.Parallel(t)
	blocked, broker := testBlockedEvals(t)
	for i := range 300 {
		eval := mock.BlockedEval()
		eval.JobID, eval.SnapshotIndex = fmt.Sprintf("job-%d", i), 100
		eval.FailedTGAllocs = map[string]*structs.AllocMetric{"web": {ConstraintFiltered: map[string]int{
			fmt.Sprintf("separate {app=db-%d} by ${meta.rack}", i%100): 1}}}
		blocked.Block(eval)
	}
	end := func(index uint64, app string) {
		alloc := mock.Alloc()
		alloc.Job.Meta = map[string]string{"app": app, "other": "x"}
		if app == "" {
			alloc.Job = nil
		}
		blocked.UnblockSeparated([]*structs.Allocation{alloc}, index)
	}
	end(101, "batch")
	must.Eq(t, 300, blocked.Stats().TotalBlocked)
	must.Eq(t, 0, broker.Stats().TotalReady)
	end(102, "db-7")
	must.Eq(t, 297, blocked.Stats().TotalBlocked)
	must.Eq(t, 3, broker.Stats().TotalReady)
	end(103, "")
	must.Eq(t, 0, blocked.Stats().TotalBlocked)
	must.Eq(t, 300, broker.Stats().TotalReady)
	must.MapEmpty(t, blocked.waiting)
	must.MapEmpty(t, blocked.separateRules)
}

// The tracker wakes who waits for a separate rule where the rule selects what ended for
// the scheduler, with any selector and meta. Only two selectors of one text, by a comma
// in a key or a value, can wake one too many.
func TestBlockedEvals_SeparatedAsTheRule(t *testing.T) {
	ci.Parallel(t)
	seed := time.Now().UnixNano()
	t.Logf("seed %d", seed)
	rnd := rand.New(rand.NewSource(seed))
	pick := func(of ...string) string { return of[rnd.Intn(len(of))] }
	for _, commas := range []bool{false, true} {
		meta := func(most int) map[string]string {
			out := map[string]string{}
			for range rnd.Intn(most + 1) {
				key, value := pick("a", "b", "a.b", "ns/a", "x.y/a", "/a", "a b"), pick("1", "2", "", "a=1", "1} by 2", "n/1")
				if commas {
					key, value = pick(key, "a=1,b", "a,b", ",a"), pick(value, "1,b=1", "1,", ",", "1,a.b=2")
				}
				out[key] = value
			}
			return out
		}
		matches, extra := 0, 0
		blocked, broker := testBlockedEvals(t)
		for range 10000 {
			rules := map[*structs.Evaluation]*structs.AllocAffinity{}
			for i := range 5 {
				rule := &structs.AllocAffinity{Selector: meta(2), Namespace: pick("", "ns", "other"), Scope: "${meta.rack}", Required: true}
				if len(rule.Selector) == 0 {
					continue
				}
				eval := mock.BlockedEval()
				eval.JobID, eval.Namespace = fmt.Sprint(i), pick("ns", "other")
				eval.FailedTGAllocs = map[string]*structs.AllocMetric{"web": {ConstraintFiltered: map[string]int{"separate " + rule.String(): 1}}}
				blocked.Block(eval)
				rules[eval] = rule
			}
			alloc := mock.Alloc()
			alloc.Namespace, alloc.Job.Meta = "ns", meta(8)
			alloc.Job.TaskGroups[0].Meta = meta(4)
			blocked.UnblockSeparated([]*structs.Allocation{alloc}, 1)

			waits := blocked.Evals()
			for eval, rule := range rules {
				selects := rule.TargetNamespace(eval.Namespace) == alloc.Namespace && rule.Matches(alloc.Job.Meta, alloc.Job.TaskGroups[0].Meta)
				isWoken := !slices.Contains(waits, eval)
				if selects {
					matches++
				}
				if isWoken && !selects {
					extra++
				}
				must.False(t, selects && !isWoken, must.Sprintf("%s in %s was not woken by %v %v", rule, eval.Namespace, alloc.Job.Meta, alloc.Job.TaskGroups[0].Meta))
			}
			for _, set := range []func(bool){blocked.SetEnabled, broker.SetEnabled} {
				set(false) // forgets what it has
				set(true)
			}
			must.MapEmpty(t, blocked.separateRules)
		}
		must.Greater(t, 500, matches)
		if !commas {
			must.Eq(t, 0, extra)
		}
		t.Logf("commas %t: %d matches, %d woken for the same text", commas, matches, extra)
	}
}

// What a client measures is not in the class of its node. Work with a constraint on it is woken
// when a node comes or registers again with another value, and other work sleeps on.
func TestBlockedEvals_WaitsForMeasuredValue(t *testing.T) {
	ci.Parallel(t)
	const memory, frequency = "memory.totalbytes", "cpu.frequency"
	setup := func(t *testing.T, c *structs.Constraint) (*waitServer, *structs.Job) {
		w := newWaitServer(t)
		w.measure(w.node, memory, "8000")
		job := affJob("waiting")
		job.Constraints = append(job.Constraints, c)
		w.register(job)
		w.blocked()
		return w, job
	}
	large := &structs.Constraint{LTarget: "${attr.memory.totalbytes}", Operand: ">=", RTarget: "9000"}

	t.Run("the node changes", func(t *testing.T) {
		ci.Parallel(t)
		w, job := setup(t, large)
		w.measure(w.node, memory, "9000")
		w.placed(job)
	})
	t.Run("a node comes", func(t *testing.T) {
		ci.Parallel(t)
		w, job := setup(t, large)
		node := mock.Node()
		node.Attributes = maps.Clone(w.node.Attributes)
		w.measure(node, memory, "9000")
		must.Eq(t, w.node.ComputedClass, node.ComputedClass)
		w.placed(job)
	})
	t.Run("around a change of the leader", func(t *testing.T) {
		ci.Parallel(t)
		w, job := setup(t, large)
		w.whileOff(func() { w.measure(w.node, memory, "9000") })
		w.placed(job)
	})
	t.Run("other work", func(t *testing.T) {
		ci.Parallel(t)
		w, job := setup(t, &structs.Constraint{LTarget: "${attr.rack.size}", Operand: "=", RTarget: "large"})
		w.sleepsOn(func() {
			w.measure(w.node, frequency, "2100")
			w.measure(w.node, memory, "9000")
		})
		w.measure(w.node, "rack.size", "large")
		w.placed(job)
	})
	t.Run("an allocation ends", func(t *testing.T) {
		ci.Parallel(t)
		w, job := setup(t, large)
		filler := affJob("filler")
		w.register(filler)
		w.placed(filler)
		// No node has the memory, with the room or without it
		w.sleepsOn(func() { w.endAll(filler) })
		w.measure(w.node, memory, "9000")
		w.placed(job)
	})
	t.Run("an allocation ends on a node that has it", func(t *testing.T) {
		ci.Parallel(t)
		w := newWaitServer(t)
		w.measure(w.node, memory, "9000")
		filler, job := affJob("filler"), affJob("waiting")
		for _, j := range []*structs.Job{filler, job} {
			j.TaskGroups[0].Tasks[0].Resources.CPU = 3000
			j.Constraints = append(j.Constraints, large)
		}
		w.register(filler)
		w.placed(filler)
		w.register(job)
		w.blocked()
		filler.Stop = true
		w.register(filler)
		w.endAll(filler)
		w.placed(job)
	})
	t.Run("a system job", func(t *testing.T) {
		ci.Parallel(t)
		w := newWaitServer(t)
		w.measure(w.node, memory, "8000")
		job := mock.SystemJob()
		job.TaskGroups[0].Networks = nil
		job.Constraints = append(job.Constraints, large)
		w.register(job)
		w.settled(job)
		must.SliceEmpty(t, affLiveAllocs(t, w.s, job))
		w.measure(w.node, memory, "9000")
		w.placed(job)
	})
}

// endAll lets the client report the end of the allocations of the job.
func (w *waitServer) endAll(job *structs.Job) {
	w.t.Helper()
	allocs, err := w.s.State().AllocsByJob(nil, job.Namespace, job.ID, false)
	must.NoError(w.t, err)
	for _, a := range allocs {
		a = a.Copy()
		a.ClientStatus = structs.AllocClientStatusComplete
		w.apply(structs.AllocClientUpdateRequestType, &structs.AllocUpdateRequest{Alloc: []*structs.Allocation{a}})
	}
}

// measure registers the node with another value of an attribute, as an agent that starts again.
func (w *waitServer) measure(node *structs.Node, name, value string) {
	w.t.Helper()
	node.Attributes[name] = value
	var resp structs.NodeUpdateResponse
	must.NoError(w.t, w.s.RPC("Node.Register", &structs.NodeRegisterRequest{Node: node.Copy(), WriteRequest: structs.WriteRequest{Region: "global"}}, &resp))
	must.NoError(w.t, w.s.RPC("Node.UpdateStatus", &structs.NodeUpdateStatusRequest{NodeID: node.ID, Status: structs.NodeStatusReady,
		WriteRequest: structs.WriteRequest{Region: "global", AuthToken: node.SecretID}}, &structs.NodeUpdateResponse{}))
	stored, err := w.s.State().NodeByID(nil, node.ID)
	must.NoError(w.t, err)
	node.ComputedClass = stored.ComputedClass
}
