// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package rebalancer

import (
	"context"
	"encoding/hex"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/bacanoo-io/norca/norca/ci"
	"github.com/bacanoo-io/norca/norca/norca/mock"
	"github.com/bacanoo-io/norca/norca/norca/state"
	"github.com/bacanoo-io/norca/norca/norca/structs"
	"github.com/hashicorp/go-memdb"
	"github.com/shoenig/test/must"
)

// viewNow is the time every view of these tests is built at.
var viewNow = time.Date(2026, 12, 21, 12, 0, 0, 0, time.UTC)

// viewHarness is a real state store and the configuration a view is built
// from.
type viewHarness struct {
	t     *testing.T
	store *state.StateStore
	index uint64
	cfg   *Config
}

func newViewHarness(t *testing.T) *viewHarness {
	t.Helper()
	return &viewHarness{t: t, store: state.TestStateStore(t), index: 1000, cfg: DefaultConfig()}
}

func (h *viewHarness) next() uint64 {
	h.index++
	return h.index
}

// addNode stores a ready, eligible node named name, with the ID uid(name),
// in pool x dc. Its
// capacity is that of mock.Node: 4000-100 MHz and 8192-256 MB.
func (h *viewHarness) addNode(name, pool, dc string, mut ...func(*structs.Node)) *structs.Node {
	h.t.Helper()
	n := mock.Node()
	n.ID = uid(name)
	n.Name = name
	n.NodePool = pool
	n.Datacenter = dc
	for _, m := range mut {
		m(n)
	}
	must.NoError(h.t, h.store.UpsertNode(structs.MsgTypeTestSetup, h.next(), n, state.NodeUpsertWithNodePool))
	return n
}

// addNodes stores the nodes <prefix>-1 to <prefix>-<count> in pool x dc.
func (h *viewHarness) addNodes(prefix, pool, dc string, count int) {
	h.t.Helper()
	for i := 1; i <= count; i++ {
		h.addNode(prefix+"-"+string(rune('0'+i)), pool, dc)
	}
}

// newJob returns a service job with the ID id whose group "web" opted in,
// changed by mut. It asks for no ports.
func newJob(id string, mut ...func(*structs.Job)) *structs.Job {
	j := mock.Job()
	j.ID = id
	j.Name = id
	j.TaskGroups[0].Migrate.Rebalance = true
	j.TaskGroups[0].Networks = nil
	for _, m := range mut {
		m(j)
	}
	return j
}

// addJob stores newJob(id, mut...) and returns the stored version.
func (h *viewHarness) addJob(id string, mut ...func(*structs.Job)) *structs.Job {
	h.t.Helper()
	j := newJob(id, mut...)
	must.NoError(h.t, h.store.UpsertJob(structs.MsgTypeTestSetup, h.next(), nil, j))
	stored, err := h.store.JobByID(nil, j.Namespace, j.ID)
	must.NoError(h.t, err)
	return stored
}

// updateJob stores a new version of the stored job, changed by mut.
func (h *viewHarness) updateJob(job *structs.Job, mut func(*structs.Job)) *structs.Job {
	h.t.Helper()
	j := job.Copy()
	mut(j)
	must.NoError(h.t, h.store.UpsertJob(structs.MsgTypeTestSetup, h.next(), nil, j))
	stored, err := h.store.JobByID(nil, j.Namespace, j.ID)
	must.NoError(h.t, err)
	must.Eq(h.t, job.Version+1, stored.Version)
	return stored
}

// addAlloc stores a running allocation with the ID uid(name) of the first
// group of job on the node named nodeName, changed by mut. It uses 500 MHz,
// 256 MB and no ports. The allocation is stored pending first, as the scheduler
// places it; then its server fields are stored, and its client status as
// the client reports it.
func (h *viewHarness) addAlloc(name, nodeName string, job *structs.Job, mut ...func(*structs.Allocation)) *structs.Allocation {
	h.t.Helper()
	a := mock.Alloc()
	a.ID = uid(name)
	a.NodeID = uid(nodeName)
	a.Namespace = job.Namespace
	a.Job = job
	a.JobID = job.ID
	a.TaskGroup = job.TaskGroups[0].Name
	a.Name = structs.AllocName(job.ID, a.TaskGroup, 0)
	a.DesiredStatus = structs.AllocDesiredStatusRun
	a.AllocatedResources.Tasks["web"].Networks = nil
	first := a.Copy()
	for _, m := range mut {
		m(first)
	}
	// An update changes neither of them
	a.PreviousAllocation, a.NextAllocation = first.PreviousAllocation, first.NextAllocation
	must.NoError(h.t, h.store.UpsertAllocs(structs.MsgTypeTestSetup, h.next(), []*structs.Allocation{a.Copy()}))

	a.ClientStatus = structs.AllocClientStatusRunning
	for _, m := range mut {
		m(a)
	}
	must.NoError(h.t, h.store.UpsertAllocs(structs.MsgTypeTestSetup, h.next(), []*structs.Allocation{a.Copy()}))
	must.NoError(h.t, h.store.UpdateAllocsFromClient(structs.MsgTypeTestSetup, h.next(), []*structs.Allocation{a.Copy()}))
	return a
}

// addNodeGroup stores a norca.io/NodeGroup object with the given spec.
func (h *viewHarness) addNodeGroup(name string, spec map[string]any, mut ...func(*structs.CustomObject)) {
	h.t.Helper()
	kind, err := h.store.ObjectKindByName(nil, structs.NodeScalingGroup, structs.NodeGroupKind)
	must.NoError(h.t, err)
	if kind == nil {
		must.NoError(h.t, h.store.UpsertObjectKind(structs.MsgTypeTestSetup, h.next(), &structs.ObjectKind{
			Group: structs.NodeScalingGroup, Kind: structs.NodeGroupKind, Schema: `{"type":"object"}`,
		}))
	}
	obj := &structs.CustomObject{
		ID: "ng-" + name, Group: structs.NodeScalingGroup, Kind: structs.NodeGroupKind, Name: name,
		Generation: 1, Spec: spec,
	}
	for _, m := range mut {
		m(obj)
	}
	must.NoError(h.t, h.store.UpsertCustomObject(structs.MsgTypeTestSetup, h.next(), obj, 0))
}

// view builds the view of the store at viewNow.
func (h *viewHarness) view() *View {
	h.t.Helper()
	v, err := BuildView(h.t.Context(), h.store, h.cfg, viewNow)
	must.NoError(h.t, err)
	return v
}

// uid returns a UUID made of the bytes of name (at most 16), so that the
// IDs sort as the names do.
func uid(name string) string {
	var b [16]byte
	copy(b[:], name)
	h := hex.EncodeToString(b[:])
	return h[0:8] + "-" + h[8:12] + "-" + h[12:16] + "-" + h[16:20] + "-" + h[20:32]
}

// unitKeys returns "<pool>/<datacenter>" of every unit, in their order.
func unitKeys(v *View) []string {
	keys := make([]string, 0, len(v.Units))
	for _, u := range v.Units {
		keys = append(keys, u.Pool+"/"+u.Datacenter)
	}
	return keys
}

// nodeNames returns the names of the nodes of u, in their order.
func nodeNames(u *Unit) []string {
	names := make([]string, 0, len(u.Nodes))
	for _, n := range u.Nodes {
		names = append(names, n.Name)
	}
	return names
}

// viewNode returns the node named name of a unit of v.
func viewNode(t *testing.T, v *View, name string) *Node {
	t.Helper()
	for _, u := range v.Units {
		for _, n := range u.Nodes {
			if n.ID == uid(name) {
				return n
			}
		}
	}
	t.Fatalf("node %s is in no unit of the view", name)
	return nil
}

// pinnedHarness stores the nodes n-1 to n-3 of default x dc1.
func pinnedHarness(t *testing.T) *viewHarness {
	h := newViewHarness(t)
	h.addNodes("n", "default", "dc1", 3)
	return h
}

