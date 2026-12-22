// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package scheduler

import (
	"fmt"
	"testing"

	"github.com/bacanoo-io/norca/norca/ci"
	"github.com/bacanoo-io/norca/norca/helper/pointer"
	"github.com/bacanoo-io/norca/norca/helper/testlog"
	"github.com/bacanoo-io/norca/norca/norca/mock"
	"github.com/bacanoo-io/norca/norca/norca/state"
	"github.com/bacanoo-io/norca/norca/norca/structs"
	"github.com/shoenig/test/must"
)

// simRack is the node property the tests use as a rack.
const simRack = "${meta.rack}"

// simNode returns a ready node in the rack.
func simNode(rack string) *structs.Node {
	node := mock.Node()
	node.Name = "node-" + rack
	node.Meta["rack"] = rack
	return node
}

// simUpsertNodes stores the nodes, with the computed class of what they are.
func simUpsertNodes(t testing.TB, h *Harness, nodes ...*structs.Node) {
	t.Helper()
	for _, node := range nodes {
		must.NoError(t, node.ComputeClass())
		must.NoError(t, h.State.UpsertNode(structs.MsgTypeTestSetup, h.NextIndex(), node))
	}
}

// simUpsertJob stores the job and returns it as it is stored.
func simUpsertJob(t testing.TB, h *Harness, job *structs.Job) *structs.Job {
	t.Helper()
	must.NoError(t, h.State.UpsertJob(structs.MsgTypeTestSetup, h.NextIndex(), nil, job))
	stored, err := h.State.JobByID(nil, job.Namespace, job.ID)
	must.NoError(t, err)
	return stored
}

// simUpsertAllocs stores the allocations.
func simUpsertAllocs(t testing.TB, h *Harness, allocs ...*structs.Allocation) {
	t.Helper()
	must.NoError(t, h.State.UpsertAllocs(structs.MsgTypeTestSetup, h.NextIndex(), allocs))
}

// newSim returns a simulation on a snapshot of the state of the harness.
func newSim(t testing.TB, h *Harness) *PlacementSim {
	t.Helper()
	snap, err := h.State.Snapshot()
	must.NoError(t, err)
	return NewPlacementSim(testlog.HCLogger(t), snap)
}

// simCheck starts the checks of the allocation.
func simCheck(t testing.TB, sim *PlacementSim, alloc *structs.Allocation) *PlacementCheck {
	t.Helper()
	check, err := sim.Allocation(alloc)
	must.NoError(t, err)
	return check
}

// simMove places the allocation on the node, which must be feasible for it.
func simMove(t testing.TB, sim *PlacementSim, alloc *structs.Allocation, node *structs.Node) {
	t.Helper()
	check := simCheck(t, sim, alloc)
	p := check.On(node)
	must.True(t, p.Feasible, must.Sprint(p.Reason))
	sim.Place(check, p)
}

// mustFeasible asserts that the node is feasible.
func mustFeasible(t testing.TB, check *PlacementCheck, node *structs.Node) Placement {
	t.Helper()
	p := check.On(node)
	must.Eq(t, "", p.Reason)
	must.True(t, p.Feasible)
	must.Eq(t, node.ID, p.NodeID)
	return p
}

// mustRefused asserts that the node is refused for a reason that contains the
// text.
func mustRefused(t testing.TB, check *PlacementCheck, node *structs.Node, reason string) {
	t.Helper()
	p := check.On(node)
	must.False(t, p.Feasible)
	must.StrContains(t, p.Reason, reason)
	must.Eq(t, Placement{NodeID: node.ID, Reason: p.Reason}, p)
}

// simStaticPort gives the group of the job a static port.
func simStaticPort(job *structs.Job, port int) {
	job.TaskGroups[0].Networks = structs.Networks{{
		Mode: "host", ReservedPorts: []structs.Port{{Label: "http", Value: port, HostNetwork: "default"}},
	}}
}

// simUsePort makes the allocation use the port of its node.
func simUsePort(alloc *structs.Allocation, port int) {
	alloc.AllocatedResources.Shared.Ports = structs.AllocatedPorts{
		{Label: "http", Value: port, HostIP: "192.168.0.100"},
	}
}

// simDevices gives the node n instances of a device.
func simDevices(node *structs.Node, n int) {
	device := &structs.NodeDeviceResource{Vendor: "nvidia", Type: "gpu", Name: "1080ti"}
	for i := range n {
		device.Instances = append(device.Instances,
			&structs.NodeDevice{ID: fmt.Sprintf("%s-gpu-%d", node.ID, i), Healthy: true})
	}
	node.NodeResources.Devices = []*structs.NodeDeviceResource{device}
}

// simUseDevice makes the allocation use the first n device instances of the
// node.
func simUseDevice(alloc *structs.Allocation, node *structs.Node, n int) {
	device := node.NodeResources.Devices[0]
	used := &structs.AllocatedDeviceResource{Vendor: device.Vendor, Type: device.Type, Name: device.Name}
	for _, instance := range device.Instances[:n] {
		used.DeviceIDs = append(used.DeviceIDs, instance.ID)
	}
	for _, task := range alloc.AllocatedResources.Tasks {
		task.Devices = []*structs.AllocatedDeviceResource{used}
	}
}

// simCSIPlugin runs a healthy node plugin on the node, in the topology of its
// rack.
func simCSIPlugin(node *structs.Node) *structs.CSIInfo {
	info := &structs.CSIInfo{PluginID: "foo", Healthy: true, NodeInfo: &structs.CSINodeInfo{
		ID: node.ID, MaxVolumes: 10,
		AccessibleTopology: &structs.CSITopology{Segments: map[string]string{"rack": node.Meta["rack"]}},
	}}
	node.CSINodePlugins = map[string]*structs.CSIInfo{"foo": info}
	return info
}

// simScenario is a job with one allocation on the draining node old, and the
// two other nodes of the cluster: the replacement may go to good and not to
// bad.
type simScenario struct {
	job            *structs.Job
	alloc          *structs.Allocation
	old, good, bad *structs.Node

	// others are more allocations, of the job or of other ones.
	others []*structs.Allocation
	volume *structs.CSIVolume
}

// otherAlloc adds an allocation of another job on the node.
func (s *simScenario) otherAlloc(node *structs.Node, app string) *structs.Allocation {
	alloc := affinityAlloc(affinityJob(app, 1), node, 0, 100)
	s.others = append(s.others, alloc)
	return alloc
}

// sibling adds a second allocation of the job on the node.
func (s *simScenario) sibling(node *structs.Node) {
	s.job.TaskGroups[0].Count = 2
	s.others = append(s.others, affinityAlloc(s.job, node, 1, 100))
}

