// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package norca

import (
	"slices"
	"testing"
	"time"

	"github.com/bacanoo-io/norca/norca/ci"
	"github.com/bacanoo-io/norca/norca/helper/pointer"
	"github.com/bacanoo-io/norca/norca/helper/uuid"
	"github.com/bacanoo-io/norca/norca/norca/mock"
	"github.com/bacanoo-io/norca/norca/norca/state"
	"github.com/bacanoo-io/norca/norca/norca/structs"
	"github.com/shoenig/test/must"
	"github.com/shoenig/test/wait"
)

// What a job waits for happens while no tracker is on, as around a change of the leader.
// The restored evaluation is tried again. When something else happened it is not.
func TestBlockedEvals_ChangedBeforeRestore(t *testing.T) {
	ci.Parallel(t)

	oversubscription := func(w *waitServer, on bool) {
		w.setConfig(func(c *structs.SchedulerConfiguration) { c.MemoryOversubscriptionEnabled = on })
	}
	// ofPool registers the node in a node pool with a setting of its own.
	ofPool := func(w *waitServer, on bool) {
		w.apply(structs.NodePoolUpsertRequestType, &structs.NodePoolUpsertRequest{NodePools: []*structs.NodePool{{
			Name: "over", SchedulerConfiguration: &structs.NodePoolSchedulerConfiguration{MemoryOversubscriptionEnabled: &on}}}})
		if w.node.NodePool != "over" {
			w.node = w.node.Copy()
			w.node.NodePool = "over"
			testRegisterNode(w.t, w.s, w.node)
		}
	}
	// memoryMax returns a job that waits for the memory_max of its quota.
	memoryMax := func(w *waitServer) *structs.Job {
		w.apply(structs.QuotaSpecUpsertRequestType, &structs.QuotaSpecUpsertRequest{Quotas: []*structs.QuotaSpec{{Name: "q",
			Limits: []*structs.QuotaLimit{{Region: "global", RegionLimit: &structs.Resources{MemoryMaxMB: 1000}, Allocations: pointer.Of(5)}}}}})
		w.apply(structs.NamespaceUpsertRequestType, &structs.NamespaceUpsertRequest{Namespaces: []*structs.Namespace{{Name: "team", Quota: "q"}}})
		job := affJob("large")
		job.Namespace, job.NodePool = "team", w.node.NodePool
		job.TaskGroups[0].Tasks[0].Resources.MemoryMB, job.TaskGroups[0].Tasks[0].Resources.MemoryMaxMB = 500, 2000
		return job
	}
	// neighbours registers a second node in the rack of the first one, and a job with
	// the app "db" that runs there. It returns a job that a rule keeps out of the rack.
	neighbours := func(w *waitServer) *structs.Job {
		other := mock.Node()
		w.node = w.node.Copy()
		for node, role := range map[*structs.Node]string{w.node: "web", other: "db"} {
			node.Meta["role"], node.Meta["rack"] = role, "r1"
			must.NoError(w.t, node.ComputeClass())
			w.apply(structs.NodeRegisterRequestType, &structs.NodeRegisterRequest{Node: node})
		}
		on := func(job *structs.Job, role string) *structs.Job {
			job.Constraints = []*structs.Constraint{{LTarget: "${meta.role}", RTarget: role, Operand: "="}}
			return job
		}
		for _, app := range []string{"db", "cache"} {
			job := on(affJob(app), "db")
			job.ID = app
			job.TaskGroups[0].ReschedulePolicy = &structs.ReschedulePolicy{}
			for _, task := range job.TaskGroups[0].Tasks {
				task.Meta = map[string]string{"app": "task"} // not touched by the meta of the job
			}
			w.register(job)
			w.placed(job)
		}
		job := on(affJob("web"), "web")
		job.TaskGroups[0].Separate = []*structs.AllocAffinity{{Selector: map[string]string{"app": "db"}, Scope: "${meta.rack}", Required: true}}
		return job
	}
	// end reports the allocation of the job as complete.
	end := func(w *waitServer, jobID string) {
		done := affLiveAllocs(w.t, w.s, &structs.Job{ID: jobID, Namespace: structs.DefaultNamespace})[0].Copy()
		done.ClientStatus = structs.AllocClientStatusComplete
		w.apply(structs.AllocClientUpdateRequestType, &structs.AllocUpdateRequest{Alloc: []*structs.Allocation{done}})
	}

	// filler starts a job "filler", whose end makes room that nobody waits for.
	filler := func(w *waitServer) {
		job := affJob("filler")
		job.ID = "filler"
		job.TaskGroups[0].ReschedulePolicy = &structs.ReschedulePolicy{}
		w.register(job)
		w.placed(job)
	}

	// node registers the node of the server after a change of it.
	node := func(w *waitServer, change func(n *structs.Node)) {
		n := w.node.Copy()
		change(n)
		must.NoError(w.t, n.ComputeClass())
		w.apply(structs.NodeRegisterRequestType, &structs.NodeRegisterRequest{Node: n})
		w.node = n
	}
	mhz := func(shares int64) func(n *structs.Node) {
		return func(n *structs.Node) {
			r := *n.NodeResources
			r.Cpu.CpuShares = shares
			n.NodeResources = &r
		}
	}
	eligibility := func(w *waitServer, value string) {
		w.apply(structs.NodeUpdateEligibilityRequestType, &structs.NodeUpdateEligibilityRequest{NodeID: w.node.ID, Eligibility: value})
	}
	status := func(w *waitServer, value string) {
		w.apply(structs.NodeUpdateStatusRequestType, &structs.NodeUpdateStatusRequest{NodeID: w.node.ID, Status: value})
	}
	drain := func(w *waitServer, strategy *structs.DrainStrategy) {
		w.apply(structs.NodeUpdateDrainRequestType, &structs.NodeUpdateDrainRequest{
			NodeID: w.node.ID, DrainStrategy: strategy, MarkEligible: strategy == nil})
	}
	// elsewhere registers a large node that the job cannot use, and changes it.
	elsewhere := func(w *waitServer) {
		for _, change := range []func(n *structs.Node){
			func(n *structs.Node) { n.Datacenter = "dc9" },
			func(n *structs.Node) { n.NodePool = "other" },
		} {
			n := mock.Node()
			mhz(50000)(n)
			change(n)
			must.NoError(w.t, n.ComputeClass())
			w.apply(structs.NodeRegisterRequestType, &structs.NodeRegisterRequest{Node: n})
		}
	}
	// large returns a job for which the node is too small.
	large := func(*waitServer) *structs.Job {
		job := affJob("large")
		job.TaskGroups[0].Tasks[0].Resources.CPU = 9000 // of 3900 MHz
		return job
	}
	small := func(*waitServer) *structs.Job { return affJob("small") }
	// second returns a job that finds no room as long as the job "first" runs.
	second := func(w *waitServer) *structs.Job {
		first, second := affJob("first"), affJob("second")
		first.ID = "first"
		for _, job := range []*structs.Job{first, second} {
			job.TaskGroups[0].ReschedulePolicy = &structs.ReschedulePolicy{}
			job.TaskGroups[0].Tasks[0].Resources.CPU = 3000 // of 3900 MHz
		}
		w.register(first)
		w.placed(first)
		return second
	}
	quota := func(w *waitServer, name string, allocs int) {
		w.apply(structs.QuotaSpecUpsertRequestType, &structs.QuotaSpecUpsertRequest{Quotas: []*structs.QuotaSpec{{Name: name,
			Limits: []*structs.QuotaLimit{{Region: "global", RegionLimit: &structs.Resources{CPU: 100 * allocs}}}}}})
	}
	namespace := func(w *waitServer, name, quota string) {
		w.apply(structs.NamespaceUpsertRequestType, &structs.NamespaceUpsertRequest{Namespaces: []*structs.Namespace{{Name: name, Quota: quota}}})
	}
	ofTeam := func(id string, mhz int) *structs.Job {
		job := affJob(id)
		job.ID, job.Namespace = id, "team"
		job.TaskGroups[0].ReschedulePolicy = &structs.ReschedulePolicy{}
		job.TaskGroups[0].Tasks[0].Resources.CPU = mhz
		return job
	}
	// overQuota returns a job of 200 MHz with a quota of 300 MHz, of which the job
	// "first" has 200.
	overQuota := func(w *waitServer) *structs.Job {
		quota(w, "q", 3)
		namespace(w, "team", "q")
		first := ofTeam("first", 200)
		w.register(first)
		w.placed(first)
		return ofTeam("second", 200)
	}
	// another starts a job that the quota has room for.
	another := func(w *waitServer) {
		job := ofTeam("tiny", 50)
		w.register(job)
		w.placed(job)
	}

	withVolume := func(*waitServer) *structs.Job {
		job := affJob("web")
		job.TaskGroups[0].Volumes = map[string]*structs.VolumeRequest{"data": {Name: "data", Type: structs.VolumeTypeCSI, Source: "data",
			AccessMode: structs.CSIVolumeAccessModeSingleNodeWriter, AttachmentMode: structs.CSIVolumeAttachmentModeFilesystem}}
		return job
	}
	// controller registers a node with the controller of the plugin "csi".
	controllerID := uuid.Generate()
	controller := func(w *waitServer, healthy bool) {
		n := mock.Node()
		n.ID, n.Meta["role"] = controllerID, "infra"
		n.CSIControllerPlugins = map[string]*structs.CSIInfo{"csi": {PluginID: "csi", Healthy: healthy,
			RequiresControllerPlugin: true, ControllerInfo: &structs.CSIControllerInfo{SupportsAttachDetach: true}}}
		must.NoError(w.t, n.ComputeClass())
		w.apply(structs.NodeRegisterRequestType, &structs.NodeRegisterRequest{Node: n})
	}
	networkPolicy := func(w *waitServer, enforcement string) {
		w.apply(structs.NetworkPolicyUpsertRequestType, &structs.NetworkPolicyUpsertRequest{NetworkPolicies: []*structs.NetworkPolicy{{
			Name: "deny", Namespace: structs.DefaultNamespace, Selector: map[string]string{"app": "web"},
			DefaultDeny: []string{"ingress"}, Enforcement: enforcement}}})
	}
	volume := func(w *waitServer, id string) {
		w.apply(structs.CSIVolumeRegisterRequestType, &structs.CSIVolumeRegisterRequest{
			WriteRequest: structs.WriteRequest{Namespace: structs.DefaultNamespace},
			Volumes: []*structs.CSIVolume{{ID: id, Name: id, Namespace: structs.DefaultNamespace, PluginID: "csi",
				RequestedCapabilities: []*structs.CSIVolumeCapability{{
					AccessMode: structs.CSIVolumeAccessModeSingleNodeWriter, AttachmentMode: structs.CSIVolumeAttachmentModeFilesystem}}}}})
	}

	// priority updates the job "low", whose allocation runs on.
	priority := func(w *waitServer, value int) {
		before := affLiveAllocs(w.t, w.s, &structs.Job{ID: "low", Namespace: structs.DefaultNamespace})[0]
		low := before.Job.Copy()
		low.Priority = value
		w.register(low)
		w.settled(low)
		after := affLiveAllocs(w.t, w.s, low)
		must.Len(w.t, 1, after)
		must.Eq(w.t, before.ID, after[0].ID, must.Sprint("not updated in place"))
		must.Eq(w.t, value, after[0].Job.Priority)
	}

	// preemptible updates the job "low" too, with other meta.
	preemptible := func(w *waitServer, value bool) {
		low := affLiveAllocs(w.t, w.s, &structs.Job{ID: "low", Namespace: structs.DefaultNamespace})[0].Job.Copy()
		low.TaskGroups[0].Preemptible = pointer.Of(value)
		low.Meta = map[string]string{"changed": "yes"}
		w.register(low)
		w.settled(low)
	}

	for name, tc := range map[string]struct {
		waiting func(w *waitServer) *structs.Job // made ready to be registered
		other   func(w *waitServer)              // something that it does not wait for
		change  func(w *waitServer)              // what it waits for
	}{
		"colocate": {
			waiting: func(w *waitServer) *structs.Job {
				job := affJob("web")
				job.TaskGroups[0].Colocate = []*structs.AllocAffinity{{
					Selector: map[string]string{"app": "db"}, Scope: "${node.unique.id}", Required: true}}
				return job
			},
			other: func(w *waitServer) {
				w.apply(structs.NamespaceUpsertRequestType, &structs.NamespaceUpsertRequest{Namespaces: []*structs.Namespace{{Name: "team"}}})
				db := affJob("db")
				db.Namespace = "team"
				w.register(db)
				w.placed(db)
			},
			change: func(w *waitServer) {
				db := affJob("db")
				w.register(db)
				w.placed(db)
			},
		},
		"preemption": {
			waiting: func(w *waitServer) *structs.Job {
				w.setConfig(func(c *structs.SchedulerConfiguration) { c.PreemptionConfig = structs.PreemptionConfig{} })
				low, high := affJob("low"), affJob("high")
				low.Priority, high.Priority = 20, 80
				for _, job := range []*structs.Job{low, high} {
					job.TaskGroups[0].Tasks[0].Resources.CPU = 3000 // of 3900 MHz
				}
				w.register(low)
				w.placed(low)
				return high
			},
			other: func(w *waitServer) {
				w.setConfig(func(c *structs.SchedulerConfiguration) { c.PreemptionConfig.BatchSchedulerEnabled = true })
			},
			change: func(w *waitServer) {
				w.setConfig(func(c *structs.SchedulerConfiguration) { c.PreemptionConfig.ServiceSchedulerEnabled = true })
			},
		},
		"lower priority of a running job": {
			waiting: func(w *waitServer) *structs.Job {
				w.setConfig(func(c *structs.SchedulerConfiguration) { c.PreemptionConfig.ServiceSchedulerEnabled = true })
				low, high := affJob("low"), affJob("high")
				low.ID, low.Priority, high.Priority = "low", 75, 80 // 10 apart are needed
				for _, job := range []*structs.Job{low, high} {
					job.TaskGroups[0].Tasks[0].Resources.CPU = 3000 // of 3900 MHz
				}
				w.register(low)
				w.placed(low)
				return high
			},
			other:  func(w *waitServer) { priority(w, 71) },
			change: func(w *waitServer) { priority(w, 20) },
		},
		"running job may be preempted": {
			waiting: func(w *waitServer) *structs.Job {
				w.setConfig(func(c *structs.SchedulerConfiguration) { c.PreemptionConfig.ServiceSchedulerEnabled = true })
				low, high := affJob("low"), affJob("high")
				low.ID, low.Priority, high.Priority = "low", 20, 80
				low.TaskGroups[0].Preemptible = pointer.Of(false)
				for _, job := range []*structs.Job{low, high} {
					job.TaskGroups[0].Tasks[0].Resources.CPU = 3000 // of 3900 MHz
				}
				w.register(low)
				w.placed(low)
				return high
			},
			other:  func(w *waitServer) { preemptible(w, false) },
			change: func(w *waitServer) { preemptible(w, true) },
		},
		"slower node for a quota on cores": {
			waiting: func(w *waitServer) *structs.Job {
				node(w, func(n *structs.Node) { cores(n, 3000) })
				filler := affJob("filler")
				filler.ID = "filler"
				w.register(filler)
				w.placed(filler)
				w.setQuota("team", 5000)
				job := cpuJob("web", "team", 0)
				job.TaskGroups[0].Tasks[0].Resources.Cores = 3
				return job
			},
			other: func(w *waitServer) {
				done := affLiveAllocs(w.t, w.s, &structs.Job{ID: "filler", Namespace: structs.DefaultNamespace})[0].Copy()
				done.ClientStatus = structs.AllocClientStatusComplete
				w.apply(structs.AllocClientUpdateRequestType, &structs.AllocUpdateRequest{Alloc: []*structs.Allocation{done}})
			},
			change: func(w *waitServer) {
				n := mock.Node()
				cores(n, 1200)
				must.NoError(w.t, n.ComputeClass())
				w.apply(structs.NodeRegisterRequestType, &structs.NodeRegisterRequest{Node: n})
			},
		},
		"memory_max": {
			waiting: func(w *waitServer) *structs.Job {
				oversubscription(w, true)
				return memoryMax(w)
			},
			other: func(w *waitServer) {
				w.setConfig(func(c *structs.SchedulerConfiguration) { c.SchedulerAlgorithm = structs.SchedulerAlgorithmSpread })
			},
			change: func(w *waitServer) { oversubscription(w, false) },
		},
		"memory_max of a node pool": {
			waiting: func(w *waitServer) *structs.Job {
				oversubscription(w, true)
				ofPool(w, true)
				return memoryMax(w)
			},
			other:  func(w *waitServer) { ofPool(w, true) },
			change: func(w *waitServer) { ofPool(w, false) },
		},
		"deleted network policy": {
			waiting: func(w *waitServer) *structs.Job { networkPolicy(w, "required"); return affJob("web") },
			other:   func(w *waitServer) { namespace(w, "others", "") },
			change: func(w *waitServer) {
				w.apply(structs.NetworkPolicyDeleteRequestType, &structs.NetworkPolicyDeleteRequest{
					Names: []string{"deny"}, WriteRequest: structs.WriteRequest{Namespace: structs.DefaultNamespace}})
			},
		},
		"network policy that is not required": {
			waiting: func(w *waitServer) *structs.Job { networkPolicy(w, "required"); return affJob("web") },
			other:   elsewhere,
			change:  func(w *waitServer) { networkPolicy(w, "best_effort") },
		},
		"deleted admin network policy": {
			waiting: func(w *waitServer) *structs.Job {
				w.apply(structs.AdminNetworkPolicyUpsertRequestType, &structs.AdminNetworkPolicyUpsertRequest{
					AdminNetworkPolicies: []*structs.AdminNetworkPolicy{{Name: "deny", Selector: map[string]string{"app": "web"},
						Enforcement: "required"}}})
				return affJob("web")
			},
			other: elsewhere,
			change: func(w *waitServer) {
				w.apply(structs.AdminNetworkPolicyDeleteRequestType, &structs.AdminNetworkPolicyDeleteRequest{Names: []string{"deny"}})
			},
		},
		"end of a neighbour": {
			waiting: neighbours,
			other:   func(w *waitServer) { end(w, "cache") },
			change:  func(w *waitServer) { end(w, "db") },
		},
		"new meta of a neighbour": {
			waiting: neighbours,
			other:   func(w *waitServer) {},
			change: func(w *waitServer) {
				db := affJob("other")
				db.ID = "db"
				db.Constraints = []*structs.Constraint{{LTarget: "${meta.role}", RTarget: "db", Operand: "="}}
				db.TaskGroups[0].ReschedulePolicy = &structs.ReschedulePolicy{}
				for _, task := range db.TaskGroups[0].Tasks {
					task.Meta = map[string]string{"app": "task"}
				}
				before := affLiveAllocs(w.t, w.s, db)
				w.register(db)
				w.settled(db)
				after := affLiveAllocs(w.t, w.s, db)
				must.Len(w.t, 1, after)
				must.Eq(w.t, before[0].ID, after[0].ID, must.Sprint("not updated in place"))
			},
		},
		"new node": {
			waiting: large,
			other:   elsewhere,
			change: func(w *waitServer) {
				n := mock.Node()
				mhz(20000)(n)
				w.apply(structs.NodeRegisterRequestType, &structs.NodeRegisterRequest{Node: n})
			},
		},
		"new node for a job with a unique attribute": {
			waiting: func(w *waitServer) *structs.Job {
				job := large(w)
				job.Constraints = []*structs.Constraint{{LTarget: "${node.unique.name}", RTarget: "none", Operand: "!="}}
				return job
			},
			other:  elsewhere,
			change: func(w *waitServer) { node(w, mhz(20000)) },
		},
		"larger node": {
			waiting: large,
			other: func(w *waitServer) {
				w.apply(structs.UpsertNodeEventsType, &structs.EmitNodeEventsRequest{NodeEvents: map[string][]*structs.NodeEvent{
					w.node.ID: {structs.NewNodeEvent().SetSubsystem("Test").SetMessage("nothing")}}})
			},
			change: func(w *waitServer) { node(w, mhz(20000)) },
		},
		"eligible node": {
			waiting: func(w *waitServer) *structs.Job {
				eligibility(w, structs.NodeSchedulingIneligible)
				return small(w)
			},
			other: func(w *waitServer) {
				eligibility(w, structs.NodeSchedulingIneligible)
				node(w, mhz(20000))
			},
			change: func(w *waitServer) { eligibility(w, structs.NodeSchedulingEligible) },
		},
		"end of a drain": {
			waiting: func(w *waitServer) *structs.Job {
				eligibility(w, structs.NodeSchedulingIneligible)
				return small(w)
			},
			other: func(w *waitServer) {
				drain(w, &structs.DrainStrategy{DrainSpec: structs.DrainSpec{Deadline: time.Hour, IgnoreSystemJobs: true}})
			},
			change: func(w *waitServer) { drain(w, nil) },
		},
		"ready node": {
			waiting: func(w *waitServer) *structs.Job {
				status(w, structs.NodeStatusDown)
				return small(w)
			},
			other:  func(w *waitServer) { status(w, structs.NodeStatusInit) },
			change: func(w *waitServer) { status(w, structs.NodeStatusReady) },
		},
		"new driver": {
			waiting: func(w *waitServer) *structs.Job {
				node(w, func(n *structs.Node) { delete(n.Attributes, "driver.exec"); delete(n.Drivers, "exec") })
				return small(w)
			},
			other: elsewhere,
			change: func(w *waitServer) {
				node(w, func(n *structs.Node) { n.Attributes["driver.exec"] = "1" })
			},
		},
		"new attribute": {
			waiting: func(w *waitServer) *structs.Job {
				job := small(w)
				job.Constraints = []*structs.Constraint{{LTarget: "${attr.zone}", RTarget: "a", Operand: "="}}
				return job
			},
			other:  elsewhere,
			change: func(w *waitServer) { node(w, func(n *structs.Node) { n.Attributes["zone"] = "a" }) },
		},
		"end of an allocation": {
			waiting: second,
			other: func(w *waitServer) {
				first := affLiveAllocs(w.t, w.s, &structs.Job{ID: "first", Namespace: structs.DefaultNamespace})[0].Copy()
				first.ClientStatus = structs.AllocClientStatusRunning
				w.apply(structs.AllocClientUpdateRequestType, &structs.AllocUpdateRequest{Alloc: []*structs.Allocation{first}})
			},
			change: func(w *waitServer) { end(w, "first") },
		},
		"raised quota": {
			waiting: overQuota,
			other: func(w *waitServer) {
				quota(w, "unused", 9)
				another(w)
			},
			change: func(w *waitServer) { quota(w, "q", 5) },
		},
		"end of an allocation of the quota": {
			waiting: overQuota,
			other:   func(w *waitServer) { quota(w, "q", 3) },
			change: func(w *waitServer) {
				done := affLiveAllocs(w.t, w.s, ofTeam("first", 200))[0].Copy()
				done.ClientStatus = structs.AllocClientStatusComplete
				w.apply(structs.AllocClientUpdateRequestType, &structs.AllocUpdateRequest{Alloc: []*structs.Allocation{done}})
			},
		},
		"stopped job of the quota": {
			waiting: overQuota,
			other:   another,
			change: func(w *waitServer) {
				req := &structs.JobDeregisterRequest{JobID: "first", WriteRequest: structs.WriteRequest{Region: "global", Namespace: "team"}}
				must.NoError(w.t, w.s.RPC("Job.Deregister", req, &structs.JobDeregisterResponse{}))
				must.Wait(w.t, wait.InitialSuccess(wait.Timeout(10*time.Second), wait.Gap(20*time.Millisecond),
					wait.BoolFunc(func() bool { return len(affLiveAllocs(w.t, w.s, ofTeam("first", 200))) == 0 })))
			},
		},
		"namespace without the quota": {
			waiting: overQuota,
			other:   func(w *waitServer) { namespace(w, "others", "q") },
			change: func(w *waitServer) {
				namespace(w, "team", "")
				namespace(w, "others", "")
				w.apply(structs.QuotaSpecDeleteRequestType, &structs.QuotaSpecDeleteRequest{Names: []string{"q"}})
			},
		},
		"healthy controller of a volume": {
			waiting: func(w *waitServer) *structs.Job {
				node(w, func(n *structs.Node) {
					n.Meta["role"] = "web"
					n.CSINodePlugins["csi"].RequiresControllerPlugin = true
				})
				controller(w, false)
				volume(w, "data")
				job := withVolume(w)
				job.Constraints = append(job.Constraints, &structs.Constraint{LTarget: "${meta.role}", RTarget: "web", Operand: "="})
				return job
			},
			other:  func(w *waitServer) { controller(w, false) },
			change: func(w *waitServer) { controller(w, true) },
		},
		"healthy driver": {
			waiting: func(w *waitServer) *structs.Job {
				filler(w)
				node(w, func(n *structs.Node) { n.Drivers["exec"].Healthy = false })
				job := affJob("web")
				job.TaskGroups[0].Tasks[0].Driver = "exec"
				return job
			},
			other:  func(w *waitServer) { end(w, "filler") },
			change: func(w *waitServer) { node(w, func(n *structs.Node) { n.Drivers["exec"].Healthy = true }) },
		},
		"host network": {
			waiting: func(w *waitServer) *structs.Job {
				filler(w)
				job := affJob("web")
				job.TaskGroups[0].Networks = structs.Networks{{Mode: "host", DynamicPorts: []structs.Port{{Label: "http", HostNetwork: "public"}}}}
				return job
			},
			other: func(w *waitServer) { end(w, "filler") },
			change: func(w *waitServer) {
				node(w, func(n *structs.Node) {
					r := *n.NodeResources
					r.NodeNetworks = append(slices.Clone(r.NodeNetworks), &structs.NodeNetworkResource{Mode: "host", Device: "eth1",
						Addresses: []structs.NodeNetworkAddress{{Family: structs.NodeNetworkAF_IPv4, Alias: "public", Address: "10.0.0.1"}}})
					n.NodeResources = &r
				})
			},
		},
		"CNI network": {
			waiting: func(w *waitServer) *structs.Job {
				filler(w)
				job := affJob("web")
				job.TaskGroups[0].Networks = structs.Networks{{Mode: "cni/mesh"}}
				return job
			},
			other: func(w *waitServer) { end(w, "filler") },
			change: func(w *waitServer) {
				node(w, func(n *structs.Node) {
					r := *n.NodeResources
					r.Networks = append(slices.Clone(r.Networks), &structs.NetworkResource{Mode: "cni/mesh"})
					n.NodeResources = &r
				})
			},
		},
		"registered volume": {
			waiting: withVolume,
			other:   func(w *waitServer) { volume(w, "other") },
			change:  func(w *waitServer) { volume(w, "data") },
		},
	} {
		t.Run(name, func(t *testing.T) {
			ci.Parallel(t)
			w := newWaitServer(t)
			job := tc.waiting(w)
			w.register(job)
			w.blocked()

			// One that is tried again has the index of that state when it blocks.
			stored, err := w.s.State().EvalByID(nil, w.s.blockedEvals.Evals()[0].ID)
			must.NoError(t, err)
			w.whileOff(func() { tc.other(w) })
			w.blocked()
			w.sleepsOn(func() {})
			must.Eq(t, stored.SnapshotIndex, w.s.blockedEvals.Evals()[0].SnapshotIndex, must.Sprint("tried for nothing"))

			w.whileOff(func() { tc.change(w) })
			w.placed(job)
		})
	}
}

