// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package norca

import (
	"fmt"
	"slices"
	"testing"

	"github.com/bacanoo-io/norca/norca/norca/structs"
	"github.com/bacanoo-io/norca/norca/scheduler/simtest"
	"github.com/bacanoo-io/norca/norca/scheduler/simtest/check"
	"github.com/shoenig/test/must"
)

// Work that the static nodes of a group refuse by a check: they can be other hardware than
// the nodes of the group, so one own node shows whether it takes the work.

// jobWith is the hook that registers the job with what its spec cannot say. The checker of
// the simulation does not know that either, so it says nothing of the job.
func jobWith(spec simtest.JobSpec, change func(*structs.Job)) hookFunc {
	return func(_ *fleet, s *simtest.Sim) error {
		job, err := spec.Build()
		if err != nil {
			return err
		}
		change(job)
		s.Config.Known = append(s.Config.Known, simtest.Finding{ID: "unknown", Kinds: []string{"P9/unplaced", "placement/node"},
			Applies: func(_ *simtest.Sim, v check.Violation) bool { return v.Job == job.ID }})
		if err := s.State.UpsertJob(structs.JobRegisterRequestType, s.Next(), nil, job); err != nil {
			return err
		}
		s.Enqueue(s.NewEval(s.Job(job.ID), structs.EvalTriggerJobRegister))
		return nil
	}
}

func fleetGPU(count int) []simtest.DeviceSpec {
	return []simtest.DeviceSpec{{Vendor: "nvidia", Type: "gpu", Name: "t4", Count: count}}
}

func askGPU(count int) func(*simtest.JobSpec) {
	return func(j *simtest.JobSpec) {
		j.Groups[0].Tasks[0].Devices = []simtest.RequestSpec{{Name: "nvidia/gpu", Count: count}}
	}
}

func constrained(l, op, r string) func(*simtest.JobSpec) {
	return func(j *simtest.JobSpec) { j.Constraints = []simtest.ConstraintSpec{{L: l, Op: op, R: r}} }
}

func group0(change func(*structs.TaskGroup)) func(*structs.Job) {
	return func(j *structs.Job) { change(j.TaskGroups[0]) }
}

func withCSI(source string) func(*structs.Job) {
	return group0(func(tg *structs.TaskGroup) {
		tg.Volumes = map[string]*structs.VolumeRequest{"data": {Name: "data", Type: structs.VolumeTypeCSI, Source: source,
			AccessMode: structs.CSIVolumeAccessModeMultiNodeMultiWriter, AttachmentMode: structs.CSIVolumeAttachmentModeFilesystem}}
	})
}