func TestBuildView_UnitsPerPoolAndDatacenter(t *testing.T) {
	ci.Parallel(t)

	h := newViewHarness(t)
	h.addNodes("d1", "default", "dc1", 3)
	h.addNodes("d2", "default", "dc2", 3)
	h.addNodes("w1", "web", "dc1", 3)
	wantMeasured := []string{"default/dc1", "default/dc2", "web/dc1"}
	measuredKeys := func(v *View) []string {
		var keys []string
		for k := range v.Measured {
			keys = append(keys, k[0]+"/"+k[1])
		}
		slices.Sort(keys)
		return keys
	}

	v := h.view()
	must.Eq(t, []string{"default/dc1", "default/dc2", "web/dc1"}, unitKeys(v))
	must.SliceEmpty(t, v.Skips)
	must.Eq(t, []string{"d1-1", "d1-2", "d1-3"}, nodeNames(v.Units[0]))
	for _, u := range v.Units {
		must.Eq(t, ScopeDatacenter, u.Scope)
		must.Eq(t, Fragmentation(u.Nodes), v.Measured[[2]string{u.Pool, u.Datacenter}])
	}
	must.Eq(t, wantMeasured, measuredKeys(v))
	must.Len(t, 9, v.Nodes)
	must.True(t, slices.IsSortedFunc(v.Nodes, func(a, b *structs.Node) int { return strings.Compare(a.ID, b.ID) }))

	h.cfg.Scope = ScopeRegion
	v = h.view()
	must.Eq(t, []string{"default/*", "web/*"}, unitKeys(v))
	must.Eq(t, []string{"d1-1", "d1-2", "d1-3", "d2-1", "d2-2", "d2-3"}, nodeNames(v.Units[0]))
	for _, u := range v.Units {
		must.Eq(t, ScopeRegion, u.Scope)
	}
	must.Eq(t, wantMeasured, measuredKeys(v))
}

func TestBuildView_UnitSkips(t *testing.T) {
	ci.Parallel(t)

	skip := func(pool, dc string, kind SkipKind, reason string) Skip {
		return Skip{NodePool: pool, Datacenter: dc, Kind: kind, Reason: reason}
	}

	t.Run("node pool not in node_pools", func(t *testing.T) {
		h := newViewHarness(t)
		h.addNodes("d", "default", "dc1", 3)
		h.addNodes("w", "web", "dc1", 3)
		h.cfg.NodePools = []string{"web"}

		v := h.view()
		must.Eq(t, []Skip{skip("default", "dc1", KindNodePools, "node pool not in node_pools")}, v.Skips)
		must.Eq(t, []string{"web/dc1"}, unitKeys(v))
	})

	t.Run("fewer schedulable nodes than min_pool_nodes", func(t *testing.T) {
		h := newViewHarness(t)
		h.addNodes("d", "default", "dc1", 2)
		h.addNode("d-ineligible", "default", "dc1", func(n *structs.Node) {
			n.SchedulingEligibility = structs.NodeSchedulingIneligible
		})
		h.addNode("d-down", "default", "dc1", func(n *structs.Node) { n.Status = structs.NodeStatusDown })

		v := h.view()
		must.Eq(t, []Skip{skip("default", "dc1", KindMinPoolNodes, "2 schedulable nodes, fewer than min_pool_nodes 3")}, v.Skips)
		must.SliceEmpty(t, v.Units)
	})

	t.Run("pool uses the spread algorithm", func(t *testing.T) {
		h := newViewHarness(t)
		h.addNodes("d", "default", "dc1", 3)
		h.addNodes("w", "web", "dc1", 3)
		must.NoError(t, h.store.UpsertNodePools(structs.MsgTypeTestSetup, h.next(), []*structs.NodePool{{
			Name: "web",
			SchedulerConfiguration: &structs.NodePoolSchedulerConfiguration{
				SchedulerAlgorithm: structs.SchedulerAlgorithmSpread,
			},
		}}))

		v := h.view()
		must.Eq(t, []Skip{skip("web", "dc1", KindSpread, "the pool uses the spread algorithm")}, v.Skips)
		must.Eq(t, []string{"default/dc1"}, unitKeys(v))
	})

	t.Run("region uses the spread algorithm", func(t *testing.T) {
		h := newViewHarness(t)
		h.addNodes("d", "default", "dc1", 3)
		h.addNodes("w", "web", "dc1", 3)
		must.NoError(t, h.store.SchedulerSetConfig(h.next(), &structs.SchedulerConfiguration{
			SchedulerAlgorithm: structs.SchedulerAlgorithmSpread,
		}))
		must.NoError(t, h.store.UpsertNodePools(structs.MsgTypeTestSetup, h.next(), []*structs.NodePool{{
			Name: "web",
			SchedulerConfiguration: &structs.NodePoolSchedulerConfiguration{
				SchedulerAlgorithm: structs.SchedulerAlgorithmBinpack,
			},
		}}))

		v := h.view()
		must.Eq(t, []Skip{skip("default", "dc1", KindSpread, "the pool uses the spread algorithm")}, v.Skips)
		must.Eq(t, []string{"web/dc1"}, unitKeys(v))
	})

	t.Run("covered by node group", func(t *testing.T) {
		h := newViewHarness(t)
		h.addNodes("a", "default", "dc1", 3)
		h.addNodes("b", "default", "dc2", 3)
		h.addNodes("c", "default", "dc3", 3)
		h.addNodeGroup("workers-a", map[string]any{"pool": "default", "datacenter": "dc1", "max": float64(3)})
		h.addNodeGroup("workers-b", map[string]any{"pool": "default", "datacenter": "dc2", "max": float64(3), "enabled": false})
		h.addNodeGroup("workers-c", map[string]any{"pool": "default", "datacenter": "dc3", "max": float64(3)},
			func(o *structs.CustomObject) { o.DeletionTime = viewNow.UnixNano() })

		v := h.view()
		must.Eq(t, []Skip{skip("default", "dc1", KindNodeGroup, "covered by node group workers-a")}, v.Skips)
		must.Eq(t, []string{"default/dc2", "default/dc3"}, unitKeys(v))

		h.cfg.Scope = ScopeRegion
		v = h.view()
		must.Eq(t, []Skip{skip("default", "*", KindNodeGroup, "covered by node group workers-a")}, v.Skips)
		must.SliceEmpty(t, v.Units)
	})

	t.Run("node of the unit draining", func(t *testing.T) {
		h := newViewHarness(t)
		h.addNodes("d", "default", "dc1", 3)
		h.addNode("d-9", "default", "dc1", func(n *structs.Node) {
			n.DrainStrategy = &structs.DrainStrategy{}
			n.SchedulingEligibility = structs.NodeSchedulingIneligible
		})

		v := h.view()
		must.Eq(t, []Skip{skip("default", "dc1", KindUnitDraining, "node d-9 of the unit is draining")}, v.Skips)
		must.SliceEmpty(t, v.Units)
	})
}

func TestBuildView_DrainingCountsEverywhere(t *testing.T) {
	ci.Parallel(t)

	h := newViewHarness(t)
	h.addNodes("d", "default", "dc1", 3)
	h.addNodes("w", "web", "dc1", 4)
	must.NoError(t, h.store.UpdateNodeDrain(structs.MsgTypeTestSetup, h.next(), uid("w-2"),
		&structs.DrainStrategy{DrainSpec: structs.DrainSpec{Deadline: time.Hour}}, false, viewNow.Unix(),
		nil, map[string]string{"reason": "maintenance"}, "ops"))

	v := h.view()
	must.Eq(t, 1, v.Draining)
	must.Eq(t, []Skip{{NodePool: "web", Datacenter: "dc1", Kind: KindUnitDraining, Reason: "node w-2 of the unit is draining"}}, v.Skips)
	must.Eq(t, []string{"default/dc1"}, unitKeys(v))

	h.cfg.Scope = ScopeRegion
	v = h.view()
	must.Eq(t, 1, v.Draining)
	must.Eq(t, []Skip{{NodePool: "web", Datacenter: "*", Kind: KindUnitDraining, Reason: "node w-2 of the unit is draining"}}, v.Skips)
	must.Eq(t, []string{"default/*"}, unitKeys(v))
}