// csi gives the three nodes a CSI plugin and the job a volume that is
// accessible from the racks of old and good.
func (s *simScenario) csi() {
	for _, node := range []*structs.Node{s.old, s.good, s.bad} {
		simCSIPlugin(node)
	}
	s.volume = structs.NewCSIVolume("vol", 1)
	s.volume.PluginID = "foo"
	s.volume.Namespace = structs.DefaultNamespace
	s.volume.RequestedCapabilities = []*structs.CSIVolumeCapability{{
		AccessMode:     structs.CSIVolumeAccessModeMultiNodeMultiWriter,
		AttachmentMode: structs.CSIVolumeAttachmentModeFilesystem,
	}}
	s.job.TaskGroups[0].Volumes = map[string]*structs.VolumeRequest{"data": {
		Name: "data", Type: structs.VolumeTypeCSI, Source: "vol",
		AccessMode:     structs.CSIVolumeAccessModeMultiNodeMultiWriter,
		AttachmentMode: structs.CSIVolumeAttachmentModeFilesystem,
	}}
}

// simScenarios are the reasons a node is refused for.
var simScenarios = []struct {
	name   string
	setup  func(*simScenario)
	reason string
}{
	{
		name: "job constraint",
		setup: func(s *simScenario) {
			s.job.Constraints = append(s.job.Constraints,
				&structs.Constraint{LTarget: simRack, RTarget: "bad", Operand: "!="})
		},
		reason: "${meta.rack} != bad",
	},
	{
		name: "group constraint",
		setup: func(s *simScenario) {
			s.job.TaskGroups[0].Constraints = append(s.job.TaskGroups[0].Constraints,
				&structs.Constraint{LTarget: simRack, RTarget: "good", Operand: "="})
		},
		reason: "${meta.rack} = good",
	},
	{
		name: "driver",
		setup: func(s *simScenario) {
			delete(s.bad.Drivers, "exec")
			delete(s.bad.Attributes, "driver.exec")
		},
		reason: "missing drivers",
	},
	{
		name:   "datacenter",
		setup:  func(s *simScenario) { s.bad.Datacenter = "dc2" },
		reason: "not in a datacenter of the job",
	},
	{
		name:   "node pool",
		setup:  func(s *simScenario) { s.bad.NodePool = "other" },
		reason: "not in the node pool of the job",
	},
	{
		name:   "node down",
		setup:  func(s *simScenario) { s.bad.Status = structs.NodeStatusDown },
		reason: "node is not ready",
	},
	{
		name:   "ineligible node",
		setup:  func(s *simScenario) { s.bad.SchedulingEligibility = structs.NodeSchedulingIneligible },
		reason: "node is not eligible",
	},
	{
		name: "draining node",
		setup: func(s *simScenario) {
			s.bad.DrainStrategy = &structs.DrainStrategy{}
			s.bad.SchedulingEligibility = structs.NodeSchedulingIneligible
		},
		reason: "node is draining",
	},
	{
		name: "memory exhausted",
		setup: func(s *simScenario) {
			filler := s.otherAlloc(s.bad, "filler")
			for _, task := range filler.AllocatedResources.Tasks {
				task.Memory.MemoryMB = 7800
			}
		},
		reason: "memory",
	},
	{
		name: "static port taken",
		setup: func(s *simScenario) {
			simStaticPort(s.job, 8080)
			simUsePort(s.alloc, 8080)
			simUsePort(s.otherAlloc(s.bad, "filler"), 8080)
		},
		reason: "reserved port collision",
	},
	{
		name: "device missing",
		setup: func(s *simScenario) {
			simDevices(s.old, 1)
			simDevices(s.good, 1)
			simUseDevice(s.alloc, s.old, 1)
			s.job.TaskGroups[0].Tasks[0].Resources.Devices = structs.ResourceDevices{{Name: "gpu", Count: 1}}
		},
		reason: "missing devices",
	},
	{
		name: "device instances used up",
		setup: func(s *simScenario) {
			simDevices(s.old, 1)
			simDevices(s.good, 2)
			simDevices(s.bad, 2)
			simUseDevice(s.alloc, s.old, 1)
			simUseDevice(s.otherAlloc(s.bad, "filler"), s.bad, 2)
			s.job.TaskGroups[0].Tasks[0].Resources.Devices = structs.ResourceDevices{{Name: "gpu", Count: 1}}
		},
		reason: "devices: no devices match request",
	},
	{
		name: "distinct_hosts",
		setup: func(s *simScenario) {
			s.job.Constraints = append(s.job.Constraints, &structs.Constraint{Operand: structs.ConstraintDistinctHosts})
			s.sibling(s.bad)
		},
		reason: "distinct_hosts",
	},
	{
		// The rack of the allocation itself is free for its replacement.
		name: "distinct_property",
		setup: func(s *simScenario) {
			s.good.Meta["rack"] = s.old.Meta["rack"]
			s.job.Constraints = append(s.job.Constraints,
				&structs.Constraint{LTarget: simRack, Operand: structs.ConstraintDistinctProperty})
			s.sibling(s.bad)
		},
		reason: "distinct_property: ${meta.rack}=bad used by 1 allocs",
	},
	{
		name: "required separate",
		setup: func(s *simScenario) {
			s.job.TaskGroups[0].Separate = []*structs.AllocAffinity{{
				Selector: map[string]string{"app": "noisy"}, Scope: simRack, Required: true,
			}}
			s.otherAlloc(s.bad, "noisy")
		},
		reason: "separate",
	},
	{
		name: "CSI topology",
		setup: func(s *simScenario) {
			s.csi()
			s.volume.Topologies = []*structs.CSITopology{
				{Segments: map[string]string{"rack": "old"}},
				{Segments: map[string]string{"rack": "good"}},
			}
		},
		reason: "did not meet topology requirement",
	},
	{
		name: "CSI plugin unhealthy",
		setup: func(s *simScenario) {
			s.csi()
			s.bad.CSINodePlugins["foo"].Healthy = false
		},
		reason: "CSI plugin foo is unhealthy",
	},
	{
		// The hint is about the replacement: the node the allocation leaves
		// is scored all the same.
		name: "migrate hint",
		setup: func(s *simScenario) {
			s.old.Datacenter, s.bad.Datacenter = "dc2", "dc2"
			s.job.Datacenters = []string{"dc1", "dc2"}
			s.alloc.DesiredTransition.MigrateDatacenter = pointer.Of("dc1")
		},
		reason: "migrate hint: datacenter dc1",
	},
	{
		name: "read-only host volume",
		setup: func(s *simScenario) {
			for _, node := range []*structs.Node{s.old, s.good, s.bad} {
				node.HostVolumes = map[string]*structs.ClientHostVolumeConfig{
					"data": {Name: "data", Path: "/data", ReadOnly: node == s.bad},
				}
			}
			s.job.TaskGroups[0].Volumes = map[string]*structs.VolumeRequest{
				"data": {Name: "data", Type: structs.VolumeTypeHost, Source: "data"},
			}
		},
		reason: "missing compatible host volumes",
	},
}

