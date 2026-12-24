// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package norca

import (
	"fmt"
	"slices"
	"testing"
	"time"

	"github.com/bacanoo-io/norca/norca/ci"
	"github.com/bacanoo-io/norca/norca/helper/pointer"
	"github.com/bacanoo-io/norca/norca/helper/uuid"
	"github.com/bacanoo-io/norca/norca/norca/mock"
	"github.com/bacanoo-io/norca/norca/norca/structs"
	"github.com/shoenig/test/must"
	"github.com/shoenig/test/wait"
)

// cores gives the node 4 cores of the MHz.
func cores(n *structs.Node, mhz int64) {
	r := *n.NodeResources
	r.Cpu = structs.NodeCpuResources{CpuShares: 4 * mhz, TotalCpuCores: 4, ReservableCpuCores: []uint16{0, 1, 2, 3}}
	n.NodeResources, n.ReservedResources = &r, nil
}

// Each event that makes room for a job that waits wakes its evaluation: while it is
// tracked, and when the event comes after the snapshot of an evaluation that is
// tracked only later.
func TestBlockedEvals_Events(t *testing.T) {
	ci.Parallel(t)

	node := func(w *waitServer, change func(n *structs.Node)) {
		n := w.node.Copy()
		change(n)
		must.NoError(w.t, n.ComputeClass())
		w.apply(structs.NodeRegisterRequestType, &structs.NodeRegisterRequest{Node: n})
		w.node = n
	}
	mhz := func(n *structs.Node, shares int64) {
		r := *n.NodeResources
		r.Cpu.CpuShares = shares
		n.NodeResources = &r
	}
	sized := func(app string, mhz int) *structs.Job {
		job := affJob(app)
		job.TaskGroups[0].Tasks[0].Resources.CPU = mhz
		job.TaskGroups[0].ReschedulePolicy = &structs.ReschedulePolicy{}
		return job
	}
	eligibility := func(w *waitServer, value string) {
		w.apply(structs.NodeUpdateEligibilityRequestType, &structs.NodeUpdateEligibilityRequest{NodeID: w.node.ID, Eligibility: value})
	}
	status := func(w *waitServer, value string) {
		w.apply(structs.NodeUpdateStatusRequestType, &structs.NodeUpdateStatusRequest{NodeID: w.node.ID, Status: value})
	}
	namespace := func(w *waitServer, quota string) {
		w.apply(structs.NamespaceUpsertRequestType, &structs.NamespaceUpsertRequest{Namespaces: []*structs.Namespace{{Name: "team", Quota: quota}}})
	}
	// overQuota returns a job of 200 MHz with a quota of 300, of which "first" has 200.
	overQuota := func(w *waitServer) *structs.Job {
		w.setQuota("team", 300)
		first := sized("first", 200)
		first.ID, first.Namespace = "first", "team"
		w.register(first)
		w.placed(first)
		job := sized("second", 200)
		job.Namespace = "team"
		return job
	}
	end := func(w *waitServer, namespace, jobID string) {
		done := affLiveAllocs(w.t, w.s, &structs.Job{ID: jobID, Namespace: namespace})[0].Copy()
		done.ClientStatus = structs.AllocClientStatusComplete
		w.apply(structs.AllocClientUpdateRequestType, &structs.AllocUpdateRequest{Alloc: []*structs.Allocation{done}})
	}
	volume := func(w *waitServer) {
		w.apply(structs.CSIVolumeRegisterRequestType, &structs.CSIVolumeRegisterRequest{
			WriteRequest: structs.WriteRequest{Namespace: structs.DefaultNamespace},
			Volumes: []*structs.CSIVolume{{ID: "data", Name: "data", Namespace: structs.DefaultNamespace, PluginID: "csi",
				RequestedCapabilities: []*structs.CSIVolumeCapability{{
					AccessMode: structs.CSIVolumeAccessModeSingleNodeWriter, AttachmentMode: structs.CSIVolumeAttachmentModeFilesystem}}}}})
	}
	withVolume := func() *structs.Job {
		job := affJob("web")
		job.TaskGroups[0].Volumes = map[string]*structs.VolumeRequest{"data": {Name: "data", Type: structs.VolumeTypeCSI, Source: "data",
			AccessMode: structs.CSIVolumeAccessModeSingleNodeWriter, AttachmentMode: structs.CSIVolumeAttachmentModeFilesystem}}
		return job
	}
	// infra registers the node of the controller plugin, which the job excludes.
	infra := func(w *waitServer, n *structs.Node, healthy bool) *structs.Node {
		if n == nil {
			n = mock.Node()
		}
		n = n.Copy()
		n.Meta["role"] = "infra"
		n.CSIControllerPlugins = map[string]*structs.CSIInfo{"csi": {PluginID: "csi", Healthy: healthy,
			RequiresControllerPlugin: true, ControllerInfo: &structs.CSIControllerInfo{SupportsAttachDetach: true}}}
		must.NoError(w.t, n.ComputeClass())
		w.apply(structs.NodeRegisterRequestType, &structs.NodeRegisterRequest{Node: n})
		return n
	}
	policy := func(w *waitServer, enforcement string) {
		w.apply(structs.NetworkPolicyUpsertRequestType, &structs.NetworkPolicyUpsertRequest{NetworkPolicies: []*structs.NetworkPolicy{{
			Name: "deny", Namespace: structs.DefaultNamespace, Selector: map[string]string{"app": "web"},
			DefaultDeny: []string{"ingress"}, Enforcement: enforcement}}})
	}
	// restricted returns a job in host mode, on which the policy cannot be enforced.
	restricted := func(w *waitServer) *structs.Job {
		policy(w, structs.NetworkPolicyEnforcementRequired)
		return affJob("web")
	}
	// fast makes the node one of 3000 MHz for each core, and returns a job of 3 cores with
	// a quota of 5000 MHz. On a node of 1200 MHz the quota has room for it.
	fast := func(w *waitServer) *structs.Job {
		node(w, func(n *structs.Node) { cores(n, 3000) })
		w.setQuota("team", 5000)
		job := cpuJob("web", "team", 0)
		job.TaskGroups[0].Tasks[0].Resources.Cores = 3
		return job
	}
	slow := func(w *waitServer) {
		n := mock.Node()
		n.Name = "slow"
		cores(n, 1200)
		must.NoError(w.t, n.ComputeClass())
		w.apply(structs.NodeRegisterRequestType, &structs.NodeRegisterRequest{Node: n})
	}
	var controller *structs.Node

	for _, tc := range []struct {
		name    string
		waiting func(w *waitServer) *structs.Job // made ready to be registered
		event   func(w *waitServer)
	}{
		{name: "new node",
			waiting: func(*waitServer) *structs.Job { return sized("web", 9000) }, // of 3900 MHz
			event: func(w *waitServer) {
				n := mock.Node()
				mhz(n, 20000)
				w.apply(structs.NodeRegisterRequestType, &structs.NodeRegisterRequest{Node: n})
			}},
		{name: "slower node for a quota on cores", waiting: fast, event: slow},
		{name: "slower node for a quota on cores, constraint on a name",
			waiting: func(w *waitServer) *structs.Job {
				job := fast(w)
				job.Constraints = append(job.Constraints, &structs.Constraint{LTarget: "${node.unique.name}", RTarget: "other", Operand: "!="})
				return job
			},
			event: slow},
		{name: "larger node of the same class",
			waiting: func(*waitServer) *structs.Job { return sized("web", 9000) },
			event:   func(w *waitServer) { node(w, func(n *structs.Node) { mhz(n, 20000) }) }},
		{name: "node ready again",
			waiting: func(w *waitServer) *structs.Job { status(w, structs.NodeStatusDown); return affJob("web") },
			event:   func(w *waitServer) { status(w, structs.NodeStatusReady) }},
		{name: "node eligible again",
			waiting: func(w *waitServer) *structs.Job {
				eligibility(w, structs.NodeSchedulingIneligible)
				return affJob("web")
			},
			event: func(w *waitServer) { eligibility(w, structs.NodeSchedulingEligible) }},
		{name: "end of a drain",
			waiting: func(w *waitServer) *structs.Job {
				w.apply(structs.NodeUpdateDrainRequestType, &structs.NodeUpdateDrainRequest{NodeID: w.node.ID,
					DrainStrategy: &structs.DrainStrategy{DrainSpec: structs.DrainSpec{Deadline: time.Hour, IgnoreSystemJobs: true}}})
				return affJob("web")
			},
			event: func(w *waitServer) {
				w.apply(structs.NodeUpdateDrainRequestType, &structs.NodeUpdateDrainRequest{NodeID: w.node.ID, MarkEligible: true})
			}},
		{name: "other class of a node",
			waiting: func(*waitServer) *structs.Job {
				job := affJob("web")
				job.Constraints = append(job.Constraints, &structs.Constraint{LTarget: "${node.class}", RTarget: "gpu", Operand: "="})
				return job
			},
			event: func(w *waitServer) { node(w, func(n *structs.Node) { n.NodeClass = "gpu" }) }},
		{name: "host volume on a node",
			waiting: func(*waitServer) *structs.Job {
				job := affJob("web")
				job.TaskGroups[0].Volumes = map[string]*structs.VolumeRequest{"disk": {Name: "disk", Type: structs.VolumeTypeHost, Source: "disk"}}
				return job
			},
			event: func(w *waitServer) {
				node(w, func(n *structs.Node) {
					n.HostVolumes = map[string]*structs.ClientHostVolumeConfig{"disk": {Name: "disk", Path: "/disk"}}
				})
			}},
		{name: "end of an allocation",
			waiting: func(w *waitServer) *structs.Job {
				first := sized("first", 3000) // of 3900 MHz
				first.ID = "first"
				w.register(first)
				w.placed(first)
				return sized("web", 3000)
			},
			event: func(w *waitServer) { end(w, structs.DefaultNamespace, "first") }},
		{name: "quota raised", waiting: overQuota,
			event: func(w *waitServer) { w.setQuota("team", 1000) }},
		{name: "end of an allocation in the quota", waiting: overQuota,
			event: func(w *waitServer) { end(w, "team", "first") }},
		{name: "namespace without the quota", waiting: overQuota,
			event: func(w *waitServer) { namespace(w, "") }},
		{name: "volume registered",
			waiting: func(*waitServer) *structs.Job { return withVolume() },
			event:   volume},
		{name: "CSI node plugin healthy",
			waiting: func(w *waitServer) *structs.Job {
				volume(w)
				node(w, func(n *structs.Node) { n.CSINodePlugins["csi"].Healthy = false })
				return withVolume()
			},
			event: func(w *waitServer) { node(w, func(n *structs.Node) { n.CSINodePlugins["csi"].Healthy = true }) }},
		{name: "colocate partner placed",
			waiting: func(*waitServer) *structs.Job {
				job := affJob("web")
				job.TaskGroups[0].Colocate = []*structs.AllocAffinity{{
					Selector: map[string]string{"app": "db"}, Scope: "${node.unique.id}", Required: true}}
				return job
			},
			event: func(w *waitServer) {
				db := affJob("db")
				w.register(db)
				w.placed(db)
			}},
		{name: "preemption turned on",
			waiting: func(w *waitServer) *structs.Job {
				w.setConfig(func(c *structs.SchedulerConfiguration) { c.PreemptionConfig = structs.PreemptionConfig{} })
				low, high := sized("low", 3000), sized("high", 3000)
				low.Priority, high.Priority = 20, 80
				w.register(low)
				w.placed(low)
				return high
			},
			event: func(w *waitServer) {
				w.setConfig(func(c *structs.SchedulerConfiguration) { c.PreemptionConfig.ServiceSchedulerEnabled = true })
			}},
		{name: "network policy deleted", waiting: restricted,
			event: func(w *waitServer) {
				w.apply(structs.NetworkPolicyDeleteRequestType, &structs.NetworkPolicyDeleteRequest{
					Names: []string{"deny"}, WriteRequest: structs.WriteRequest{Namespace: structs.DefaultNamespace}})
			}},
		{name: "network policy best effort", waiting: restricted,
			event: func(w *waitServer) { policy(w, structs.NetworkPolicyEnforcementBestEffort) }},
		{name: "CSI controller healthy on a node that the job excludes",
			waiting: func(w *waitServer) *structs.Job {
				node(w, func(n *structs.Node) {
					n.Meta["role"] = "web"
					n.CSINodePlugins["csi"].RequiresControllerPlugin = true
				})
				controller = infra(w, nil, false)
				volume(w)
				job := withVolume()
				job.Constraints = append(job.Constraints, &structs.Constraint{LTarget: "${meta.role}", RTarget: "web", Operand: "="})
				return job
			},
			event: func(w *waitServer) { controller = infra(w, controller, true) }},
		{name: "lower priority of a running job",
			waiting: func(w *waitServer) *structs.Job {
				w.setConfig(func(c *structs.SchedulerConfiguration) { c.PreemptionConfig.ServiceSchedulerEnabled = true })
				low, high := sized("low", 3000), sized("high", 3000)
				low.ID, low.Priority, high.Priority = "low", 75, 80 // 5 apart, 10 are needed
				w.register(low)
				w.placed(low)
				return high
			},
			event: func(w *waitServer) {
				before := affLiveAllocs(w.t, w.s, &structs.Job{ID: "low", Namespace: structs.DefaultNamespace})[0]
				low := before.Job.Copy()
				low.Priority = 20
				w.register(low)
				w.settled(low)
				after := affLiveAllocs(w.t, w.s, low)
				if len(after) == 1 { // none when it is preempted already
					must.Eq(w.t, before.ID, after[0].ID, must.Sprint("not updated in place"))
				}
			}},
		{name: "running job may be preempted",
			waiting: func(w *waitServer) *structs.Job {
				w.setConfig(func(c *structs.SchedulerConfiguration) { c.PreemptionConfig.ServiceSchedulerEnabled = true })
				low, high := sized("low", 3000), sized("high", 3000)
				low.ID, low.Priority, high.Priority = "low", 20, 80
				low.TaskGroups[0].Preemptible = pointer.Of(false)
				w.register(low)
				w.placed(low)
				return high
			},
			event: func(w *waitServer) {
				low := affLiveAllocs(w.t, w.s, &structs.Job{ID: "low", Namespace: structs.DefaultNamespace})[0].Job.Copy()
				low.TaskGroups[0].Preemptible = pointer.Of(true)
				w.register(low)
				w.settled(low)
			}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			w := newWaitServer(t)
			job := tc.waiting(w)
			w.register(job)
			w.blocked()
			tracked := w.s.blockedEvals.Evals()
			must.Len(t, 1, tracked)
			tc.event(w)

			// One with the old snapshot is not kept.
			late := tracked[0].Copy()
			late.ID, late.JobID = uuid.Generate(), "late"
			w.s.blockedEvals.Block(late)
			w.s.blockedEvals.l.RLock()
			_, kept := w.s.blockedEvals.jobs[structs.NewNamespacedID("late", late.Namespace)]
			w.s.blockedEvals.l.RUnlock()

			err := wait.InitialSuccess(
				wait.BoolFunc(func() bool { return len(affLiveAllocs(t, w.s, job)) == 1 }),
				wait.Timeout(5*time.Second), wait.Gap(20*time.Millisecond)).Run()
			if err != nil {
				// The event made room when an evaluation for no reason places the job.
				req := &structs.JobEvaluateRequest{JobID: job.ID, WriteRequest: structs.WriteRequest{Region: "global", Namespace: job.Namespace}}
				must.NoError(t, w.s.RPC("Job.Evaluate", req, &structs.JobRegisterResponse{}))
				w.placed(job)
				t.Errorf("the job was not woken, and another evaluation placed it")
			}
			must.False(t, kept, must.Sprint("the evaluation with an older snapshot is tracked"))
		})
	}
}