// An update of a job over its quota takes the place of the allocation that it stops: the
// quota needs less room for it than its size.
func TestBlockedEvals_QuotaOfUpdateBeforeRestore(t *testing.T) {
	ci.Parallel(t)
	w := newWaitServer(t)
	w.apply(structs.QuotaSpecUpsertRequestType, &structs.QuotaSpecUpsertRequest{Quotas: []*structs.QuotaSpec{{Name: "q",
		Limits: []*structs.QuotaLimit{{Region: "global", RegionLimit: &structs.Resources{CPU: 300}}}}}})
	w.apply(structs.NamespaceUpsertRequestType, &structs.NamespaceUpsertRequest{Namespaces: []*structs.Namespace{{Name: "team", Quota: "q"}}})
	ofTeam := func(id string, mhz int) *structs.Job {
		job := affJob(id)
		job.ID, job.Namespace = id, "team"
		job.TaskGroups[0].Tasks[0].Resources.CPU = mhz
		return job
	}
	other, updated := ofTeam("other", 50), ofTeam("updated", 200)
	for _, job := range []*structs.Job{other, updated} {
		w.register(job)
		w.placed(job)
	}
	w.register(ofTeam("updated", 260)) // 310 MHz with the other one
	w.blocked()

	w.whileOff(func() {
		done := affLiveAllocs(t, w.s, other)[0].Copy()
		done.ClientStatus = structs.AllocClientStatusComplete
		w.apply(structs.AllocClientUpdateRequestType, &structs.AllocUpdateRequest{Alloc: []*structs.Allocation{done}})
	})
	must.Wait(t, wait.InitialSuccess(wait.Timeout(10*time.Second), wait.Gap(20*time.Millisecond), wait.BoolFunc(func() bool {
		live := affLiveAllocs(t, w.s, updated)
		return len(live) == 1 && live[0].Job.Version == 1
	})), must.Sprint("the update still waits"))
}