// newSimScenario stores the scenario.
func newSimScenario(t *testing.T, h *Harness, setup func(*simScenario)) *simScenario {
	t.Helper()
	s := &simScenario{
		job:  affinityJob("web", 1),
		old:  simNode("old"),
		good: simNode("good"),
		bad:  simNode("bad"),
	}
	s.old.DrainStrategy = &structs.DrainStrategy{}
	s.old.SchedulingEligibility = structs.NodeSchedulingIneligible
	s.alloc = affinityAlloc(s.job, s.old, 0, 100)
	s.alloc.DesiredTransition.Migrate = pointer.Of(true)
	setup(s)

	simUpsertNodes(t, h, s.old, s.good, s.bad)
	if s.volume != nil {
		must.NoError(t, h.State.UpsertCSIVolume(h.NextIndex(), []*structs.CSIVolume{s.volume}))
	}
	s.job = simUpsertJob(t, h, s.job)
	for _, alloc := range s.others {
		if alloc.JobID != s.job.ID {
			simUpsertJob(t, h, alloc.Job)
		}
	}
	simUpsertAllocs(t, h, append([]*structs.Allocation{s.alloc}, s.others...)...)
	return s
}

func TestPlacementSim_Feasibility(t *testing.T) {
	ci.Parallel(t)

	for _, tc := range simScenarios {
		t.Run(tc.name, func(t *testing.T) {
			h := NewHarness(t)
			s := newSimScenario(t, h, tc.setup)

			check := simCheck(t, newSim(t, h), s.alloc)
			mustRefused(t, check, s.bad, tc.reason)
			p := mustFeasible(t, check, s.good)
			must.MapContainsKey(t, p.Parts, "binpack")

			// The node it runs on drains, and is scored all the same.
			current, err := check.Current()
			must.NoError(t, err)
			must.Eq(t, s.old.ID, current.NodeID)
			must.Eq(t, tc.name != "group constraint", current.Feasible, must.Sprint(current.Reason))
		})
	}
}

// The scheduler itself places the replacement where the simulation says.
func TestPlacementSim_MatchesScheduler(t *testing.T) {
	ci.Parallel(t)

	for _, tc := range simScenarios {
		t.Run(tc.name, func(t *testing.T) {
			h := NewHarness(t)
			s := newSimScenario(t, h, tc.setup)

			plan := replProcess(t, h, s.job, structs.EvalTriggerNodeUpdate)
			must.NotNil(t, plan)
			placed := placedAllocs(plan)
			must.Len(t, 1, placed)
			must.Eq(t, s.alloc.ID, placed[0].PreviousAllocation)
			must.Eq(t, s.good.ID, placed[0].NodeID)

			// The score of the simulation is that of the scheduler.
			p := simCheck(t, NewPlacementSim(testlog.HCLogger(t), simBefore(t, s)), s.alloc).On(s.good)
			meta := placed[0].Metrics.MaxNormScore()
			must.NotNil(t, meta)
			must.Eq(t, meta.NodeID, p.NodeID)
			must.InDelta(t, meta.NormScore, p.Score, 1e-9)
		})
	}
}

// simBefore returns a state with the scenario as it was before the scheduler
// changed the state of its harness.
func simBefore(t *testing.T, s *simScenario) PlacementState {
	t.Helper()
	h := NewHarness(t)
	simUpsertNodes(t, h, s.old, s.good, s.bad)
	if s.volume != nil {
		must.NoError(t, h.State.UpsertCSIVolume(h.NextIndex(), []*structs.CSIVolume{s.volume}))
	}
	simUpsertJob(t, h, s.job.Copy())
	for _, alloc := range s.others {
		if alloc.JobID != s.job.ID {
			simUpsertJob(t, h, alloc.Job.Copy())
		}
	}
	simUpsertAllocs(t, h, append([]*structs.Allocation{s.alloc}, s.others...)...)
	return h.State
}

func TestPlacementSim_NoPlacement(t *testing.T) {
	ci.Parallel(t)

	cases := map[string]func(t *testing.T, h *Harness, job *structs.Job){
		"job purged": func(t *testing.T, h *Harness, job *structs.Job) {
			must.NoError(t, h.State.DeleteJob(h.NextIndex(), job.Namespace, job.ID))
		},
		"job stopped": func(t *testing.T, h *Harness, job *structs.Job) {
			job.Stop = true
			simUpsertJob(t, h, job)
		},
		"group gone": func(t *testing.T, h *Harness, job *structs.Job) {
			job.TaskGroups[0].Name = "other"
			simUpsertJob(t, h, job)
		},
		"group scaled to zero": func(t *testing.T, h *Harness, job *structs.Job) {
			job.TaskGroups[0].Count = 0
			simUpsertJob(t, h, job)
		},
	}
	for name, change := range cases {
		t.Run(name, func(t *testing.T) {
			h := NewHarness(t)
			node := simNode("r0")
			simUpsertNodes(t, h, node)
			job := affinityJob("web", 1)
			alloc := upsertRunning(t, h, job, 100, node)[0]
			change(t, h, job.Copy())

			_, err := newSim(t, h).Allocation(alloc)
			must.ErrorIs(t, err, ErrNoPlacement)
		})
	}
}

func TestPlacementSim_SeesEarlierMoves(t *testing.T) {
	ci.Parallel(t)

	cases := []struct {
		name   string
		setup  func(job *structs.Job, nodes []*structs.Node, allocs []*structs.Allocation)
		reason string
	}{
		{
			name: "distinct_hosts",
			setup: func(job *structs.Job, _ []*structs.Node, _ []*structs.Allocation) {
				job.Constraints = append(job.Constraints, &structs.Constraint{Operand: structs.ConstraintDistinctHosts})
			},
			reason: "distinct_hosts",
		},
		{
			name: "static port",
			setup: func(job *structs.Job, _ []*structs.Node, allocs []*structs.Allocation) {
				simStaticPort(job, 8080)
				for _, alloc := range allocs {
					simUsePort(alloc, 8080)
				}
			},
			reason: "reserved port collision",
		},
		{
			name: "last device instance",
			setup: func(job *structs.Job, nodes []*structs.Node, allocs []*structs.Allocation) {
				for _, node := range nodes {
					simDevices(node, 1)
				}
				for i, alloc := range allocs {
					simUseDevice(alloc, nodes[i], 1)
				}
				job.TaskGroups[0].Tasks[0].Resources.Devices = structs.ResourceDevices{{Name: "gpu", Count: 1}}
			},
			reason: "devices: no devices match request",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			h := NewHarness(t)
			// The two allocations run on the first two nodes.
			nodes := []*structs.Node{simNode("r0"), simNode("r1"), simNode("r2"), simNode("r3")}
			n2, n3 := nodes[2], nodes[3]
			job := affinityJob("web", 2)
			first, second := affinityAlloc(job, nodes[0], 0, 100), affinityAlloc(job, nodes[1], 1, 100)
			tc.setup(job, nodes, []*structs.Allocation{first, second})
			simUpsertNodes(t, h, nodes...)
			simUpsertJob(t, h, job)
			simUpsertAllocs(t, h, first, second)

			sim := newSim(t, h)
			mustFeasible(t, simCheck(t, sim, second), n2)
			mustRefused(t, simCheck(t, sim, second), nodes[0], tc.reason)

			simMove(t, sim, first, n2)

			check := simCheck(t, sim, second)
			mustRefused(t, check, n2, tc.reason)
			mustFeasible(t, check, n3)
			// The node the first one left is free.
			mustFeasible(t, check, nodes[0])
		})
	}
}