// staticPort gives the group of a job the static port 8080.
func staticPort(j *structs.Job) {
	j.TaskGroups[0].Networks = structs.Networks{{
		Mode: "host", ReservedPorts: []structs.Port{{Label: "http", Value: 8080, HostNetwork: "default"}},
	}}
}

// hostVolume gives the group of a job a host volume, which pins it.
func hostVolume(j *structs.Job) {
	j.TaskGroups[0].Volumes = map[string]*structs.VolumeRequest{"data": {
		Name: "data", Type: structs.VolumeTypeHost, Source: "data",
	}}
}

// TestBuildView_Pins checks what ties an allocation to its node, in the
// version it runs and in the current version of its job, and that what the
// scheduler checks on a target does not.
func TestBuildView_Pins(t *testing.T) {
	ci.Parallel(t)

	zoneA := []*structs.CSITopology{{Segments: map[string]string{"zone": "a"}}}

	csi := func(source string, mode structs.CSIVolumeAccessMode) func(*structs.Job) {
		return func(j *structs.Job) {
			j.TaskGroups[0].Volumes = map[string]*structs.VolumeRequest{"data": {
				Name: "data", Type: structs.VolumeTypeCSI, Source: source, AccessMode: mode,
				AttachmentMode: structs.CSIVolumeAttachmentModeFilesystem,
			}}
		}
	}
	claimBy := func(alloc string, mode structs.CSIVolumeClaimMode) map[string]*structs.CSIVolumeClaim {
		return map[string]*structs.CSIVolumeClaim{uid(alloc): {AllocationID: uid(alloc), NodeID: uid("n-1"), Mode: mode}}
	}
	distinct := func(operand string) *structs.Constraint {
		return &structs.Constraint{Operand: operand, LTarget: "${meta.rack}"}
	}

	cases := []struct {
		name   string
		job    func(*structs.Job)
		volume *structs.CSIVolume // stored when set
		alloc  func(*structs.Allocation)
		pin    string // "" for no pin
	}{
		{
			name: "static ports",
			job:  staticPort,
		},
		{
			name: "devices",
			job: func(j *structs.Job) {
				j.TaskGroups[0].Tasks[0].Resources.Devices = structs.ResourceDevices{{Name: "nvidia/gpu", Count: 1}}
			},
		},
		{
			name: "host volumes",
			job:  hostVolume,
			pin:  "host volumes",
		},
		{
			name: "sticky ephemeral disk without migrate",
			job:  func(j *structs.Job) { j.TaskGroups[0].EphemeralDisk.Sticky = true },
			pin:  "a sticky ephemeral disk that does not migrate",
		},
		{
			name: "CSI volume with single-node access",
			job:  csi("vol", structs.CSIVolumeAccessModeSingleNodeWriter),
			pin:  "a CSI volume with single-node or single-writer access",
		},
		{
			name: "CSI volume with multi-node-single-writer access, the writer",
			job:  csi("vol", structs.CSIVolumeAccessModeMultiNodeSingleWriter),
			volume: &structs.CSIVolume{
				ID: "vol", AccessMode: structs.CSIVolumeAccessModeMultiNodeSingleWriter,
				WriteClaims: claimBy("a-1", structs.CSIVolumeClaimWrite),
			},
			pin: "a CSI volume with single-node or single-writer access",
		},
		{
			name: "CSI volume with multi-node-single-writer access, a reader",
			job:  csi("vol", structs.CSIVolumeAccessModeMultiNodeSingleWriter),
			volume: &structs.CSIVolume{
				ID: "vol", AccessMode: structs.CSIVolumeAccessModeMultiNodeSingleWriter,
				ReadClaims:  claimBy("a-1", structs.CSIVolumeClaimRead),
				WriteClaims: claimBy("a-2", structs.CSIVolumeClaimWrite),
			},
		},
		{
			name: "CSI volume with multi-node-multi-writer access, a writer",
			job:  csi("vol", structs.CSIVolumeAccessModeMultiNodeMultiWriter),
			volume: &structs.CSIVolume{
				ID: "vol", AccessMode: structs.CSIVolumeAccessModeMultiNodeMultiWriter,
				WriteClaims: claimBy("a-1", structs.CSIVolumeClaimWrite),
			},
		},
		{
			name:   "CSI volume with topologies",
			job:    csi("vol", structs.CSIVolumeAccessModeMultiNodeMultiWriter),
			volume: &structs.CSIVolume{ID: "vol", Topologies: zoneA},
		},
		{
			name: "CSI volume with requested and returned topologies",
			job:  csi("vol", structs.CSIVolumeAccessModeMultiNodeMultiWriter),
			volume: &structs.CSIVolume{
				ID: "vol", Topologies: zoneA,
				RequestedTopologies: &structs.CSITopologyRequest{Required: zoneA},
			},
		},
		{
			name:   "CSI volume with preferred topologies only",
			job:    csi("vol", structs.CSIVolumeAccessModeMultiNodeMultiWriter),
			volume: &structs.CSIVolume{ID: "vol", RequestedTopologies: &structs.CSITopologyRequest{Preferred: zoneA}},
			pin:    "a CSI volume with requested topologies only",
		},
		{
			name:   "CSI volume with required topologies only",
			job:    csi("vol", structs.CSIVolumeAccessModeMultiNodeMultiWriter),
			volume: &structs.CSIVolume{ID: "vol", RequestedTopologies: &structs.CSITopologyRequest{Required: zoneA}},
			pin:    "a CSI volume with requested topologies only",
		},
		{
			name: "per-alloc CSI volume with requested topologies only",
			job: func(j *structs.Job) {
				csi("vol", structs.CSIVolumeAccessModeMultiNodeMultiWriter)(j)
				j.TaskGroups[0].Volumes["data"].PerAlloc = true
			},
			volume: &structs.CSIVolume{ID: "vol[0]", RequestedTopologies: &structs.CSITopologyRequest{Required: zoneA}},
			pin:    "a CSI volume with requested topologies only",
		},
		{
			name:   "CSI volume without topology and multi-node access",
			job:    csi("vol", structs.CSIVolumeAccessModeMultiNodeMultiWriter),
			volume: &structs.CSIVolume{ID: "vol"},
		},
		{
			name: "distinct_hosts of the job",
			job: func(j *structs.Job) {
				j.Constraints = append(j.Constraints, distinct(structs.ConstraintDistinctHosts))
			},
		},
		{
			name: "distinct_hosts of the group",
			job: func(j *structs.Job) {
				j.TaskGroups[0].Constraints = append(j.TaskGroups[0].Constraints, distinct(structs.ConstraintDistinctHosts))
			},
		},
		{
			name: "distinct_property of the task",
			job: func(j *structs.Job) {
				j.TaskGroups[0].Tasks[0].Constraints = append(j.TaskGroups[0].Tasks[0].Constraints,
					distinct(structs.ConstraintDistinctProperty))
			},
		},
		{
			name: "required separate",
			job: func(j *structs.Job) {
				j.TaskGroups[0].Separate = []*structs.AllocAffinity{{
					Selector: map[string]string{"app": "db"}, Scope: "${node.unique.id}", Required: true,
				}}
			},
		},
		{
			name: "required colocate",
			job: func(j *structs.Job) {
				j.TaskGroups[0].Colocate = []*structs.AllocAffinity{{
					Selector: map[string]string{"app": "db"}, Scope: "${node.unique.id}", Required: true,
				}}
			},
		},
		{
			name: "preferred separate",
			job: func(j *structs.Job) {
				j.TaskGroups[0].Separate = []*structs.AllocAffinity{{
					Selector: map[string]string{"app": "db"}, Scope: "${node.unique.id}", Weight: 50,
				}}
			},
		},
		{
			name:  "client status unknown",
			alloc: func(a *structs.Allocation) { a.ClientStatus = structs.AllocClientStatusUnknown },
			pin:   "client status unknown",
		},
	}
	check := func(t *testing.T, h *viewHarness, pin string) {
		t.Helper()
		v := h.view()
		want := ""
		if pin != "" {
			want = "allocation " + uid("a-1") + " of default/web group web is pinned: " + pin
		}
		must.Eq(t, want, viewNode(t, v, "n-1").NotCandidate)
		must.Eq(t, []string{"n-1", "n-2", "n-3"}, nodeNames(v.Units[0]), must.Sprint("a pinned node is still a target"))
	}
	for _, tc := range cases {
		setup := func(t *testing.T) *viewHarness {
			h := pinnedHarness(t)
			if tc.volume != nil {
				vol := mock.CSIVolume(mock.CSIPlugin())
				vol.ID, vol.Topologies, vol.RequestedTopologies = tc.volume.ID, tc.volume.Topologies, tc.volume.RequestedTopologies
				vol.AccessMode, vol.ReadClaims, vol.WriteClaims = tc.volume.AccessMode, tc.volume.ReadClaims, tc.volume.WriteClaims
				must.NoError(t, h.store.UpsertCSIVolume(h.next(), []*structs.CSIVolume{vol}))
			}
			return h
		}
		if tc.alloc != nil {
			t.Run(tc.name, func(t *testing.T) {
				h := setup(t)
				h.addAlloc("a-1", "n-1", h.addJob("web"), tc.alloc)
				check(t, h, tc.pin)
			})
			continue
		}
		t.Run(tc.name+"/running version", func(t *testing.T) {
			h := setup(t)
			job := h.addJob("web", tc.job)
			h.addAlloc("a-1", "n-1", job)
			h.updateJob(job, func(j *structs.Job) {
				plain := newJob("web")
				j.Constraints, j.TaskGroups = plain.Constraints, plain.TaskGroups
			})
			check(t, h, tc.pin)
		})
		t.Run(tc.name+"/current version", func(t *testing.T) {
			h := setup(t)
			job := h.addJob("web")
			h.addAlloc("a-1", "n-1", job)
			h.updateJob(job, tc.job)
			check(t, h, tc.pin)
		})
	}
}