// A scheduler can work on a state that is older than the new tracker. What it blocks is
// tried again when a node changed since or an allocation ended on it, also before the
// tracker was on.
func TestBlockedEvals_NoteUnblocks(t *testing.T) {
	ci.Parallel(t)
	store := state.TestStateStore(t)
	node := mock.Node()
	must.NoError(t, store.UpsertNode(structs.MsgTypeTestSetup, 1000, node))
	blocked, broker := testBlockedEvals(t)
	check := func(snapshot uint64, ready int) {
		t.Helper()
		must.NoError(t, newMissedWaits(store, blocked).noteUnblocks())
		eval := mock.BlockedEval()
		eval.ClassEligibility = map[string]bool{node.ComputedClass: true}
		eval.SnapshotIndex = snapshot
		before := broker.Stats().TotalReady
		blocked.Block(eval)
		must.Eq(t, ready, broker.Stats().TotalReady-before, must.Sprintf("snapshot %d", snapshot))
	}
	check(999, 1)
	check(1000, 0)
	for i, status := range []string{structs.AllocClientStatusRunning, structs.AllocClientStatusComplete,
		structs.AllocClientStatusFailed, structs.AllocClientStatusLost} {
		index := uint64(1100 + i)
		alloc := mock.Alloc()
		alloc.NodeID, alloc.ClientStatus = node.ID, status
		must.NoError(t, store.UpsertAllocs(structs.MsgTypeTestSetup, index, []*structs.Allocation{alloc}))
		check(index-1, min(i, 1))
		check(index, 0)
	}
}