// A simulated move of a job never blocks or frees a node for another job with
// the same group name.
//
// Only the distinct_property row proves that the moves are kept apart: its
// check tells the allocations of a plan apart by their group. The one of
// distinct_hosts compares the job itself, so its row would pass with the
// moves in one plan too; it is here for the result.
func TestPlacementSim_MovesOfOtherJobs(t *testing.T) {
	ci.Parallel(t)

	for name, constraint := range map[string]*structs.Constraint{
		"distinct_hosts":    {Operand: structs.ConstraintDistinctHosts},
		"distinct_property": {LTarget: simRack, Operand: structs.ConstraintDistinctProperty},
	} {
		t.Run(name, func(t *testing.T) {
			h := NewHarness(t)
			old, n2, n3 := simNode("r1"), simNode("r2"), simNode("r3")
			simUpsertNodes(t, h, old, n2, n3)

			job, other := affinityJob("a", 2), affinityJob("b", 2)
			must.Eq(t, job.TaskGroups[0].Name, other.TaskGroups[0].Name)
			job.Constraints = append(job.Constraints, constraint)
			alloc := upsertRunning(t, h, job, 100, old, n3)[0]
			others := upsertRunning(t, h, other, 100, old, n3)

			sim := newSim(t, h)
			for _, moved := range others {
				simMove(t, sim, moved, n2)
			}
			check := simCheck(t, sim, alloc)
			mustFeasible(t, check, n2)
			mustRefused(t, check, n3, name)
		})
	}
}

func TestPlacementSim_Quota(t *testing.T) {
	ci.Parallel(t)

	h, ns := quotaHarness(t, &structs.QuotaLimit{RegionLimit: &structs.Resources{CPU: 1000}})
	old, target := simNode("r0"), simNode("r1")
	simUpsertNodes(t, h, old, target)
	job := affinityJob("web", 2)
	job.Namespace = ns.Name
	allocs := upsertRunning(t, h, job, 500, old, old)

	// The quota is full, and a move frees the usage of its own allocation,
	// also after another move.
	sim := newSim(t, h)
	simMove(t, sim, allocs[0], target)
	mustFeasible(t, simCheck(t, sim, allocs[1]), target)

	// The current version of the job asks for more than the quota leaves.
	job = job.Copy()
	job.TaskGroups[0].Tasks[0].Resources.CPU = 600
	simUpsertJob(t, h, job)
	mustRefused(t, simCheck(t, newSim(t, h), allocs[0]), target, "quota: cpu exhausted (1100 > 1000)")
}

func TestPlacementSim_NetworkPolicy(t *testing.T) {
	ci.Parallel(t)

	h := NewHarness(t)
	old, capable, plain := simNode("r0"), simNode("r1"), simNode("r2")
	capable.Attributes[structs.NetworkPolicyNftablesAttr] = "true"
	simUpsertNodes(t, h, old, capable, plain)
	must.NoError(t, h.State.UpsertNetworkPolicies(structs.MsgTypeTestSetup, h.NextIndex(),
		[]*structs.NetworkPolicy{testSchedNetworkPolicy("req", structs.NetworkPolicyEnforcementRequired)}))
	job := affinityJob("db", 1)
	job.TaskGroups[0].Networks = structs.Networks{{Mode: "bridge"}}
	alloc := upsertRunning(t, h, job, 100, old)[0]

	check := simCheck(t, newSim(t, h), alloc)
	mustFeasible(t, check, capable)
	mustRefused(t, check, plain, "node does not support nftables network policy enforcement")
}

// The partner of a required colocate rule must run on the target already: the
// order of the real moves is not that of the simulation, and a pair that is
// together on the old node could block itself.
func TestPlacementSim_ColocateNeedsSettledPartner(t *testing.T) {
	ci.Parallel(t)

	setup := func(t *testing.T, partnerOnTarget bool) (sim *PlacementSim, alloc, partner *structs.Allocation, target *structs.Node) {
		h := NewHarness(t)
		old, target := simNode("r0"), simNode("r1")
		simUpsertNodes(t, h, old, target)
		on := []*structs.Node{old}
		if partnerOnTarget {
			on = append(on, target)
		}
		partner = upsertRunning(t, h, affinityJob("api", len(on)), 100, on...)[0]
		job := affinityJob("cache", 1)
		job.TaskGroups[0].Colocate = []*structs.AllocAffinity{{
			Selector: map[string]string{"app": "api"}, Scope: "${node.unique.id}", Required: true,
		}}
		alloc = upsertRunning(t, h, job, 100, old)[0]
		return newSim(t, h), alloc, partner, target
	}

	t.Run("partner on the old node", func(t *testing.T) {
		sim, alloc, _, target := setup(t, false)
		mustRefused(t, simCheck(t, sim, alloc), target, "colocate")
	})
	t.Run("partner moved to the target", func(t *testing.T) {
		sim, alloc, partner, target := setup(t, false)
		simMove(t, sim, partner, target)
		mustRefused(t, simCheck(t, sim, alloc), target, "colocate")
	})
	t.Run("partner on the target", func(t *testing.T) {
		sim, alloc, _, target := setup(t, true)
		mustFeasible(t, simCheck(t, sim, alloc), target)
	})

	// A rule that selects its own group lets the first allocation go
	// anywhere. The allocation is the first one only if nothing else matches
	// today, on the old node neither.
	self := []*structs.AllocAffinity{{
		Selector: map[string]string{"app": "api"}, Scope: "${node.unique.id}", Required: true,
	}}
	selfSetup := func(t *testing.T) (h *Harness, old, target *structs.Node, job *structs.Job) {
		h = NewHarness(t)
		old, target = simNode("r0"), simNode("r1")
		simUpsertNodes(t, h, old, target)
		job = affinityJob("api", 1)
		job.TaskGroups[0].Colocate = self
		return h, old, target, job
	}

	t.Run("self-matching, partner of another job", func(t *testing.T) {
		h, old, target, job := selfSetup(t)
		alloc := upsertRunning(t, h, job, 100, old)[0]
		partner := upsertRunning(t, h, affinityJob("api", 1), 100, old)[0]

		sim := newSim(t, h)
		mustRefused(t, simCheck(t, sim, alloc), target, "colocate")
		simMove(t, sim, partner, target)
		mustRefused(t, simCheck(t, sim, alloc), target, "colocate")
	})
	t.Run("self-matching, partner of another group", func(t *testing.T) {
		h, old, target, job := selfSetup(t)
		other := job.TaskGroups[0].Copy()
		other.Name = "other"
		other.Colocate = nil
		job.TaskGroups = append(job.TaskGroups, other)
		alloc, partner := affinityAlloc(job, old, 0, 100), affinityAlloc(job, old, 0, 100)
		partner.TaskGroup = other.Name
		partner.Name = structs.AllocName(job.ID, other.Name, 0)
		simUpsertJob(t, h, job)
		simUpsertAllocs(t, h, alloc, partner)

		sim := newSim(t, h)
		mustRefused(t, simCheck(t, sim, alloc), target, "colocate")
		simMove(t, sim, partner, target)
		mustRefused(t, simCheck(t, sim, alloc), target, "colocate")
	})
	t.Run("self-matching, partner on the target", func(t *testing.T) {
		h, old, target, job := selfSetup(t)
		alloc := upsertRunning(t, h, job, 100, old)[0]
		upsertRunning(t, h, affinityJob("api", 2), 100, old, target)
		mustFeasible(t, simCheck(t, newSim(t, h), alloc), target)
	})
	t.Run("self-matching, the only match", func(t *testing.T) {
		h, old, target, job := selfSetup(t)
		alloc := upsertRunning(t, h, job, 100, old)[0]
		mustFeasible(t, simCheck(t, newSim(t, h), alloc), target)
	})
}