// A VM with a blocked image does not start again, so its node is not drained.
func TestBuildView_BlockedVMImage(t *testing.T) {
	ci.Parallel(t)
	old, other := "sha256:"+strings.Repeat("a", 64), "sha256:"+strings.Repeat("b", 64)
	vm := func(digest string) func(*structs.Job) {
		return func(j *structs.Job) {
			task := j.TaskGroups[0].Tasks[0]
			task.Driver, task.Config = structs.VMDriver, map[string]any{"image": "company/debian-13", "image_digest": digest}
		}
	}
	noVM := func(j *structs.Job) { vm(old)(j); j.TaskGroups[0].Tasks[0].Driver = "raw_exec" }
	for _, tc := range []struct {
		name             string
		running, current func(*structs.Job)
		pinned           bool
	}{
		{"blocked", vm(old), vm(old), true},
		{"another image", vm(other), vm(other), false},
		{"blocked in the running version", vm(old), vm(other), true},
		{"blocked in the current version", vm(other), vm(old), true},
		{"no VM", noVM, noVM, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := pinnedHarness(t)
			must.NoError(t, h.store.UpsertObjectKind(structs.MsgTypeTestSetup, h.next(), &structs.ObjectKind{
				Group: structs.VMGroup, Kind: structs.VMStoreKind}))
			job := h.addJob("web", tc.running)
			h.addAlloc("a-1", "n-1", job)
			h.updateJob(job, tc.current)
			must.Eq(t, "", viewNode(t, h.view(), "n-1").NotCandidate)

			must.NoError(t, h.store.UpsertCustomObject(structs.MsgTypeTestSetup, h.next(), &structs.CustomObject{
				ID: uid("security"), Group: structs.VMGroup, Kind: structs.VMStoreKind, Name: "security", Generation: 1,
				Spec: map[string]any{"blocked": []any{old}}}, 0))
			n := viewNode(t, h.view(), "n-1")
			if !tc.pinned {
				must.Eq(t, "", n.NotCandidate)
				return
			}
			must.Eq(t, KindPinned, n.NotCandidateKind)
			must.Eq(t, "allocation "+uid("a-1")+" of default/web group web is pinned: the image of a VM is blocked, so it would not start again", n.NotCandidate)
		})
	}
}

func TestBuildView_OptInBothVersions(t *testing.T) {
	ci.Parallel(t)

	optIn := func(on bool) func(*structs.Job) {
		return func(j *structs.Job) { j.TaskGroups[0].Migrate.Rebalance = on }
	}
	refused := "allocation " + uid("a-1") + " of default/web group web does not allow rebalancing"

	cases := []struct {
		name             string
		running, current bool
		want             string
	}{
		{name: "running version opted in, current not", running: true, current: false, want: refused},
		{name: "current version opted in, running not", running: false, current: true, want: refused},
		{name: "both opted in", running: true, current: true, want: ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			h := pinnedHarness(t)
			job := h.addJob("web", optIn(tc.running))
			h.addAlloc("a-1", "n-1", job)
			h.updateJob(job, optIn(tc.current))

			must.Eq(t, tc.want, viewNode(t, h.view(), "n-1").NotCandidate)
		})
	}

	t.Run("job gone", func(t *testing.T) {
		h := pinnedHarness(t)
		job := h.addJob("web")
		h.addAlloc("a-1", "n-1", job)
		must.NoError(t, h.store.DeleteJob(h.next(), job.Namespace, job.ID))

		must.Eq(t, refused, viewNode(t, h.view(), "n-1").NotCandidate)
	})
}