// TestFleet_StaticRefuses: each reason for which the static node refuses the work. An own
// node that takes it is followed by the rest. One that refuses it too was the only one, also
// after the group went back to none.
func TestFleet_StaticRefuses(t *testing.T) {
	none := func(*structs.Job) {}
	for _, tc := range []struct {
		name   string
		job    func(*simtest.JobSpec)
		change func(*structs.Job)
		static func(*structs.Node)
		own    func(*simtest.NodeSpec)
		made   int // the own nodes made, 3 when they take the work
	}{
		{name: "device", job: askGPU(1), own: func(n *simtest.NodeSpec) { n.Devices = fleetGPU(1) }, made: 3},
		{name: "device, not there either", job: askGPU(1), made: 1},
		{name: "fewer devices than asked for", job: askGPU(2), own: func(n *simtest.NodeSpec) { n.Devices = fleetGPU(1) }, made: 1},
		{name: "driver", static: func(n *structs.Node) {
			n.Drivers = map[string]*structs.DriverInfo{}
			delete(n.Attributes, "driver.exec")
		}, made: 3},
		{name: "driver, not there either", change: func(j *structs.Job) { j.TaskGroups[0].Tasks[0].Driver = "qemu" }, made: 1},
		{name: "attribute", job: constrained("${attr.cpu.arch}", "=", "arm64"), own: func(n *simtest.NodeSpec) { n.Attr = map[string]string{"cpu.arch": "arm64"} }, made: 3},
		{name: "attribute, not there either", job: constrained("${attr.cpu.arch}", "=", "arm64"), made: 1},
		{name: "meta", job: constrained("${meta.rack}", "=", "r1"), own: func(n *simtest.NodeSpec) { n.Meta = map[string]string{"rack": "r1"} }, made: 3},
		{name: "measured value, not there either", job: constrained("${attr.memory.totalbytes}", ">=", "9000000000"), made: 1},
		{name: "value that is unique by its key only", job: constrained("${attr.unique.cgroup.version}", "=", "v2"),
			own: func(n *simtest.NodeSpec) { n.Attr = map[string]string{"unique.cgroup.version": "v2"} }, made: 3},
		{name: "value that is unique by its key only, not there either", job: constrained("${attr.unique.cgroup.version}", "=", "v2"), made: 1},
		{name: "no machine of the node scaling", job: constrained("${meta.norca.instance}", "is_not_set", ""), made: 1},
		{name: "class by an operand that is not known for a group", job: constrained("${node.class}", "regexp", "^big"),
			own: func(n *simtest.NodeSpec) { n.Class = "big" }, made: 3},
		{name: "network", static: func(n *structs.Node) { n.NodeResources.Networks, n.NodeResources.NodeNetworks = nil, nil },
			change: group0(func(tg *structs.TaskGroup) { tg.Networks = structs.Networks{{Mode: "bridge"}} }), made: 3},
		{name: "host network", change: group0(func(tg *structs.TaskGroup) {
			tg.Networks = structs.Networks{{Mode: "host", DynamicPorts: []structs.Port{{Label: "http", HostNetwork: "storage"}}}}
		}), made: 1},
		{name: "host volume", change: group0(func(tg *structs.TaskGroup) {
			tg.Volumes = map[string]*structs.VolumeRequest{"data": {Name: "data", Type: structs.VolumeTypeHost, Source: "data"}}
		}), made: 1},

		// No new node helps these.
		{name: "no: a node by its name", job: constrained("${node.unique.name}", "=", "other"), made: 0},
		{name: "no: a node by its host name", job: constrained("${attr.unique.hostname}", "set_contains_any", "x,y"), made: 0},
		{name: "no: a node by its instance", job: constrained("${meta.norca.instance}", "=", "other"), made: 0},
		{name: "no: a volume that is not there", change: withCSI("missing"), made: 0},
		{name: "no: beside allocations that are not there", job: func(j *simtest.JobSpec) {
			j.Groups[0].Colocate = []simtest.RuleSpec{{App: "other"}}
		}, made: 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			change := none
			if tc.change != nil {
				change = tc.change
			}
			job := fleetJob("web", 3, 3000, 500, tc.job)
			setHooks(t, map[string]hookFunc{
				"add": staticNode("static", "a", nil),
				"static": changeStatic("static", func(n *structs.Node) {
					if tc.static != nil {
						tc.static(n)
						must.NoError(t, n.ComputeClass())
					}
				}),
				"job": jobWith(job, change),
			})
			g := staticGroup("a", nil)
			if tc.own != nil {
				tc.own(&g.node)
			}
			events := slices.Concat([]simtest.Event{hook("add"), hook("static")}, fleetTicks(5), []simtest.Event{hook("job")}, fleetTicks(4*hour))
			f := runFleet(t, 1, nil, []*fleetGroup{g}, nil, 0, events...)
			t.Logf("made %d, scales %s, waiting %q, unhelped %q, reasons %q", f.made, f.scales(), f.waiting, f.unhelped, f.reasons)
			must.Eq(t, tc.made, f.made)
			if tc.made == 3 {
				must.SliceEmpty(t, append(f.waiting, f.unhelped...))
				must.Eq(t, 1, f.history["a"][slices.IndexFunc(f.history["a"], func(n int64) bool { return n > 0 })])
			} else {
				must.Eq(t, 0, f.scale("a"))
			}
		})
	}
}