func TestPlacementSim_Scores(t *testing.T) {
	ci.Parallel(t)

	t.Run("affinity to the old node", func(t *testing.T) {
		h := NewHarness(t)
		old, target := simNode("r0"), simNode("r1")
		simUpsertNodes(t, h, old, target)
		job := affinityJob("web", 1)
		job.Affinities = []*structs.Affinity{{LTarget: simRack, RTarget: "r0", Operand: "=", Weight: 100}}
		alloc := upsertRunning(t, h, job, 100, old)[0]
		check := simCheck(t, newSim(t, h), alloc)

		current, err := check.Current()
		must.NoError(t, err)
		must.True(t, current.Feasible)
		must.Eq(t, 1.0, current.Preference())
		must.Eq(t, 1.0, current.Parts["node-affinity"])

		p := mustFeasible(t, check, target)
		must.Eq(t, 0.0, p.Preference())
		must.Greater(t, p.Score, current.Score)
	})

	t.Run("second allocation on the target", func(t *testing.T) {
		h := NewHarness(t)
		old, target := simNode("r0"), simNode("r1")
		simUpsertNodes(t, h, old, target)
		alloc := upsertRunning(t, h, affinityJob("web", 2), 100, old, target)[0]

		p := mustFeasible(t, simCheck(t, newSim(t, h), alloc), target)
		must.Eq(t, -1.0, p.Preference())
		must.Eq(t, -1.0, p.Parts["job-anti-affinity"])
	})

	t.Run("no preferences", func(t *testing.T) {
		h := NewHarness(t)
		old, target := simNode("r0"), simNode("r1")
		simUpsertNodes(t, h, old, target)
		alloc := upsertRunning(t, h, affinityJob("web", 1), 100, old)[0]

		p := mustFeasible(t, simCheck(t, newSim(t, h), alloc), target)
		must.Eq(t, 0.0, p.Preference())
		must.MapLen(t, 1, p.Parts)
		must.Eq(t, p.Score, p.Parts["binpack"])
	})
}

// Current takes the better one of two states for the node of the allocation: with
// the moves so far, and without any. So neither a move that raises the score
// there nor one that lowers it hides what the allocation loses by leaving.
func TestPlacementSim_CurrentSeesMoves(t *testing.T) {
	ci.Parallel(t)

	setup := func(t *testing.T) (*Harness, *structs.Node, *structs.Node) {
		h := NewHarness(t)
		old, target := simNode("r0"), simNode("r1")
		simUpsertNodes(t, h, old, target)
		return h, old, target
	}
	// currentAfter returns the score of alloc on its node before and after the
	// move of other to target, and the answer about its node with the move.
	currentAfter := func(t *testing.T, h *Harness, alloc, other *structs.Allocation, old, target *structs.Node) (before, after, withMove Placement) {
		t.Helper()
		sim := newSim(t, h)
		before, err := simCheck(t, sim, alloc).Current()
		must.NoError(t, err)
		simMove(t, sim, other, target)
		check := simCheck(t, sim, alloc)
		after, err = check.Current()
		must.NoError(t, err)
		return before, after, check.On(old)
	}

	t.Run("a move raises it", func(t *testing.T) {
		h, old, target := setup(t)
		allocs := upsertRunning(t, h, affinityJob("web", 2), 100, old, old)

		before, after, withMove := currentAfter(t, h, allocs[0], allocs[1], old, target)

		must.Eq(t, -1.0, before.Preference())
		must.Eq(t, 0.0, after.Preference())
		must.Eq(t, withMove, after)
	})

	t.Run("a move lowers it", func(t *testing.T) {
		h, old, target := setup(t)
		partner := upsertRunning(t, h, affinityJob("api", 1), 100, old)[0]
		job := affinityJob("cache", 1)
		job.TaskGroups[0].Colocate = []*structs.AllocAffinity{{
			Selector: map[string]string{"app": "api"}, Scope: "${node.unique.id}", Weight: 100,
		}}
		alloc := upsertRunning(t, h, job, 100, old)[0]

		before, after, withMove := currentAfter(t, h, alloc, partner, old, target)

		must.Eq(t, 1.0, before.Preference())
		must.True(t, withMove.Feasible)
		must.Eq(t, 0.0, withMove.Preference())
		must.Eq(t, before, after)
	})

	t.Run("a move leaves it", func(t *testing.T) {
		h, old, target := setup(t)
		alloc := upsertRunning(t, h, affinityJob("web", 1), 100, old)[0]
		other := upsertRunning(t, h, affinityJob("other", 1), 100, old)[0]

		before, after, withMove := currentAfter(t, h, alloc, other, old, target)

		must.Eq(t, before.Preference(), after.Preference())
		must.NotEq(t, before.Score, after.Score, must.Sprint("the node is less full"))
		must.Eq(t, withMove, after)
	})
}