// TestBuildView_Cooldown checks the cooldown rule: a drain of the
// rebalancer or of anyone else counts, a rebalance drain an operator took
// over too, with ACLs on and off; only the node's own shutdown drain does
// not.
func TestBuildView_Cooldown(t *testing.T) {
	ci.Parallel(t)

	rebalance := map[string]string{structs.DrainMetaRebalance: "true"}
	const inCooldown = "in cooldown until 2026-12-21T17:00:00Z"

	cases := []struct {
		name string
		// accessor, meta and startedAt are those of the last drain of n-1,
		// which completed and left the node eligible; self marks the drain
		// as the node's own instead of accessor.
		accessor  string
		self      bool
		meta      map[string]string
		startedAt time.Time
		// takeover updates the drain by takeoverBy before it completes.
		takeover   bool
		takeoverBy string
		// noDrain leaves n-1 without a LastDrain.
		noDrain bool
		want    string
	}{
		{
			name:     "own drain an hour ago",
			accessor: "rebalancer", meta: rebalance, startedAt: viewNow.Add(-time.Hour),
			want: inCooldown,
		},
		{
			name:     "operator drain",
			accessor: "operator", startedAt: viewNow.Add(-time.Hour),
			want: inCooldown,
		},
		{
			name:     "operator drain with the rebalance meta",
			accessor: "operator", meta: rebalance, startedAt: viewNow.Add(-time.Hour),
			want: inCooldown,
		},
		{
			name:     "operator drain with ACLs off",
			accessor: "", startedAt: viewNow.Add(-time.Hour),
			want: inCooldown,
		},
		{
			name:     "rebalance drain taken over by an operator",
			accessor: "rebalancer", meta: rebalance, startedAt: viewNow.Add(-time.Hour),
			takeover: true, takeoverBy: "ops",
			want: inCooldown,
		},
		{
			name:     "rebalance drain taken over with ACLs off",
			accessor: "rebalancer", meta: rebalance, startedAt: viewNow.Add(-time.Hour),
			takeover: true, takeoverBy: "",
			want: inCooldown,
		},
		{
			name:     "rebalancer accessor without the meta",
			accessor: "rebalancer", meta: map[string]string{"reason": "x"}, startedAt: viewNow.Add(-time.Hour),
			want: inCooldown,
		},
		{
			name:     "mark of another node",
			accessor: structs.SelfDrainAccessor(uid("o-1")), startedAt: viewNow.Add(-time.Hour),
			want: inCooldown,
		},
		{
			name: "own shutdown drain",
			self: true, meta: map[string]string{"norca_self_drain": "rec-1"}, startedAt: viewNow.Add(-time.Hour),
		},
		{
			name:     "cooldown over",
			accessor: "rebalancer", meta: rebalance, startedAt: viewNow.Add(-6 * time.Hour),
		},
		{
			name:     "drain seven hours ago",
			accessor: "operator", startedAt: viewNow.Add(-7 * time.Hour),
		},
		{
			name:    "no last drain",
			noDrain: true,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			h := newViewHarness(t)
			h.cfg.NodeCooldown = 6 * time.Hour
			n := h.addNode("n-1", "default", "dc1")
			h.addNodes("o", "default", "dc1", 2)
			job := h.addJob("web")
			h.addAlloc("a-1", "n-1", job)

			// The drain is written as the endpoint and the drainer write it:
			// a node that registers cannot bring a drain of the rebalancer.
			accessor := tc.accessor
			if tc.self {
				accessor = structs.SelfDrainAccessor(n.ID)
			}
			if !tc.noDrain {
				must.NoError(t, h.store.UpdateNodeDrain(structs.MsgTypeTestSetup, h.next(), n.ID,
					&structs.DrainStrategy{}, false, tc.startedAt.Unix(), nil, tc.meta, accessor))
				if tc.takeover {
					must.NoError(t, h.store.UpdateNodeDrain(structs.MsgTypeTestSetup, h.next(), n.ID,
						&structs.DrainStrategy{}, false, tc.startedAt.Add(10*time.Minute).Unix(), nil, nil, tc.takeoverBy))
				}
				must.NoError(t, h.store.BatchUpdateNodeDrain(structs.MsgTypeTestSetup, h.next(), tc.startedAt.Unix(),
					map[string]*structs.DrainUpdate{n.ID: {MarkEligible: true}}, nil))
			}

			got := viewNode(t, h.view(), "n-1")
			must.Eq(t, tc.want, got.NotCandidate)
			if tc.want != "" {
				must.Eq(t, KindCooldown, got.NotCandidateKind)
			}
			if tc.takeover {
				must.Eq(t, tc.takeoverBy, got.Raw.LastDrain.AccessorID)
				must.MapEmpty(t, got.Raw.LastDrain.Meta, must.Sprint("the takeover strips the rebalance meta"))
				must.Eq(t, tc.startedAt, got.Raw.LastDrain.StartedAt, must.Sprint("the takeover keeps the start"))
			}
		})
	}
}

func TestBuildView_ProtectedAndDeployment(t *testing.T) {
	ci.Parallel(t)

	t.Run("protected", func(t *testing.T) {
		h := newViewHarness(t)
		h.addNode("n-1", "default", "dc1", func(n *structs.Node) {
			n.Meta[structs.NodeMetaRebalanceProtect] = "true"
		})
		h.addNodes("o", "default", "dc1", 2)

		must.Eq(t, "protected", viewNode(t, h.view(), "n-1").NotCandidate)
	})

	deployment := func(h *viewHarness, job *structs.Job, status string) {
		d := mock.Deployment()
		d.JobID, d.Namespace, d.JobVersion, d.Status = job.ID, job.Namespace, job.Version, status
		must.NoError(t, h.store.UpsertDeployment(h.next(), d))
	}

	t.Run("active deployment", func(t *testing.T) {
		h := pinnedHarness(t)
		job := h.addJob("web")
		h.addAlloc("a-1", "n-1", job)
		deployment(h, job, structs.DeploymentStatusRunning)

		must.Eq(t, "job default/web has an active deployment", viewNode(t, h.view(), "n-1").NotCandidate)
	})

	t.Run("finished deployment", func(t *testing.T) {
		h := pinnedHarness(t)
		job := h.addJob("web")
		h.addAlloc("a-1", "n-1", job)
		deployment(h, job, structs.DeploymentStatusSuccessful)

		must.Eq(t, "", viewNode(t, h.view(), "n-1").NotCandidate)
	})
}

// TestBuildView_BlockedGroup checks that a node is no candidate when it runs an
// allocation of a group that a blocked evaluation could not place, and only of
// that group.
func TestBuildView_BlockedGroup(t *testing.T) {
	ci.Parallel(t)

	// setup stores a job with the groups web, which runs on n-1, and big.
	setup := func(t *testing.T, mut ...func(*structs.Job)) (*viewHarness, *structs.Job) {
		h := pinnedHarness(t)
		job := h.addJob("app", append([]func(*structs.Job){func(j *structs.Job) {
			big := j.TaskGroups[0].Copy()
			big.Name = "big"
			j.TaskGroups = append(j.TaskGroups, big)
		}}, mut...)...)
		h.addAlloc("a-1", "n-1", job)
		return h, job
	}
	const text = "group default/app/web is blocked: its replacement would not be tried"
	check := func(t *testing.T, h *viewHarness, kind SkipKind, reason string) {
		t.Helper()
		n := viewNode(t, h.view(), "n-1")
		must.Eq(t, reason, n.NotCandidate)
		must.Eq(t, kind, n.NotCandidateKind)
		nv, err := BuildNodeView(h.store, h.cfg, viewNow, uid("n-1"))
		must.NoError(t, err)
		must.Eq(t, reason, nv.Candidate.NotCandidate, must.Sprint("a manual move"))
		must.Eq(t, kind, nv.Candidate.NotCandidateKind)
	}

	t.Run("its own group", func(t *testing.T) {
		h, job := setup(t)
		h.blocked(job, "big", "web")
		check(t, h, KindBlockedGroup, text)
	})

	t.Run("another group of the job", func(t *testing.T) {
		h, job := setup(t)
		h.blocked(job, "big")
		check(t, h, "", "")
	})

	t.Run("the same group of another job", func(t *testing.T) {
		h, _ := setup(t)
		h.blocked(h.addJob("other"), "web")
		check(t, h, "", "")
	})

	// The evaluation was blocked for both groups. It placed web since, and stays
	// blocked for big with the groups it had at first.
	one := func(j *structs.Job) { j.TaskGroups[0].Count = 1 }
	t.Run("it has all its allocations since", func(t *testing.T) {
		h, job := setup(t, one)
		h.blocked(job, "big", "web")
		check(t, h, "", "")
	})

	t.Run("it misses one of two", func(t *testing.T) {
		h, job := setup(t, func(j *structs.Job) { j.TaskGroups[0].Count = 2 })
		h.blocked(job, "big", "web")
		check(t, h, KindBlockedGroup, text)
	})

	// Whether it misses one is not known before the canaries are promoted.
	t.Run("a version that is not placed yet", func(t *testing.T) {
		h, job := setup(t, one)
		h.blocked(job, "web")
		h.deployment(job, structs.DeploymentStatusFailed, func(d *structs.Deployment) {
			d.TaskGroups["web"].DesiredCanaries = 1
		})
		check(t, h, KindBlockedGroup, text)
	})

	// Nor does the simulation know what the scheduler places for such a job.
	t.Run("a sysbatch job", func(t *testing.T) {
		h, job := setup(t, one, func(j *structs.Job) { j.Type = structs.JobTypeSysBatch })
		h.blocked(job, "web")
		check(t, h, KindBlockedGroup, text)
	})

	t.Run("an evaluation that is not blocked any more", func(t *testing.T) {
		h, job := setup(t)
		e, err := h.store.EvalByID(nil, h.blocked(job, "web"))
		must.NoError(t, err)
		e = e.Copy()
		e.Status = structs.EvalStatusCancelled
		must.NoError(t, h.store.UpsertEvals(structs.MsgTypeTestSetup, h.next(), []*structs.Evaluation{e}))
		check(t, h, "", "")
	})

	t.Run("an allocation that stays", func(t *testing.T) {
		h, _ := setup(t)
		sys := h.addJob("sys", func(j *structs.Job) { j.Type = structs.JobTypeSystem })
		h.addAlloc("a-2", "n-1", sys)
		h.blocked(sys, "web")
		check(t, h, "", "")
	})

	t.Run("after the deployment", func(t *testing.T) {
		h, job := setup(t)
		h.blocked(job, "web")
		h.deployment(job, structs.DeploymentStatusRunning)
		check(t, h, KindDeployment, "job default/app has an active deployment")
	})

	t.Run("before a pin", func(t *testing.T) {
		h, job := setup(t, hostVolume)
		h.blocked(job, "web")
		check(t, h, KindBlockedGroup, text)
	})
}