// TestFleet_OutsideClass: work with a constraint on what differs between the equal machines of a
// group. The group has one node, which takes one of the allocations if the constraint allows it,
// and gets nodes only for work that they take: never for work that names a machine or a node.
func TestFleet_OutsideClass(t *testing.T) {
	const memory, instance = "${attr.memory.totalbytes}", "${meta.norca.instance}"
	for _, tc := range []struct {
		name     string
		l, op, r string
		made     int
	}{
		{"enough memory", memory, ">=", "4000000000", 4},
		{"too much memory", memory, ">=", "9000000000", 1},
		{"frequency", "${attr.cpu.frequency}", ">=", "2000", 4},
		{"too high a frequency", "4000", "<=", "${attr.cpu.frequency}", 1},
		{"compute", "${attr.cpu.totalcompute}", "<", "9000", 4},
		{"the instance that is there", instance, "=", "a-1", 1},
		{"an instance to come", instance, "=", "a-2", 1},
		{"another instance", instance, "!=", "a-9", 4},
		// No node passes, which is all that the demand sees, as with the name of the node
		{"not the only one", instance, "!=", "a-1", 1},
		{"no instance", instance, "is_not_set", "", 1},
		{"any instance", instance, "is_set", "", 4},
		{"a request", "request-1", "=", "${meta.norca.request}", 1},
		{"the name that is there", "${node.unique.name}", "=", "a-1", 1},
		{"an ID", "${node.unique.id}", "=", "x", 1},
		{"one name in a list", "${node.unique.name}", "set_contains_any", "a-1", 1},
		{"names of nodes to come", "${node.unique.name}", "set_contains_any", "a-1,a-2,a-3,a-4", 4},
		{"instances to come", "${meta.norca.instance}", "set_contains_any", "a-1,a-2,a-3,a-4", 4},
		{"a value that all have", "${attr.unique.cgroup.version}", "=", "v2", 4},
		{"the volume that all have", "/dev/sda1", "=", "${attr.unique.storage.volume}", 4},
		{"an own key that all have", "${meta.unique.rack}", "set_contains", "r1", 4},
		{"made since", "${meta.norca.created_at}", ">", "1999-01-01T00:00:00Z", 4},
		{"made before", "${meta.norca.created_at}", "<", "1999-01-01T00:00:00Z", 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			node := fleetNode("dc1")
			node.Attr = map[string]string{"unique.cgroup.version": "v2", "unique.storage.volume": "/dev/sda1"}
			node.Meta = map[string]string{"unique.rack": "r1"}
			f := runFleet(t, 1, nil, []*fleetGroup{{name: "a", node: node, start: 1, min: 1, max: 20}},
				[]simtest.JobSpec{fleetJob("web", 4, 3000, 500, constrained(tc.l, tc.op, tc.r))}, 2*hour)
			t.Logf("made %d, scales %s, waiting %q, unhelped %q, reasons %q", f.made, f.scales(), f.waiting, f.unhelped, f.reasons)
			must.Eq(t, tc.made, f.made)
			must.Eq(t, tc.made < 4, len(f.waiting)+len(f.unhelped) > 0)
		})
	}
}

// TestFleet_OutsideClassDistinct: some of the equal machines have the frequency that the job asks
// for (all but each fourth and fifth), and each of them takes one allocation. So a new node can
// take the next one. When one comes that does not, the group is given up as documented: it does
// not grow until it has the machines by luck.
func TestFleet_OutsideClassDistinct(t *testing.T) {
	for _, tc := range []struct{ count, unhelped, atMost int }{{3, 0, 4}, {8, 1, 12}} {
		t.Run(fmt.Sprint(tc.count), func(t *testing.T) {
			job := fleetJob("web", tc.count, 500, 500, func(j *simtest.JobSpec) {
				j.Constraints = []simtest.ConstraintSpec{{Op: "distinct_hosts"}, {L: "${attr.cpu.frequency}", Op: ">=", R: "2002"}}
			})
			f := runFleet(t, 1, nil, []*fleetGroup{{name: "a", node: fleetNode("dc1"), start: 2, min: 1, max: 50}}, []simtest.JobSpec{job}, 2*hour)
			t.Logf("made %d, scales %s, waiting %q, unhelped %q, reasons %q", f.made, f.scales(), f.waiting, f.unhelped, f.reasons)
			must.SliceEmpty(t, f.waiting)
			must.Len(t, tc.unhelped, f.unhelped)
			must.LessEq(t, tc.atMost, f.made)
		})
	}
}