// An earlier move can take away what the allocation needs on its own node. It is
// scored without the moves then: it runs there today.
func TestPlacementSim_CurrentWithoutMoves(t *testing.T) {
	ci.Parallel(t)

	h := NewHarness(t)
	old, target := simNode("r0"), simNode("r1")
	simUpsertNodes(t, h, old, target)
	partner := upsertRunning(t, h, affinityJob("api", 2), 100, old, target)[0]
	job := affinityJob("cache", 1)
	job.TaskGroups[0].Colocate = []*structs.AllocAffinity{{
		Selector: map[string]string{"app": "api"}, Scope: "${node.unique.id}", Required: true,
	}}
	job.Affinities = []*structs.Affinity{{LTarget: simRack, RTarget: "r0", Operand: "=", Weight: 100}}
	alloc := upsertRunning(t, h, job, 100, old)[0]

	sim := newSim(t, h)
	simMove(t, sim, partner, target)
	check := simCheck(t, sim, alloc)
	mustRefused(t, check, old, "colocate")
	mustFeasible(t, check, target)

	current, err := check.Current()

	must.NoError(t, err)
	must.True(t, current.Feasible, must.Sprint(current.Reason))
	must.Eq(t, 1.0, current.Preference())
}

func TestPlacementSim_CurrentNodeGone(t *testing.T) {
	ci.Parallel(t)

	h := NewHarness(t)
	node := simNode("r0")
	alloc := upsertRunning(t, h, affinityJob("web", 1), 100, node)[0]
	_, err := simCheck(t, newSim(t, h), alloc).Current()
	must.ErrorContains(t, err, node.ID)
}

// Every refused node reports its own reason, not that its class was refused
// before.
func TestPlacementSim_ClassReason(t *testing.T) {
	ci.Parallel(t)

	setup := func(t *testing.T, job *structs.Job) (*PlacementCheck, []*structs.Node) {
		h := NewHarness(t)
		old := simNode("r0")
		nodes := []*structs.Node{simNode("r1"), simNode("r1"), simNode("r1")}
		for i, node := range nodes {
			node.Name = fmt.Sprintf("n%d", i)
			delete(node.Drivers, "exec")
			delete(node.Attributes, "driver.exec")
		}
		simUpsertNodes(t, h, append(nodes, old)...)
		must.Eq(t, nodes[0].ComputedClass, nodes[1].ComputedClass)
		alloc := upsertRunning(t, h, job, 100, old)[0]
		return simCheck(t, newSim(t, h), alloc), nodes
	}

	t.Run("driver", func(t *testing.T) {
		check, nodes := setup(t, affinityJob("web", 1))
		for _, node := range nodes {
			mustRefused(t, check, node, "missing drivers")
		}
	})

	// A constraint on a unique property is about one node, not its class.
	t.Run("after a refusal of one node", func(t *testing.T) {
		job := affinityJob("web", 1)
		job.Constraints = append(job.Constraints,
			&structs.Constraint{LTarget: "${node.unique.name}", RTarget: "n0", Operand: "!="})
		check, nodes := setup(t, job)
		mustRefused(t, check, nodes[0], "${node.unique.name} != n0")
		mustRefused(t, check, nodes[1], "missing drivers")
		mustRefused(t, check, nodes[2], "missing drivers")
	})
}

// The health of a driver is not part of the computed class: a node is neither
// refused nor accepted for what another node of its class got.
func TestPlacementSim_DriverHealthInClass(t *testing.T) {
	ci.Parallel(t)

	h := NewHarness(t)
	old, healthy, unhealthy := simNode("r0"), simNode("r1"), simNode("r1")
	unhealthy.Drivers["exec"].Healthy = false
	simUpsertNodes(t, h, old, healthy, unhealthy)
	must.Eq(t, healthy.ComputedClass, unhealthy.ComputedClass)
	alloc := upsertRunning(t, h, affinityJob("web", 1), 100, old)[0]

	t.Run("unhealthy first", func(t *testing.T) {
		check := simCheck(t, newSim(t, h), alloc)
		mustRefused(t, check, unhealthy, "missing drivers")
		mustFeasible(t, check, healthy)
	})
	t.Run("healthy first", func(t *testing.T) {
		check := simCheck(t, newSim(t, h), alloc)
		mustFeasible(t, check, healthy)
		mustRefused(t, check, unhealthy, "missing drivers")
	})
}

// The answer about a node does not depend on the nodes asked about before.
func TestPlacementSim_OrderOfNodes(t *testing.T) {
	ci.Parallel(t)

	h := NewHarness(t)
	old, crowded, unwanted := simNode("r0"), simNode("r1"), simNode("r2")
	simUpsertNodes(t, h, old, crowded, unwanted)
	job := affinityJob("web", 10)
	job.TaskGroups[0].Spreads = []*structs.Spread{{
		Attribute: simRack, Weight: 100,
		SpreadTarget: []*structs.SpreadTarget{
			{Value: "r0", Percent: 90}, {Value: "r1", Percent: 10}, {Value: "r2", Percent: 0},
		},
	}}
	alloc := upsertRunning(t, h, job, 100, old, crowded, crowded, crowded)[0]

	check := simCheck(t, newSim(t, h), alloc)
	before := mustFeasible(t, check, unwanted)
	must.Less(t, -1.0, mustFeasible(t, check, crowded).Parts["allocation-spread"])
	must.Eq(t, before, mustFeasible(t, check, unwanted))
}

func TestPlacementSim_Deterministic(t *testing.T) {
	ci.Parallel(t)

	h := NewHarness(t)
	old := simNode("r0")
	nodes := []*structs.Node{simNode("r0"), simNode("r1"), simNode("r1"), simNode("r2"), simNode("r3"), simNode("r4")}
	simUpsertNodes(t, h, append(nodes, old)...)

	upsertRunning(t, h, affinityJob("noisy", 2), 700, nodes[1], nodes[5])
	job := affinityJob("web", 4)
	job.Affinities = []*structs.Affinity{
		{LTarget: simRack, RTarget: "r0", Operand: "=", Weight: 30},
		{LTarget: simRack, RTarget: "r2", Operand: "=", Weight: 70},
	}
	job.TaskGroups[0].Spreads = []*structs.Spread{{Attribute: simRack, Weight: 100}}
	job.TaskGroups[0].Separate = []*structs.AllocAffinity{
		{Selector: map[string]string{"app": "noisy"}, Scope: "${node.unique.id}", Required: true},
		{Selector: map[string]string{"app": "noisy"}, Scope: simRack, Weight: 50},
	}
	// The stop of the first one leaves its rack with the count 0.
	allocs := upsertRunning(t, h, job, 300, old, nodes[2], nodes[3], nodes[3])

	run := func() []Placement {
		sim := newSim(t, h)
		var out []Placement
		for _, alloc := range allocs[:2] {
			check := simCheck(t, sim, alloc)
			current, err := check.Current()
			must.NoError(t, err)
			out = append(out, current)
			for _, node := range nodes {
				out = append(out, check.On(node))
			}
			sim.Place(check, check.On(nodes[4]))
		}
		return out
	}
	want := run()
	must.Eq(t, 1.0, want[0].Parts["allocation-spread"])
	must.Eq(t, 0.3, want[0].Parts["node-affinity"])
	for range 99 {
		must.Eq(t, want, run())
	}
}