func TestBuildView_SysbatchAndSystem(t *testing.T) {
	ci.Parallel(t)

	jobType := func(typ string) func(*structs.Job) { return func(j *structs.Job) { j.Type = typ } }

	t.Run("running sysbatch allocation", func(t *testing.T) {
		h := pinnedHarness(t)
		h.addAlloc("a-1", "n-1", h.addJob("batch", jobType(structs.JobTypeSysBatch)))

		must.Eq(t, "a sysbatch allocation runs", viewNode(t, h.view(), "n-1").NotCandidate)
	})

	t.Run("complete sysbatch allocation", func(t *testing.T) {
		h := pinnedHarness(t)
		h.addAlloc("a-1", "n-1", h.addJob("batch", jobType(structs.JobTypeSysBatch)),
			func(a *structs.Allocation) { a.ClientStatus = structs.AllocClientStatusComplete })

		n := viewNode(t, h.view(), "n-1")
		must.Eq(t, "", n.NotCandidate)
		must.SliceEmpty(t, n.Allocs)
	})

	csiPlugin := func(j *structs.Job) {
		j.TaskGroups[0].Tasks[0].CSIPluginConfig = &structs.TaskCSIPluginConfig{
			ID: "ebs", Type: structs.CSIPluginTypeNode, MountDir: "/csi",
		}
	}

	t.Run("system allocations stay, CSI plugins of system jobs included", func(t *testing.T) {
		h := pinnedHarness(t)
		sys := h.addJob("sys", jobType(structs.JobTypeSystem), func(j *structs.Job) {
			j.TaskGroups[0].Migrate = nil
		})
		plugin := h.addJob("plugin", jobType(structs.JobTypeSystem), csiPlugin, func(j *structs.Job) {
			j.TaskGroups[0].Migrate = nil
		})
		web := h.addJob("web")
		h.addAlloc("a-1", "n-1", sys)
		h.addAlloc("a-2", "n-1", plugin)
		h.addAlloc("a-3", "n-1", web)

		n := viewNode(t, h.view(), "n-1")
		must.Eq(t, "", n.NotCandidate)
		must.Len(t, 3, n.Allocs)
		must.Eq(t, []bool{true, true, false}, []bool{n.Allocs[0].Stays, n.Allocs[1].Stays, n.Allocs[2].Stays})
	})

	// The drain leaves only system allocations on the node, so a CSI plugin
	// of a service job moves and needs the opt-in like any other.
	t.Run("a service-job plugin without the opt-in makes the node no candidate", func(t *testing.T) {
		h := pinnedHarness(t)
		plugin := h.addJob("plugin", csiPlugin, func(j *structs.Job) {
			j.TaskGroups[0].Migrate.Rebalance = false
		})
		h.addAlloc("a-1", "n-1", plugin)

		n := viewNode(t, h.view(), "n-1")
		must.Eq(t, "allocation "+uid("a-1")+" of default/plugin group web does not allow rebalancing", n.NotCandidate)
		must.Len(t, 1, n.Allocs)
		must.False(t, n.Allocs[0].Stays)
	})
}

func TestBuildView_ReasonOrder(t *testing.T) {
	ci.Parallel(t)

	// setup stores n-1 with a pinned allocation a-1 of the job "pin" and an
	// allocation a-2 of the job "dep" with an active deployment.
	setup := func(t *testing.T, protect bool) *viewHarness {
		h := newViewHarness(t)
		h.addNode("n-1", "default", "dc1", func(n *structs.Node) {
			if protect {
				n.Meta[structs.NodeMetaRebalanceProtect] = "true"
			}
		})
		h.addNodes("o", "default", "dc1", 2)
		h.addAlloc("a-1", "n-1", h.addJob("pin", hostVolume))
		dep := h.addJob("dep")
		h.addAlloc("a-2", "n-1", dep)
		d := mock.Deployment()
		d.JobID, d.Namespace, d.JobVersion = dep.ID, dep.Namespace, dep.Version
		must.NoError(t, h.store.UpsertDeployment(h.next(), d))
		return h
	}

	t.Run("protected first", func(t *testing.T) {
		must.Eq(t, "protected", viewNode(t, setup(t, true).view(), "n-1").NotCandidate)
	})

	t.Run("deployment before a pin of a lower alloc ID", func(t *testing.T) {
		must.Eq(t, "job default/dep has an active deployment", viewNode(t, setup(t, false).view(), "n-1").NotCandidate)
	})

	t.Run("the lower alloc ID of two pinned", func(t *testing.T) {
		h := pinnedHarness(t)
		h.addAlloc("a-3", "n-1", h.addJob("late", hostVolume))
		h.addAlloc("a-1", "n-1", h.addJob("early", func(j *structs.Job) { j.TaskGroups[0].EphemeralDisk.Sticky = true }))

		must.Eq(t, "allocation "+uid("a-1")+" of default/early group web is pinned: a sticky ephemeral disk that does not migrate",
			viewNode(t, h.view(), "n-1").NotCandidate)
	})

	t.Run("sysbatch before an opt-out of a lower alloc ID", func(t *testing.T) {
		h := pinnedHarness(t)
		h.addAlloc("a-1", "n-1", h.addJob("web", func(j *structs.Job) { j.TaskGroups[0].Migrate.Rebalance = false }))
		h.addAlloc("a-2", "n-1", h.addJob("batch", func(j *structs.Job) { j.Type = structs.JobTypeSysBatch }))

		must.Eq(t, "a sysbatch allocation runs", viewNode(t, h.view(), "n-1").NotCandidate)
	})
}

func TestBuildView_Capacity(t *testing.T) {
	ci.Parallel(t)

	h := pinnedHarness(t)
	job := h.addJob("web")
	h.addAlloc("a-1", "n-1", job)
	h.addAlloc("a-2", "n-1", job, func(a *structs.Allocation) {
		a.ClientStatus = structs.AllocClientStatusPending
		a.AllocatedResources.Tasks["web"].Cpu.CpuShares = 1000
		a.AllocatedResources.Tasks["web"].Memory.MemoryMB = 1024
	})
	h.addAlloc("a-3", "n-1", job, func(a *structs.Allocation) { a.ClientStatus = structs.AllocClientStatusComplete })
	h.addAlloc("a-4", "n-1", job, func(a *structs.Allocation) { a.DesiredStatus = structs.AllocDesiredStatusStop })
	h.addAlloc("a-5", "n-2", job, func(a *structs.Allocation) { a.ClientStatus = structs.AllocClientStatusFailed })

	v := h.view()
	n := viewNode(t, v, "n-1")
	must.Eq(t, Resources{CPU: 4000 - 100, MemoryMB: 8192 - 256}, n.Capacity)
	must.Eq(t, Resources{CPU: 1500, MemoryMB: 1280}, n.Used)
	must.Eq(t, []string{uid("a-1"), uid("a-2")}, []string{n.Allocs[0].ID, n.Allocs[1].ID})
	must.Len(t, 2, n.Allocs)
	must.Eq(t, Resources{CPU: 1000, MemoryMB: 1024}, n.Allocs[1].Resources)
	must.Eq(t, Resources{}, viewNode(t, v, "n-2").Used)

	for _, u := range v.Units {
		for _, n := range u.Nodes {
			var sum Resources
			for _, a := range n.Allocs {
				sum.CPU += a.Resources.CPU
				sum.MemoryMB += a.Resources.MemoryMB
			}
			must.Eq(t, sum, n.Used, must.Sprintf("node %s", n.ID))
		}
	}
}