// The servers end allocations without a report of their clients: when a client has to
// start anew, and after a restore of the state. The room they leave wakes who waits.
func TestFSM_EndedByServers_Unblocks(t *testing.T) {
	ci.Parallel(t)
	resync := func(a *structs.Allocation) (structs.MessageType, any) {
		return structs.NodeResyncRequestType, &structs.NodeResyncRequest{NodeID: a.NodeID, Lost: []string{a.ID}, UpdatedAt: 1}
	}
	lost := func(a *structs.Allocation) (structs.MessageType, any) {
		return structs.RestoreReconcileRequestType, &structs.RestoreReconcileRequest{RestoreID: "r", Lost: []string{a.ID}, Now: 1}
	}
	complete := func(a *structs.Allocation) (structs.MessageType, any) {
		a.ClientStatus = structs.AllocClientStatusComplete
		return structs.RestoreReconcileRequestType, &structs.RestoreReconcileRequest{RestoreID: "r", ClientUpdates: []*structs.Allocation{a}, Now: 1}
	}
	quota := func(eval *structs.Evaluation, class string) {
		eval.QuotaLimitReached, eval.ClassEligibility = "q", map[string]bool{class: false}
		eval.FailedTGAllocs = map[string]*structs.AllocMetric{"web": {QuotaExhausted: []string{"cpu exhausted (2 > 1)"}}}
	}
	room := func(eval *structs.Evaluation, class string) {
		eval.ClassEligibility = map[string]bool{class: true}
		eval.FailedTGAllocs = map[string]*structs.AllocMetric{"web": {NodesExhausted: 1}}
	}
	separate := func(eval *structs.Evaluation, class string) {
		eval.ClassEligibility = map[string]bool{class: false}
		eval.FailedTGAllocs = map[string]*structs.AllocMetric{"web": {ConstraintFiltered: map[string]int{"separate {app=db} by ${meta.rack}": 1}}}
	}
	for _, tc := range []struct {
		name  string
		waits func(eval *structs.Evaluation, class string)
		write func(*structs.Allocation) (structs.MessageType, any)
	}{
		{"resync, quota", quota, resync},
		{"resync, separate", separate, resync},
		{"restore, quota", quota, lost},
		{"restore, room", room, lost},
		{"restore, separate", separate, lost},
		{"restore, complete, quota", quota, complete},
		{"restore, complete, room", room, complete},
		{"restore, complete, separate", separate, complete},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fsm := testFSM(t)
			fsm.blockedEvals.SetEnabled(true)
			st := fsm.State()
			must.NoError(t, st.UpsertQuotaSpecs(structs.MsgTypeTestSetup, 8, []*structs.QuotaSpec{{Name: "q",
				Limits: []*structs.QuotaLimit{{Region: "global", RegionLimit: &structs.Resources{CPU: 1}}}}}))
			must.NoError(t, st.UpsertNamespaces(9, []*structs.Namespace{{Name: structs.DefaultNamespace, Quota: "q"}}))
			node := mock.Node()
			must.NoError(t, st.UpsertNode(structs.MsgTypeTestSetup, 10, node))
			alloc := mock.Alloc()
			alloc.NodeID, alloc.ClientStatus = node.ID, structs.AllocClientStatusRunning
			alloc.Job.Meta = map[string]string{"app": "db"}
			must.NoError(t, st.UpsertJob(structs.MsgTypeTestSetup, 11, nil, alloc.Job))
			must.NoError(t, st.UpsertAllocs(structs.MsgTypeTestSetup, 12, []*structs.Allocation{alloc}))

			eval := mock.BlockedEval()
			eval.EscapedComputedClass, eval.SnapshotIndex = false, 20
			tc.waits(eval, node.ComputedClass)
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
			out, err := st.AllocByID(nil, alloc.ID)
			must.NoError(t, err)
			must.True(t, out.ClientTerminalStatus())
			must.Wait(t, wait.InitialSuccess(
				wait.BoolFunc(func() bool { return fsm.blockedEvals.Stats().TotalBlocked == 0 }),
				wait.Timeout(2*time.Second), wait.Gap(10*time.Millisecond)),
				must.Sprint("the evaluation still waits"))
		})
	}
}