// A simulation writes nothing: neither to the store, nor to the objects it
// shares with it.
func TestPlacementSim_ReadsOnly(t *testing.T) {
	ci.Parallel(t)

	h := NewHarness(t)
	old, n1, n2 := simNode("r0"), simNode("r1"), simNode("r2")
	simUpsertNodes(t, h, old, n1, n2)
	job := affinityJob("web", 2)
	job.Constraints = append(job.Constraints, &structs.Constraint{LTarget: simRack, Operand: structs.ConstraintDistinctProperty})
	job.TaskGroups[0].Tasks[0].Constraints = []*structs.Constraint{{LTarget: "${attr.arch}", RTarget: "x86", Operand: "="}}
	job = simUpsertJob(t, h, job)
	allocs := []*structs.Allocation{affinityAlloc(job, old, 0, 100), affinityAlloc(job, n1, 1, 100)}
	simUpsertAllocs(t, h, allocs...)

	stored := func() []*structs.Allocation {
		iter, err := h.State.Allocs(nil, state.SortDefault)
		must.NoError(t, err)
		var out []*structs.Allocation
		for raw := iter.Next(); raw != nil; raw = iter.Next() {
			out = append(out, raw.(*structs.Allocation))
		}
		return out
	}
	storedJob, err := h.State.JobByID(nil, job.Namespace, job.ID)
	must.NoError(t, err)
	// Slices with room behind their end, as a decoded object has them: an
	// append of the simulation would write into the shared array.
	tg := storedJob.TaskGroups[0]
	tg.Constraints = append(make([]*structs.Constraint, 0, 8), tg.Constraints...)
	for _, alloc := range stored() {
		alloc.AllocStates = append(make([]*structs.AllocState, 0, 8), &structs.AllocState{Value: "running"})
	}
	jobCopy := storedJob.Copy()
	var copies []*structs.Allocation
	for _, alloc := range stored() {
		copies = append(copies, alloc.Copy())
	}
	must.Len(t, 2, copies)
	index, err := h.State.LatestIndex()
	must.NoError(t, err)

	sim := newSim(t, h)
	for _, alloc := range stored() {
		check := simCheck(t, sim, alloc)
		_, err := check.Current()
		must.NoError(t, err)
		check.On(n1)
		p := check.On(n2)
		if p.Feasible {
			sim.Place(check, p)
		}
	}
	must.Len(t, 1, sim.state.moved)

	after, err := h.State.LatestIndex()
	must.NoError(t, err)
	must.Eq(t, index, after)
	must.Eq(t, copies, stored())
	for _, alloc := range stored() {
		must.SliceEmpty(t, nonNil(alloc.AllocStates[len(alloc.AllocStates):cap(alloc.AllocStates)]))
	}
	must.Eq(t, jobCopy, storedJob)
	constraints := storedJob.TaskGroups[0].Constraints
	must.Greater(t, len(constraints), cap(constraints))
	must.SliceEmpty(t, nonNil(constraints[len(constraints):cap(constraints)]))
}

// nonNil returns the elements that are set.
func nonNil[T any](in []*T) []*T {
	var out []*T
	for _, v := range in {
		if v != nil {
			out = append(out, v)
		}
	}
	return out
}

// An allocation moves once in a simulation, since a second check would start
// from a node it has left, and never to a node that was refused.
func TestPlacementSim_MovesOnce(t *testing.T) {
	ci.Parallel(t)

	h := NewHarness(t)
	old, target := simNode("r0"), simNode("r1")
	simUpsertNodes(t, h, old, target)
	alloc := upsertRunning(t, h, affinityJob("web", 1), 100, old)[0]

	sim := newSim(t, h)
	check := simCheck(t, sim, alloc)
	p := mustFeasible(t, check, target)
	sim.Place(check, Placement{NodeID: target.ID, Reason: "memory"})
	must.SliceEmpty(t, sim.state.moved)

	sim.Place(check, p)
	sim.Place(check, p)
	must.Len(t, 1, sim.state.moved)
	_, err := sim.Allocation(alloc)
	must.ErrorContains(t, err, "moved already")
}

// The overlay shows a moved allocation at its new node in every lookup, in
// slices of its own, and hides the allocations of a node.
func TestPlacementSimState(t *testing.T) {
	ci.Parallel(t)

	h := NewHarness(t)
	old, target := simNode("r0"), simNode("r1")
	simUpsertNodes(t, h, old, target)
	job := affinityJob("web", 3)
	allocs := upsertRunning(t, h, job, 100, old, old, target)
	moved := affinityAlloc(job, target, 0, 200)
	moved.ID = allocs[0].ID
	overlay := &placementSimState{PlacementState: h.State}
	overlay.move(moved)

	ids := func(list []*structs.Allocation, err error) map[string]string {
		t.Helper()
		must.NoError(t, err)
		out := make(map[string]string)
		for _, alloc := range list {
			out[alloc.ID] = alloc.NodeID
		}
		must.MapLen(t, len(list), out)
		return out
	}
	onOld := map[string]string{allocs[1].ID: old.ID}
	onTarget := map[string]string{moved.ID: target.ID, allocs[2].ID: target.ID}
	all := map[string]string{moved.ID: target.ID, allocs[1].ID: old.ID, allocs[2].ID: target.ID}

	must.Eq(t, onOld, ids(overlay.AllocsByNode(nil, old.ID)))
	must.Eq(t, onTarget, ids(overlay.AllocsByNode(nil, target.ID)))
	must.Eq(t, onOld, ids(overlay.AllocsByNodeTerminal(nil, old.ID, false)))
	must.Eq(t, onTarget, ids(overlay.AllocsByNodeTerminal(nil, target.ID, false)))
	must.MapEmpty(t, ids(overlay.AllocsByNodeTerminal(nil, target.ID, true)))
	must.Eq(t, all, ids(overlay.AllocsByJob(nil, job.Namespace, job.ID, false)))
	must.MapEmpty(t, ids(overlay.AllocsByJob(nil, job.Namespace, "other", false)))

	got, err := overlay.AllocByID(nil, moved.ID)
	must.NoError(t, err)
	must.Eq(t, target.ID, got.NodeID)
	got, err = overlay.AllocByID(nil, allocs[1].ID)
	must.NoError(t, err)
	must.Eq(t, old.ID, got.NodeID)

	// The caller may reorder and clear the slice.
	list, err := overlay.AllocsByJob(nil, job.Namespace, job.ID, false)
	must.NoError(t, err)
	clear(list)
	must.Eq(t, all, ids(overlay.AllocsByJob(nil, job.Namespace, job.ID, false)))

	hidden := &placementSimState{PlacementState: h.State, hiddenNode: old.ID}
	must.MapEmpty(t, ids(hidden.AllocsByNode(nil, old.ID)))
	must.Eq(t, map[string]string{allocs[2].ID: target.ID}, ids(hidden.AllocsByJob(nil, job.Namespace, job.ID, false)))
}