func TestBuildView_AllocDatacenters(t *testing.T) {
	ci.Parallel(t)

	datacenters := func(dcs ...string) func(*structs.Job) {
		return func(j *structs.Job) { j.Datacenters = dcs }
	}

	t.Run("current version", func(t *testing.T) {
		h := pinnedHarness(t)
		job := h.addJob("web", datacenters("dc1"), func(j *structs.Job) {
			j.TaskGroups[0].Migrate.RebalanceScope = structs.RebalanceScopeDatacenter
		})
		stored := h.addAlloc("a-1", "n-1", job)
		h.updateJob(job, func(j *structs.Job) {
			j.Datacenters = []string{"dc1", "dc2"}
			j.TaskGroups[0].Migrate.RebalanceScope = ""
		})

		n := viewNode(t, h.view(), "n-1")
		must.Eq(t, uid("n-1"), n.Raw.ID)
		must.Eq(t, "default", n.Pool)
		must.Eq(t, "dc1", n.Datacenter)
		must.Eq(t, "n-1", n.Name)
		a := n.Allocs[0]
		must.Eq(t, []string{"dc1", "dc2"}, a.Datacenters)
		must.True(t, a.Narrow, must.Sprint("the running version narrows"))
		must.Eq(t, stored.ID, a.Raw.ID)
		must.Eq(t, uint64(0), a.Raw.Job.Version)
		must.Eq(t, "default", a.Namespace)
		must.Eq(t, "web", a.JobID)
		must.Eq(t, "web", a.Group)
	})

	t.Run("job gone", func(t *testing.T) {
		h := pinnedHarness(t)
		job := h.addJob("web", datacenters("dc1", "dc3"))
		h.addAlloc("a-1", "n-1", job)
		must.NoError(t, h.store.DeleteJob(h.next(), job.Namespace, job.ID))

		must.Eq(t, []string{"dc1", "dc3"}, viewNode(t, h.view(), "n-1").Allocs[0].Datacenters)
	})

	t.Run("region targets in the datacenters of the job", func(t *testing.T) {
		h := newViewHarness(t)
		h.cfg.Scope = ScopeRegion
		h.addNodes("a", "default", "dc1", 2)
		h.addNodes("b", "default", "dc2", 2)
		job := h.addJob("web", datacenters("dc1"))
		h.addAlloc("x-1", "a-1", job)
		h.updateJob(job, datacenters("dc2"))

		v := h.view()
		must.Eq(t, []string{"default/*"}, unitKeys(v))
		// b-1 and b-2 fit alike, so the lower ID wins; a-2 would fit as
		// well, but the current version allows only dc2.
		plan, _ := mustEvaluate(t, &Planner{Config: h.cfg}, v.Units[0], viewNode(t, v, "a-1"))
		must.NotNil(t, plan)
		must.Eq(t, []Move{{AllocID: uid("x-1"), TargetNodeID: uid("b-1")}}, plan.Moves)
	})
}

func TestBuildView_StateSnapshot(t *testing.T) {
	ci.Parallel(t)

	h := pinnedHarness(t)
	h.addAlloc("a-1", "n-1", h.addJob("web"))
	snap, err := h.store.Snapshot()
	must.NoError(t, err)

	v, err := BuildView(t.Context(), snap, h.cfg, viewNow)
	must.NoError(t, err)
	must.Eq(t, h.view().Units, v.Units)
}

// canceledRead cancels a context when a view reads the evaluations of a job, and
// counts the jobs it is asked about.
type canceledRead struct {
	StateReader
	cancel context.CancelFunc
	jobs   int
}

func (s *canceledRead) EvalsByJob(ws memdb.WatchSet, namespace, jobID string) ([]*structs.Evaluation, error) {
	s.cancel()
	s.jobs++
	return s.StateReader.EvalsByJob(ws, namespace, jobID)
}

// TestBuildView_Canceled checks that a view whose context ends reads no other node.
func TestBuildView_Canceled(t *testing.T) {
	ci.Parallel(t)

	h := newViewHarness(t)
	h.addNodes("n", "default", "dc1", 3)
	for i := range 3 {
		h.addAlloc(fmt.Sprintf("a-%d", i+1), fmt.Sprintf("n-%d", i+1), h.addJob(fmt.Sprintf("web-%d", i+1)))
	}
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	s := &canceledRead{StateReader: h.store, cancel: cancel}

	v, err := BuildView(ctx, s, h.cfg, viewNow)

	must.ErrorIs(t, err, context.Canceled)
	must.Nil(t, v)
	must.Eq(t, 1, s.jobs)
}

// TestBuildView_SkipKinds checks that the reasons of the view carry their
// kind: the unit skips are those of TestBuildView_UnitSkips, the reasons of a
// node set Node.NotCandidateKind beside the text.
func TestBuildView_SkipKinds(t *testing.T) {
	ci.Parallel(t)

	t.Run("units", func(t *testing.T) {
		h := newViewHarness(t)
		h.cfg.NodePools = []string{"listed"}
		h.addNodes("a", "default", "dc1", 3)
		h.addNodes("b", "listed", "dc1", 2)
		h.addNodes("c", "listed", "dc2", 3)
		h.addNodes("d", "listed", "dc3", 3)
		h.addNodeGroup("workers", map[string]any{"pool": "listed", "datacenter": "dc2"})
		h.addNode("d-9", "listed", "dc3", func(n *structs.Node) {
			n.DrainStrategy = &structs.DrainStrategy{}
			n.SchedulingEligibility = structs.NodeSchedulingIneligible
		})

		kinds := map[[2]string]SkipKind{}
		for _, s := range h.view().Skips {
			kinds[[2]string{s.NodePool, s.Datacenter}] = s.Kind
		}
		must.Eq(t, map[[2]string]SkipKind{
			{"default", "dc1"}: KindNodePools,
			{"listed", "dc1"}:  KindMinPoolNodes,
			{"listed", "dc2"}:  KindNodeGroup,
			{"listed", "dc3"}:  KindUnitDraining,
		}, kinds)
	})

	t.Run("spread", func(t *testing.T) {
		h := newViewHarness(t)
		h.addNodes("w", "web", "dc1", 3)
		must.NoError(t, h.store.UpsertNodePools(structs.MsgTypeTestSetup, h.next(), []*structs.NodePool{{
			Name: "web", SchedulerConfiguration: &structs.NodePoolSchedulerConfiguration{
				SchedulerAlgorithm: structs.SchedulerAlgorithmSpread,
			},
		}}))

		skips := h.view().Skips
		must.Len(t, 1, skips)
		must.Eq(t, KindSpread, skips[0].Kind)
	})

	// node returns the kind and the text of the reason of n-1.
	node := func(t *testing.T, h *viewHarness) (SkipKind, string) {
		t.Helper()
		n := viewNode(t, h.view(), "n-1")
		return n.NotCandidateKind, n.NotCandidate
	}

	t.Run("protected", func(t *testing.T) {
		h := newViewHarness(t)
		h.addNode("n-1", "default", "dc1", func(n *structs.Node) { n.Meta[structs.NodeMetaRebalanceProtect] = "true" })
		h.addNodes("o", "default", "dc1", 2)

		kind, _ := node(t, h)
		must.Eq(t, KindProtected, kind)
	})

	t.Run("cooldown", func(t *testing.T) {
		h := newViewHarness(t)
		h.cfg.NodeCooldown = 6 * time.Hour
		n := h.addNode("n-1", "default", "dc1")
		h.addNodes("o", "default", "dc1", 2)
		h.addAlloc("a-1", "n-1", h.addJob("web"))
		started := viewNow.Add(-time.Hour)
		must.NoError(t, h.store.UpdateNodeDrain(structs.MsgTypeTestSetup, h.next(), n.ID,
			&structs.DrainStrategy{}, false, started.Unix(), nil, map[string]string{structs.DrainMetaRebalance: "true"}, "rebalancer"))
		must.NoError(t, h.store.BatchUpdateNodeDrain(structs.MsgTypeTestSetup, h.next(), started.Unix(),
			map[string]*structs.DrainUpdate{n.ID: {MarkEligible: true}}, nil))

		kind, _ := node(t, h)
		must.Eq(t, KindCooldown, kind)
	})

	t.Run("deployment", func(t *testing.T) {
		h := pinnedHarness(t)
		job := h.addJob("web")
		h.addAlloc("a-1", "n-1", job)
		d := mock.Deployment()
		d.JobID, d.Namespace, d.JobVersion, d.Status = job.ID, job.Namespace, job.Version, structs.DeploymentStatusRunning
		must.NoError(t, h.store.UpsertDeployment(h.next(), d))

		kind, _ := node(t, h)
		must.Eq(t, KindDeployment, kind)
	})

	t.Run("sysbatch", func(t *testing.T) {
		h := pinnedHarness(t)
		h.addAlloc("a-1", "n-1", h.addJob("batch", func(j *structs.Job) { j.Type = structs.JobTypeSysBatch }))

		kind, _ := node(t, h)
		must.Eq(t, KindSysbatch, kind)
	})

	t.Run("pinned", func(t *testing.T) {
		h := pinnedHarness(t)
		h.addAlloc("a-1", "n-1", h.addJob("web", hostVolume))

		kind, reason := node(t, h)
		must.Eq(t, KindPinned, kind)
		must.StrContains(t, reason, "is pinned")
	})

	t.Run("not opted in", func(t *testing.T) {
		h := pinnedHarness(t)
		h.addAlloc("a-1", "n-1", h.addJob("web", func(j *structs.Job) { j.TaskGroups[0].Migrate.Rebalance = false }))

		kind, _ := node(t, h)
		must.Eq(t, KindNotOptedIn, kind)
	})

	t.Run("a candidate has no kind", func(t *testing.T) {
		h := pinnedHarness(t)
		h.addAlloc("a-1", "n-1", h.addJob("web"))

		kind, reason := node(t, h)
		must.Eq(t, SkipKind(""), kind)
		must.Eq(t, "", reason)
	})
}