// TestFleet_StaticRefusesDistinct: which value of an attribute the next node has is not known
// either once an own node is there. So it is the only one, and stays for what runs on it.
func TestFleet_StaticRefusesDistinct(t *testing.T) {
	setHooks(t, map[string]hookFunc{"add": staticNode("static", "a", nil)})
	g := staticGroup("a", nil)
	g.node.Meta = map[string]string{"rack": "r1"}
	job := fleetJob("web", 3, 3000, 500, constrained("${meta.rack}", "distinct_property", "3"))
	f := runFleet(t, 1, nil, []*fleetGroup{g}, nil, 0, slices.Concat([]simtest.Event{hook("add"), jobEvent(job)}, fleetTicks(4*hour))...)
	t.Logf("made %d, %s", f.made, f.scales())
	must.Eq(t, 1, f.made)
	must.Eq(t, 1, f.scale("a"))
}

// TestFleet_StaticRefusesSeparate: the work must not run beside what the static node has.
func TestFleet_StaticRefusesSeparate(t *testing.T) {
	setHooks(t, map[string]hookFunc{"add": staticNode("static", "a", nil)})
	other := fleetJob("other", 1, 100, 100, func(j *simtest.JobSpec) { j.App = "other" })
	job := fleetJob("web", 1, 500, 500, func(j *simtest.JobSpec) { j.Groups[0].Separate = []simtest.RuleSpec{{App: "other"}} })
	events := slices.Concat([]simtest.Event{hook("add"), jobEvent(other)}, fleetTicks(5), []simtest.Event{jobEvent(job)}, fleetTicks(hour))
	f := runFleet(t, 1, nil, []*fleetGroup{staticGroup("a", nil)}, nil, 0, events...)
	t.Logf("made %d, %s", f.made, f.scales())
	must.SliceEmpty(t, append(f.waiting, f.unhelped...))
	must.Eq(t, 1, f.made)
}

// TestFleet_StaticRefusesPeriodic: a job that comes each half hour for a day and asks for
// what no node of the group has. The first one shows it.
func TestFleet_StaticRefusesPeriodic(t *testing.T) {
	setHooks(t, map[string]hookFunc{"add": staticNode("static", "a", nil), "leader": newLeader})
	events := []simtest.Event{hook("add")}
	for i := range 48 {
		name := fmt.Sprintf("run-%d", i)
		events = slices.Concat(events, []simtest.Event{jobEvent(fleetJob(name, 2, 500, 500, askGPU(1)))}, fleetTicks(hour/2-10),
			[]simtest.Event{stopEvent(name)}, fleetTicks(10))
		if i == 12 {
			events = append(events, hook("leader"))
		}
	}
	f := runFleet(t, 1, nil, []*fleetGroup{staticGroup("a", nil)}, nil, 0, events...)
	t.Logf("made %d, %s", f.made, f.scales())
	must.Eq(t, 1, f.made)
	must.Eq(t, 0, f.scale("a"))
}

// TestFleet_StaticRefusesManyKinds: twenty jobs that each ask for something else that no
// node of the group has. The one own node answers for all of them.
func TestFleet_StaticRefusesManyKinds(t *testing.T) {
	setHooks(t, map[string]hookFunc{"add": staticNode("static", "a", nil)})
	var jobs []simtest.Event
	for i := range 20 {
		jobs = append(jobs, jobEvent(fleetJob(fmt.Sprintf("kind-%d", i), 1, 500, 500, constrained("${meta.kind}", "=", fmt.Sprint(i)))))
	}
	f := runFleet(t, 1, nil, []*fleetGroup{staticGroup("a", nil)}, nil, 0, slices.Concat([]simtest.Event{hook("add")}, jobs, fleetTicks(12*hour))...)
	t.Logf("made %d, %s", f.made, f.scales())
	must.Eq(t, 1, f.made)
	must.Eq(t, 0, f.scale("a"))
}

// TestFleet_StaticRefusesBesideOwn: a group with a ready node of its own gets none for work
// that all nodes refuse, also with a static node beside it.
func TestFleet_StaticRefusesBesideOwn(t *testing.T) {
	setHooks(t, map[string]hookFunc{"add": staticNode("static", "a", nil)})
	g := staticGroup("a", minOf(2))
	g.start = 1
	f := runFleet(t, 1, nil, []*fleetGroup{g}, nil, 0, slices.Concat([]simtest.Event{hook("add")}, fleetTicks(5),
		[]simtest.Event{jobEvent(fleetJob("web", 3, 500, 500, askGPU(1)))}, fleetTicks(4*hour))...)
	t.Logf("made %d, %s", f.made, f.scales())
	raises, lowers := f.moves("a")
	must.Eq(t, 0, raises+lowers)
}