// A check made before the last Place knows nothing of that move, and says so
// instead of answering.
func TestPlacementSim_StaleCheck(t *testing.T) {
	ci.Parallel(t)

	h := NewHarness(t)
	old, target := simNode("r0"), simNode("r1")
	simUpsertNodes(t, h, old, target)
	allocs := upsertRunning(t, h, affinityJob("web", 2), 100, old, old)

	sim := newSim(t, h)
	stale := simCheck(t, sim, allocs[1])
	p := mustFeasible(t, stale, target)
	simMove(t, sim, allocs[0], target)

	mustRefused(t, stale, target, "older than the last simulated move")
	_, err := stale.Current()
	must.ErrorContains(t, err, "older than the last simulated move")
	sim.Place(stale, p)
	must.Len(t, 1, sim.state.moved)

	simMove(t, sim, allocs[1], target)
	must.Len(t, 2, sim.state.moved)
}

// The scheduler replaces an allocation with the version before the current one
// while that one has unpromoted canaries, also after its deployment failed, and
// while it waits for approval. The simulation says so instead of checking the
// wrong version. Version 0 of the job may run on the node zero only, version 1
// on the node one only: by a unique property, because an evaluation shares the
// results by computed class between the two versions.
func TestPlacementSim_CurrentVersion(t *testing.T) {
	ci.Parallel(t)

	cases := []struct {
		name string

		// canary and gated are of version 1.
		canary int
		gated  bool

		// updated is set when the allocations run version 1 already.
		updated bool

		// alone is set when the group has one allocation, which gets its
		// mark to migrate after the simulation answered: a pass asks before
		// the drain. The other cases have a second allocation that stays, and
		// the mark from the start.
		alone bool

		// deployment changes the deployment of version 1, which runs and has
		// no canaries. Nil for no deployment.
		deployment func(d *structs.Deployment, group *structs.DeploymentState)

		// version is the one the scheduler places.
		version uint64
	}{
		{
			name:   "failed with unpromoted canaries",
			canary: 1,
			deployment: func(d *structs.Deployment, group *structs.DeploymentState) {
				d.Status = structs.DeploymentStatusFailed
				group.DesiredCanaries = 1
			},
			version: 0,
		},
		{
			name:   "running with unpromoted canaries",
			canary: 1,
			deployment: func(_ *structs.Deployment, group *structs.DeploymentState) {
				group.DesiredCanaries = 1
			},
			version: 0,
		},
		{
			name:   "promoted canaries",
			canary: 1,
			deployment: func(_ *structs.Deployment, group *structs.DeploymentState) {
				group.DesiredCanaries = 1
				group.Promoted = true
			},
			version: 1,
		},
		{
			name: "failed without canaries",
			deployment: func(d *structs.Deployment, _ *structs.DeploymentState) {
				d.Status = structs.DeploymentStatusFailed
			},
			version: 1,
		},
		{
			name: "unpromoted canaries of an older version",
			deployment: func(d *structs.Deployment, group *structs.DeploymentState) {
				d.JobVersion = 0
				d.Status = structs.DeploymentStatusFailed
				group.DesiredCanaries = 1
			},
			version: 1,
		},
		{
			name:  "gate waits for approval",
			gated: true,
			deployment: func(d *structs.Deployment, _ *structs.DeploymentState) {
				d.Status = structs.DeploymentStatusPending
				d.Gate = &structs.DeploymentGate{WaitingSince: 1}
			},
			version: 0,
		},
		{
			name: "gate approved",
			deployment: func(d *structs.Deployment, _ *structs.DeploymentState) {
				d.Gate = &structs.DeploymentGate{WaitingSince: 1, Decision: structs.DeploymentGateApproved}
			},
			version: 1,
		},
		{
			name:    "gated without a deployment yet",
			gated:   true,
			version: 0,
		},
		{
			name:    "gated, the only allocation migrates",
			gated:   true,
			alone:   true,
			version: 0,
		},
		{
			name:    "gated without a change",
			gated:   true,
			updated: true,
			version: 1,
		},
		{
			name:    "no deployment",
			version: 1,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			h := NewHarness(t)
			old, zero, one := simNode("old"), simNode("zero"), simNode("one")
			old.DrainStrategy = &structs.DrainStrategy{}
			old.SchedulingEligibility = structs.NodeSchedulingIneligible
			simUpsertNodes(t, h, old, zero, one)

			count := 2
			if tc.alone {
				count = 1
			}
			job := affinityJob("web", count)
			tg := job.TaskGroups[0]
			tg.Update = structs.DefaultUpdateStrategy.Copy()
			tg.Constraints = append(tg.Constraints, &structs.Constraint{LTarget: "${node.unique.name}", RTarget: "node-one", Operand: "!="})
			job = simUpsertJob(t, h, job)
			alloc, sibling := affinityAlloc(job, old, 0, 100), affinityAlloc(job, zero, 1, 100)
			if tc.alone {
				simUpsertAllocs(t, h, alloc)
			} else {
				alloc.DesiredTransition.Migrate = pointer.Of(true)
				simUpsertAllocs(t, h, alloc, sibling)
			}

			job = job.Copy()
			tg = job.TaskGroups[0]
			tg.Constraints[len(tg.Constraints)-1].RTarget = "node-zero"
			tg.Update.Canary = tc.canary
			job.Gated = tc.gated
			job = simUpsertJob(t, h, job)
			must.Eq(t, 1, job.Version)
			if tc.updated {
				alloc, sibling = alloc.Copy(), sibling.Copy()
				alloc.Job, sibling.Job = job, job
				simUpsertAllocs(t, h, alloc, sibling)
			}

			if tc.deployment != nil {
				d := structs.NewDeployment(job, 50)
				group := &structs.DeploymentState{DesiredTotal: 2}
				d.TaskGroups[tg.Name] = group
				tc.deployment(d, group)
				must.NoError(t, h.State.UpsertDeployment(h.NextIndex(), d))
			}

			sim := newSim(t, h)
			check, err := sim.Allocation(alloc)
			target := one
			if tc.version == 0 {
				target = zero
				must.ErrorIs(t, err, ErrNotCurrentVersion)
			} else {
				must.NoError(t, err)
				mustFeasible(t, check, one)
				mustRefused(t, check, zero, "${node.unique.name} != node-zero")
			}

			if tc.alone {
				alloc = alloc.Copy()
				alloc.DesiredTransition.Migrate = pointer.Of(true)
				simUpsertAllocs(t, h, alloc)
			}

			plan := replProcess(t, h, job, structs.EvalTriggerNodeUpdate)
			must.NotNil(t, plan)
			var replacement *structs.Allocation
			for _, placed := range placedAllocs(plan) {
				if placed.PreviousAllocation == alloc.ID {
					replacement = placed
				}
			}
			must.NotNil(t, replacement)
			must.Eq(t, target.ID, replacement.NodeID)
			must.Eq(t, tc.version, replacement.Job.Version)
		})
	}
}