func TestBuildNodeView(t *testing.T) {
	ci.Parallel(t)

	setup := func(t *testing.T) *ctlHarness {
		c := newCtlHarness(t)
		c.addNodes("n", "default", "dc1", 3)
		c.addNode("m-1", "default", "dc2")
		c.addNode("o-1", "other", "dc1")
		return c
	}
	view := func(t *testing.T, c *ctlHarness, cfg *Config, name string) *NodeView {
		t.Helper()
		nv, err := BuildNodeView(c.store, cfg, viewNow, uid(name))
		must.NoError(t, err)
		must.NotNil(t, nv)
		must.Eq(t, uid(name), nv.Node.ID)
		return nv
	}

	t.Run("unit by scope", func(t *testing.T) {
		c := setup(t)
		nv := view(t, c, c.cfg, "n-1")
		must.Eq(t, []string{"n-1", "n-2", "n-3"}, nodeNames(nv.Unit))
		must.Eq(t, "dc1", nv.Unit.Datacenter)
		must.Eq(t, ScopeDatacenter, nv.Unit.Scope)
		must.Eq(t, uid("n-1"), nv.Candidate.ID)
		must.Eq(t, 0, nv.Draining)
		must.Nil(t, nv.UnitDraining)

		region := c.cfg.Copy()
		region.Scope = ScopeRegion
		nv = view(t, c, region, "n-1")
		must.Eq(t, []string{"m-1", "n-1", "n-2", "n-3"}, nodeNames(nv.Unit))
		must.Eq(t, "*", nv.Unit.Datacenter)
		must.Eq(t, ScopeRegion, nv.Unit.Scope)
	})

	t.Run("draining", func(t *testing.T) {
		c := setup(t)
		c.operatorDrain("n-3", "ops", nil)
		c.operatorDrain("n-2", "ops", nil)
		c.operatorDrain("o-1", "ops", nil)
		nv := view(t, c, c.cfg, "n-1")
		must.Eq(t, uid("n-2"), nv.UnitDraining.ID, must.Sprint("the lowest ID"))
		must.Eq(t, 3, nv.Draining, must.Sprint("the draining nodes of the region"))
		must.Eq(t, []string{"n-1"}, nodeNames(nv.Unit))

		// A drain in another datacenter is not one of the unit.
		nv = view(t, c, c.cfg, "m-1")
		must.Nil(t, nv.UnitDraining)
	})

	t.Run("not ready", func(t *testing.T) {
		c := setup(t)
		c.operatorDrain("n-3", "ops", nil)
		nv := view(t, c, c.cfg, "n-3")
		must.Nil(t, nv.Unit)
		must.Nil(t, nv.Candidate)
		must.Eq(t, uid("n-3"), nv.UnitDraining.ID)
	})

	t.Run("a cooldown is no refusal", func(t *testing.T) {
		c := setup(t)
		c.clock.Set(viewNow.Add(-time.Hour))
		c.operatorDrain("n-1", "ops", nil)
		c.completeDrain("n-1")
		c.setEligibility("n-1", structs.NodeSchedulingEligible)
		must.Eq(t, KindCooldown, viewNode(t, c.view(), "n-1").NotCandidateKind)

		nv := view(t, c, c.cfg, "n-1")
		must.Eq(t, "", nv.Candidate.NotCandidate)
		must.Eq(t, SkipKind(""), nv.Candidate.NotCandidateKind)

		c.protect("n-1", true)
		nv = view(t, c, c.cfg, "n-1")
		must.Eq(t, KindProtected, nv.Candidate.NotCandidateKind)
		must.Eq(t, reasonProtected, nv.Candidate.NotCandidate)
	})

	t.Run("unknown node", func(t *testing.T) {
		c := setup(t)
		_, err := BuildNodeView(c.store, c.cfg, viewNow, uid("x-1"))
		must.ErrorIs(t, err, ErrNodeNotFound)
		must.EqError(t, err, "node "+uid("x-1")+" not found")
	})
}

func TestOwnWork(t *testing.T) {
	ci.Parallel(t)

	own := map[string]string{structs.DrainMetaRebalance: "true", structs.DrainMetaRebalanceScope: ScopeDatacenter}
	completed := func(c *ctlHarness) {
		c.operatorDrain("n-1", structs.RebalancerAccessorID, own)
		c.advance(10 * time.Minute)
		c.completeDrain("n-1")
		c.advance(time.Minute)
	}
	cases := []struct {
		name  string
		setup func(c *ctlHarness)
		want  bool
	}{
		{name: "nothing", setup: func(*ctlHarness) {}},
		{
			name:  "a running drain of the rebalancer",
			setup: func(c *ctlHarness) { c.operatorDrain("n-1", structs.RebalancerAccessorID, own) },
			want:  true,
		},
		{
			name:  "a running drain of an operator",
			setup: func(c *ctlHarness) { c.operatorDrain("n-1", "ops", own) },
		},
		{name: "a pending restore", setup: completed, want: true},
		{
			name: "a pending restore the rule blocks",
			setup: func(c *ctlHarness) {
				c.operatorDrain("n-1", structs.RebalancerAccessorID, own)
				c.advance(time.Minute)
				c.setEligibility("n-1", structs.NodeSchedulingIneligible)
				c.advance(time.Minute)
				c.completeDrain("n-1")
			},
		},
		{
			name: "a pending restore with after_drain ineligible",
			setup: func(c *ctlHarness) {
				completed(c)
				c.cfg.AfterDrain = AfterDrainIneligible
			},
		},
		{
			name: "a pending restore under dry_run",
			setup: func(c *ctlHarness) {
				completed(c)
				c.cfg.DryRun = true
			},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			c := newCtlHarness(t)
			c.addNodes("n", "default", "dc1", 3)
			tc.setup(c)

			got, err := OwnWork(c.store, c.cfg)
			must.NoError(t, err)
			must.Eq(t, tc.want, got)
		})
	}
}