// Allocations that end together, on nodes of two classes and on one that is gone, wake who
// waits for one of the classes, for a quota of any of them, and for one of the nodes.
func TestFSM_EndedTogether_Unblocks(t *testing.T) {
	ci.Parallel(t)
	fsm := testFSM(t)
	fsm.blockedEvals.SetEnabled(true)
	st := fsm.State()
	var specs []*structs.QuotaSpec
	for _, name := range []string{"qa", "qb", "qc"} {
		specs = append(specs, &structs.QuotaSpec{Name: name, Limits: []*structs.QuotaLimit{{Region: "global", RegionLimit: &structs.Resources{CPU: 1}}}})
	}
	must.NoError(t, st.UpsertQuotaSpecs(structs.MsgTypeTestSetup, 8, specs))
	must.NoError(t, st.UpsertNamespaces(9, []*structs.Namespace{{Name: "a", Quota: "qa"}, {Name: "b", Quota: "qb"}, {Name: "c", Quota: "qc"}}))
	var ended []*structs.Allocation
	end := func(namespace, nodeID string) {
		alloc := mock.Alloc()
		alloc.Namespace, alloc.NodeID, alloc.ClientStatus = namespace, nodeID, structs.AllocClientStatusLost
		alloc.Job.Namespace = namespace
		ended = append(ended, alloc)
	}
	ids := make([]string, 4)
	for i := range ids {
		node := mock.Node()
		node.ComputedClass = []string{"v1:1", "v1:1", "v1:2", "v1:2"}[i]
		ids[i] = node.ID
		must.NoError(t, st.UpsertNode(structs.MsgTypeTestSetup, uint64(10+i), node))
		end([]string{"a", "a", "b", "b"}[i], node.ID)
	}
	end("c", uuid.Generate())
	must.NoError(t, st.UpsertAllocs(structs.MsgTypeTestSetup, 20, ended))

	block := func(name string, change func(*structs.Evaluation)) {
		eval := mock.BlockedEval()
		eval.ID, eval.JobID, eval.EscapedComputedClass, eval.SnapshotIndex = name, name, false, 25
		eval.ClassEligibility = map[string]bool{"v1:1": false, "v1:2": false}
		eval.FailedTGAllocs = map[string]*structs.AllocMetric{"web": {NodesExhausted: 1}}
		change(eval)
		fsm.blockedEvals.Block(eval)
	}
	for _, class := range []string{"v1:1", "v1:2"} {
		block(class, func(e *structs.Evaluation) { e.ClassEligibility[class] = true })
	}
	for _, quota := range []string{"qa", "qb", "qc", "other"} {
		block(quota, func(e *structs.Evaluation) {
			e.QuotaLimitReached = quota
			e.FailedTGAllocs["web"] = &structs.AllocMetric{QuotaExhausted: []string{"cpu exhausted (2 > 1)"}}
		})
	}
	for i, id := range append(slices.Clone(ids), uuid.Generate()) {
		block(fmt.Sprint("system", i), func(e *structs.Evaluation) { e.Type, e.NodeID = structs.JobTypeSystem, id })
	}

	must.NoError(t, fsm.unblockEnded(ended, 30))
	var left []string
	_ = wait.InitialSuccess(wait.BoolFunc(func() bool {
		b := fsm.blockedEvals
		b.l.RLock()
		defer b.l.RUnlock()
		left = nil
		for id := range b.jobs {
			left = append(left, id.ID)
		}
		slices.Sort(left)
		return slices.Equal(left, []string{"other", "system4"})
	}), wait.Timeout(2*time.Second), wait.Gap(10*time.Millisecond)).Run()
	must.Eq(t, []string{"other", "system4"}, left, must.Sprint("these still wait"))
}

// A quota that has nothing to do with an evaluation changes while the scheduler has it. The
// evaluation, which waits for room on a node, has nothing new to try.
func TestBlockedEvals_OtherQuotaMeanwhile(t *testing.T) {
	ci.Parallel(t)
	blocked, broker := testBlockedEvals(t)
	blocked.UnblockQuota("other", 1000)
	eval := mock.BlockedEval()
	eval.EscapedComputedClass, eval.SnapshotIndex = false, 999
	eval.ClassEligibility = map[string]bool{"v1:1": true}
	eval.FailedTGAllocs = map[string]*structs.AllocMetric{"web": {NodesExhausted: 1}}
	blocked.Block(eval)
	must.Eq(t, 1, blocked.Stats().TotalBlocked)
	must.Zero(t, broker.Stats().TotalReady)
}

// A quota has no room for the cores of a group on the nodes there are. While the scheduler
// has the evaluation, only another node can change that, or the quota itself.
func TestBlockedEvals_CoresOverQuotaMeanwhile(t *testing.T) {
	ci.Parallel(t)
	for _, tc := range []struct {
		name   string
		change func(*BlockedEvals)
		again  bool
	}{
		{"new class", func(b *BlockedEvals) { b.Unblock("v1:2", 1000) }, true},
		{"node of the class", func(b *BlockedEvals) { b.Unblock("v1:1", 1000) }, true},
		{"its quota", func(b *BlockedEvals) { b.UnblockQuota("q", 1000) }, true},
		{"end of an allocation", func(b *BlockedEvals) { b.UnblockClassAndQuota("v1:1", "", 1000) }, false},
		{"end of an allocation, new class", func(b *BlockedEvals) { b.UnblockClassAndQuota("v1:2", "other", 1000) }, false},
		{"another quota", func(b *BlockedEvals) { b.UnblockQuota("other", 1000) }, false},
	} {
		for _, escaped := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s, escaped %v", tc.name, escaped), func(t *testing.T) {
				blocked, broker := testBlockedEvals(t)
				tc.change(blocked)
				// The tracker works off a change in the background, and it must not find
				// the evaluation: when it takes the next one, it is done with this one.
				blocked.UnblockQuota("next", 1000)
				must.Wait(t, wait.InitialSuccess(wait.BoolFunc(func() bool { return len(blocked.capacityChangeCh) == 0 }),
					wait.Timeout(5*time.Second), wait.Gap(100*time.Microsecond)))
				eval := mock.BlockedEval()
				eval.EscapedComputedClass, eval.SnapshotIndex, eval.QuotaLimitReached = escaped, 999, "q"
				eval.ClassEligibility = map[string]bool{"v1:1": true}
				eval.FailedTGAllocs = map[string]*structs.AllocMetric{"web": {QuotaExhausted: []string{"cpu exhausted (9000 > 5000)"},
					NodesFiltered: 1, ConstraintFiltered: map[string]int{"quota exhausted": 1}}}
				blocked.Block(eval)
				must.Eq(t, tc.again, broker.Stats().TotalReady == 1)
				must.Eq(t, !tc.again, blocked.Stats().TotalBlocked == 1)
			})
		}
	}
}
