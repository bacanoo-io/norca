// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package check_test

import (
	"fmt"
	"go/parser"
	"go/token"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/shoenig/test/must"

	"github.com/bacanoo-io/norca/norca/helper/pointer"
	"github.com/bacanoo-io/norca/norca/norca/structs"
	"github.com/bacanoo-io/norca/norca/scheduler/simtest"
	"github.com/bacanoo-io/norca/norca/scheduler/simtest/check"
)

// TestImports keeps the checker independent: of the program it may know the data
// types, nothing else.
func TestImports(t *testing.T) {
	files, err := filepath.Glob("*.go")
	must.NoError(t, err)
	for _, name := range files {
		if strings.HasSuffix(name, "_test.go") {
			continue
		}
		file, err := parser.ParseFile(token.NewFileSet(), name, nil, parser.ImportsOnly)
		must.NoError(t, err)
		for _, imp := range file.Imports {
			path := strings.Trim(imp.Path.Value, `"`)
			if strings.Contains(path, ".") {
				must.Eq(t, "github.com/bacanoo-io/norca/norca/norca/structs", path, must.Sprintf("in %s", name))
			}
		}
	}
}

// world is a small correct cluster: two nodes, a service job with two
// allocations, one on each, and a quota on its namespace.
type world struct {
	*check.Cluster
	n0, n1 *structs.Node
	job    *structs.Job
	a0, a1 *structs.Allocation
}

func newWorld(t *testing.T, change func(*simtest.JobSpec)) *world {
	t.Helper()
	node := func(name, dc string) *structs.Node {
		return simtest.NodeSpec{
			Name: name, DC: dc, Class: "large", CPU: 1000, Cores: 2, MemoryMB: 1000, DiskMB: 1000,
			Meta: map[string]string{"rack": "r1"}, ReservedPorts: "22,9000-9001", MinDynamicPort: 21000, MaxDynamicPort: 21002,
			Devices: []simtest.DeviceSpec{{Vendor: "nvidia", Type: "gpu", Name: "t4", Count: 2}},
		}.Build()
	}
	spec := simtest.JobSpec{
		Name: "web", Namespace: simtest.QuotaNamespace, App: "web", Pool: "default",
		Groups: []simtest.GroupSpec{{
			Name: "g", Count: 2, DiskMB: 10, StaticPorts: []int{8000}, DynamicPorts: 1,
			Tasks: []simtest.TaskSpec{{Name: "main", CPU: 100, MemoryMB: 100, Devices: []simtest.RequestSpec{{Name: "nvidia/gpu", Count: 1}}}},
		}},
	}
	if change != nil {
		change(&spec)
	}
	job, err := spec.Build()
	must.NoError(t, err)

	w := &world{n0: node("n0", "dc1"), n1: node("n1", "dc2"), job: job}
	w.Cluster = &check.Cluster{
		Nodes:      map[string]*structs.Node{w.n0.ID: w.n0, w.n1.ID: w.n1},
		Jobs:       []*structs.Job{job},
		Namespaces: map[string]string{simtest.QuotaNamespace: "limit"},
		Quotas:     []*structs.QuotaSpec{simtest.QuotaSpec{CPU: 500, MemoryMB: 500, Allocations: 3}.Build()},
		Region:     simtest.Region,
	}
	w.a0, w.a1 = w.alloc(w.n0, 0), w.alloc(w.n1, 1)
	w.Allocs = []*structs.Allocation{w.a0, w.a1}
	w.store(200, 200, 200, 2)
	return w
}

// store sets the stored usage of the quota.
func (w *world) store(cpu, memory, memoryMax, allocs int) {
	w.Usages = map[string]*structs.QuotaUsage{"limit": {Used: map[string]*structs.QuotaLimit{"used": {
		Region: simtest.Region, RegionLimit: &structs.Resources{CPU: cpu, MemoryMB: memory, MemoryMaxMB: memoryMax}, Allocations: pointer.Of(allocs),
	}}}}
}

// alloc is an allocation that gets what the first group of the job asks for.
func (w *world) alloc(n *structs.Node, index int) *structs.Allocation {
	tg := w.job.TaskGroups[0]
	a := &structs.Allocation{
		ID: simtest.ID("alloc", n.Name, index, len(w.Allocs)), Namespace: w.job.Namespace, JobID: w.job.ID, Job: w.job, TaskGroup: tg.Name,
		Name: structs.AllocName(w.job.ID, tg.Name, uint(index)), NodeID: n.ID,
		DesiredStatus: "run", ClientStatus: "running",
		AllocatedResources: &structs.AllocatedResources{Tasks: map[string]*structs.AllocatedTaskResources{}},
	}
	for _, task := range tg.Tasks {
		res := &structs.AllocatedTaskResources{
			Cpu:    structs.AllocatedCpuResources{CpuShares: int64(task.Resources.CPU)},
			Memory: structs.AllocatedMemoryResources{MemoryMB: int64(task.Resources.MemoryMB)},
		}
		for _, d := range task.Resources.Devices {
			res.Devices = append(res.Devices, &structs.AllocatedDeviceResource{
				Vendor: "nvidia", Type: "gpu", Name: "t4", DeviceIDs: []string{n.NodeResources.Devices[0].Instances[0].ID}[:d.Count],
			})
		}
		a.AllocatedResources.Tasks[task.Name] = res
	}
	a.AllocatedResources.Shared.DiskMB = int64(tg.EphemeralDisk.SizeMB)
	if len(tg.Networks) > 0 {
		ip := n.NodeResources.NodeNetworks[0].Addresses[0].Address
		a.AllocatedResources.Shared.Ports = structs.AllocatedPorts{
			{Label: "static8000", Value: 8000, HostIP: ip}, {Label: "dynamic0", Value: 21000, HostIP: ip},
		}
	}
	return a
}

func (w *world) main(a *structs.Allocation) *structs.AllocatedTaskResources {
	return a.AllocatedResources.Tasks["main"]
}

func kinds(found []check.Violation) []string {
	out := []string{}
	for _, v := range found {
		if !slices.Contains(out, v.Kind()) {
			out = append(out, v.Kind())
		}
	}
	slices.Sort(out)
	return out
}

type deliberate struct {
	name string
	// job changes the job before it is built.
	job func(*simtest.JobSpec)
	// wrong makes the mistake, or a case that only looks like one.
	wrong func(*world)
	want  []string
}

func plain(j *simtest.JobSpec) {
	j.Groups[0].StaticPorts, j.Groups[0].DynamicPorts, j.Groups[0].Tasks[0].Devices = nil, 0, nil
}

func runDeliberate(t *testing.T, cases []deliberate, run func(*world) []check.Violation) {
	t.Helper()
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			w := newWorld(t, c.job)
			if c.wrong != nil {
				c.wrong(w)
			}
			found := run(w)
			must.Eq(t, append([]string{}, c.want...), kinds(found), must.Sprintf("%v", found))
		})
	}
}

func TestOvercommit(t *testing.T) {
	// n0 has 1000 of each dimension, and a0 uses 100 CPU, 100 memory, 10 disk
	move := func(w *world) { w.a1.NodeID = w.n0.ID }
	runDeliberate(t, []deliberate{
		{name: "correct"},
		{name: "cpu full", job: plain, wrong: func(w *world) { move(w); w.main(w.a1).Cpu.CpuShares = 900 }},
		{name: "cpu", job: plain, wrong: func(w *world) { move(w); w.main(w.a1).Cpu.CpuShares = 901 }, want: []string{"P7/cpu"}},
		{name: "cpu reserved", job: plain, wrong: func(w *world) {
			move(w)
			w.main(w.a1).Cpu.CpuShares = 900
			w.n0.ReservedResources.Cpu.CpuShares = 1
		}, want: []string{"P7/cpu"}},
		{name: "memory full", job: plain, wrong: func(w *world) { move(w); w.main(w.a1).Memory.MemoryMB = 900 }},
		{name: "memory", job: plain, wrong: func(w *world) { move(w); w.main(w.a1).Memory.MemoryMB = 901 }, want: []string{"P7/memory"}},
		{name: "disk", job: plain, wrong: func(w *world) { move(w); w.a1.AllocatedResources.Shared.DiskMB = 991 }, want: []string{"P7/disk"}},
		{name: "stopped does not count", job: plain, wrong: func(w *world) {
			move(w)
			w.main(w.a1).Cpu.CpuShares, w.a1.DesiredStatus = 901, "stop"
		}},
		{name: "core twice", job: plain, wrong: func(w *world) {
			move(w)
			w.main(w.a0).Cpu.ReservedCores, w.main(w.a1).Cpu.ReservedCores = []uint16{0}, []uint16{0}
		}, want: []string{"P7/cores"}},
		{name: "two cores", job: plain, wrong: func(w *world) {
			move(w)
			w.main(w.a0).Cpu.ReservedCores, w.main(w.a1).Cpu.ReservedCores = []uint16{0}, []uint16{1}
		}},
		{name: "core that is not there", job: plain, wrong: func(w *world) { w.main(w.a0).Cpu.ReservedCores = []uint16{2} }, want: []string{"P7/cores"}},
		{name: "ports and device twice", wrong: move, want: []string{"P7/devices", "P7/ports"}},
		{name: "port of the node", wrong: func(w *world) { w.a0.AllocatedResources.Shared.Ports[1].Value = 9001 }, want: []string{"P7/ports"}},
		{name: "port 65536", wrong: func(w *world) { w.a0.AllocatedResources.Shared.Ports[1].Value = 65536 }, want: []string{"P7/ports"}},
		{name: "device unhealthy", wrong: func(w *world) { w.n0.NodeResources.Devices[0].Instances[0].Healthy = false }, want: []string{"P7/devices"}},
		// Prestart 700, main 100, poststop 1000: the largest phase counts
		{name: "lifecycle phases", job: plain, wrong: func(w *world) { phases(w, 1000, false) }},
		{name: "lifecycle phase too large", job: plain, wrong: func(w *world) { phases(w, 1001, false) }, want: []string{"P7/cpu"}},
		// The sidecar of 700 runs beside the poststop task of 1000
		{name: "lifecycle sidecar", job: plain, wrong: func(w *world) { phases(w, 1000, true) }, want: []string{"P7/cpu"}},
		// The core of 500 of the prestart task is held beside the poststop task of 600
		{name: "lifecycle core", job: plain, wrong: func(w *world) {
			phases(w, 600, false)
			w.a0.AllocatedResources.Tasks["before"].Cpu = structs.AllocatedCpuResources{CpuShares: 500, ReservedCores: []uint16{0}}
		}, want: []string{"P7/cpu"}},
	}, func(w *world) []check.Violation { return check.Overcommit(w.Cluster) })
}

func phases(w *world, poststop int64, sidecar bool) {
	res := w.a0.AllocatedResources
	res.Tasks["before"] = &structs.AllocatedTaskResources{Cpu: structs.AllocatedCpuResources{CpuShares: 700}}
	res.Tasks["after"] = &structs.AllocatedTaskResources{Cpu: structs.AllocatedCpuResources{CpuShares: poststop}}
	res.TaskLifecycles = map[string]*structs.TaskLifecycleConfig{
		"before": {Hook: "prestart", Sidecar: sidecar}, "after": {Hook: "poststop"},
	}
}

func TestQuota(t *testing.T) {
	runDeliberate(t, []deliberate{
		{name: "correct"},
		{name: "cpu", wrong: func(w *world) { w.store(201, 200, 200, 2) }, want: []string{"quota/recount"}},
		{name: "memory", wrong: func(w *world) { w.store(200, 199, 200, 2) }, want: []string{"quota/recount"}},
		{name: "memory_max", wrong: func(w *world) { w.store(200, 200, 0, 2) }, want: []string{"quota/recount"}},
		{name: "allocations", wrong: func(w *world) { w.store(200, 200, 200, 3) }, want: []string{"quota/recount"}},
		{name: "nothing stored", wrong: func(w *world) { w.Usages = nil }, want: []string{"quota/recount"}},
		{name: "negative", wrong: func(w *world) { w.store(-1, 200, 200, 2) }, want: []string{"P5/quota", "quota/recount"}},
		{name: "a stopped one is counted", wrong: func(w *world) { w.a0.DesiredStatus = "stop" }, want: []string{"quota/recount"}},
	}, func(w *world) []check.Violation { return check.Quota(w.Cluster) })
}

func TestQuotaGrowth(t *testing.T) {
	// The limits are 500 CPU, 500 memory and 3 allocations; each allocation
	// uses 100, 100 and 1
	limit := func(w *world) *structs.QuotaLimit { return w.Quotas[0].Limits[0] }
	runDeliberate(t, []deliberate{
		{name: "one more"},
		{name: "cpu", wrong: func(w *world) { limit(w).RegionLimit.CPU = 299 }, want: []string{"quota/limit"}},
		{name: "cpu full", wrong: func(w *world) { limit(w).RegionLimit.CPU = 300 }},
		{name: "cpu unlimited", wrong: func(w *world) { limit(w).RegionLimit.CPU = 0 }},
		{name: "cpu forbidden", wrong: func(w *world) { limit(w).RegionLimit.CPU = -1 }, want: []string{"quota/limit"}},
		{name: "memory", wrong: func(w *world) { limit(w).RegionLimit.MemoryMB = 299 }, want: []string{"quota/limit"}},
		{name: "allocations", wrong: func(w *world) { limit(w).Allocations = pointer.Of(2) }, want: []string{"quota/limit"}},
	}, func(w *world) []check.Violation {
		after := *w.Cluster
		after.Allocs = append(slices.Clone(w.Allocs), w.alloc(w.n0, 2))
		must.SliceEmpty(t, check.QuotaGrowth(&after, &after), must.Sprint("what was over the limit before and did not grow is allowed"))
		return check.QuotaGrowth(w.Cluster, &after)
	})
}

func TestPlacements(t *testing.T) {
	constraint := func(l, op, r string) func(*simtest.JobSpec) {
		return func(j *simtest.JobSpec) {
			j.Groups[0].Constraints = []simtest.ConstraintSpec{{L: l, Op: op, R: r}}
		}
	}
	rule := func(separate bool, app, scope string) func(*simtest.JobSpec) {
		return func(j *simtest.JobSpec) {
			rules := []simtest.RuleSpec{{App: app, Scope: scope}}
			if separate {
				j.Groups[0].Separate = rules
			} else {
				j.Groups[0].Colocate = rules
			}
		}
	}
	node := []string{"placement/node"}
	runDeliberate(t, []deliberate{
		{name: "correct"},
		{name: "node down", wrong: func(w *world) { w.n0.Status = "down" }, want: node},
		{name: "node cordoned", wrong: func(w *world) { w.n0.SchedulingEligibility = "ineligible" }, want: node},
		{name: "node drains", wrong: func(w *world) { w.n0.DrainStrategy = &structs.DrainStrategy{} }, want: node},
		{name: "node unknown", wrong: func(w *world) { delete(w.Nodes, w.n0.ID) }, want: node},
		{name: "pool", wrong: func(w *world) { w.n0.NodePool = "extra" }, want: node},
		{name: "datacenter", job: func(j *simtest.JobSpec) { j.DCs = []string{"dc1"} }, want: node},
		{name: "constraint =", job: constraint("${node.datacenter}", "=", "dc1"), want: node},
		{name: "constraint !=", job: constraint("${node.datacenter}", "!=", "dc1"), want: node},
		{name: "constraint >=", job: constraint("${meta.rack}", ">=", "r2"), want: node},
		{name: "constraint is_set", job: constraint("${meta.none}", "is_set", ""), want: node},
		{name: "constraint set_contains_any", job: constraint("${meta.rack}", "set_contains_any", "r2, r3"), want: node},
		{name: "constraint holds", job: constraint("${meta.rack}", "set_contains_any", "r2, r1")},
		{name: "unknown operand", job: constraint("${meta.rack}", "regexp", "r1"), want: node},
		{name: "distinct_hosts", job: func(j *simtest.JobSpec) { constraint("", "distinct_hosts", "true")(j); plain(j) },
			wrong: func(w *world) { w.a1.NodeID = w.n0.ID }, want: []string{"placement/distinct"}},
		{name: "distinct_hosts holds", job: constraint("", "distinct_hosts", "true")},
		{name: "distinct_property", job: constraint("${meta.rack}", "distinct_property", ""), want: []string{"placement/distinct"}},
		{name: "distinct_property 2", job: constraint("${meta.rack}", "distinct_property", "2")},
		{name: "distinct_property missing", job: constraint("${meta.none}", "distinct_property", "2"), want: []string{"placement/distinct"}},
		{name: "separate", job: rule(true, "web", "${meta.rack}"), want: []string{"placement/neighbours"}},
		{name: "separate holds", job: rule(true, "web", "")},
		{name: "colocate", job: rule(false, "db", ""), want: []string{"placement/neighbours"}},
		// Both select themselves: one may be the first, but not both
		{name: "colocate twice first", job: rule(false, "web", ""), want: []string{"placement/neighbours"}},
		{name: "colocate holds", job: rule(false, "web", "${meta.rack}")},
		{name: "no resources", wrong: func(w *world) { w.a0.AllocatedResources = nil }, want: []string{"placement/resources"}},
		{name: "cpu", wrong: func(w *world) { w.main(w.a0).Cpu.CpuShares = 99 }, want: []string{"placement/resources"}},
		{name: "memory", wrong: func(w *world) { w.main(w.a0).Memory.MemoryMB = 101 }, want: []string{"placement/resources"}},
		{name: "disk", wrong: func(w *world) { w.a0.AllocatedResources.Shared.DiskMB = 0 }, want: []string{"placement/resources"}},
		{name: "task", wrong: func(w *world) { delete(w.a0.AllocatedResources.Tasks, "main") }, want: []string{"placement/resources"}},
		{name: "cores", wrong: func(w *world) { w.main(w.a0).Cpu.ReservedCores = []uint16{1} }, want: []string{"placement/resources"}},
		{name: "devices", wrong: func(w *world) { w.main(w.a0).Devices = nil }, want: []string{"placement/devices"}},
		{name: "no port", wrong: func(w *world) { w.a0.AllocatedResources.Shared.Ports = nil }, want: []string{"placement/ports"}},
		{name: "static port", wrong: func(w *world) { w.a0.AllocatedResources.Shared.Ports[0].Value = 8001 }, want: []string{"placement/ports"}},
		{name: "last dynamic port", wrong: func(w *world) { w.a0.AllocatedResources.Shared.Ports[1].Value = 21002 }},
		{name: "dynamic port", wrong: func(w *world) { w.a0.AllocatedResources.Shared.Ports[1].Value = 21003 }, want: []string{"placement/ports"}},
	}, func(w *world) []check.Violation {
		before := *w.Cluster
		before.Allocs = nil
		return check.Placements(&before, w.Cluster, nil)
	})
}

// TestPlacements_NeighbourLeaves: a rule holds when an allocation is placed. A
// neighbour that the same plan stops later was still there.
func TestPlacements_NeighbourLeaves(t *testing.T) {
	for _, tc := range []struct {
		name  string
		steps []string
		want  []string
	}{
		{name: "stopped after the placement", steps: []string{"new", "old"}},
		{name: "stopped before the placement", steps: []string{"old", "new"}, want: []string{"placement/neighbours"}},
		{name: "not in the order", steps: []string{"new"}, want: []string{"placement/neighbours"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			w := newWorld(t, func(j *simtest.JobSpec) {
				plain(j)
				j.Groups[0].Colocate = []simtest.RuleSpec{{App: "db"}}
			})
			old := w.a1.Copy()
			old.ID, old.NodeID = "old", w.n0.ID
			old.JobID, old.Job.ID = "db", "db"
			old.Job.Meta = map[string]string{"app": "db"}
			w.a0.ID = "new"
			before := *w.Cluster
			before.Allocs = []*structs.Allocation{old}
			stopped := old.Copy()
			stopped.DesiredStatus = "stop"
			after := *w.Cluster
			after.Allocs = []*structs.Allocation{stopped, w.a0}
			must.Eq(t, append([]string{}, tc.want...), kinds(check.Placements(&before, &after, tc.steps)))
		})
	}
}

func TestCounts(t *testing.T) {
	system := func(j *simtest.JobSpec) { plain(j); j.Type, j.Groups[0].Count = "system", 1 }
	runDeliberate(t, []deliberate{
		{name: "correct"},
		{name: "over", wrong: func(w *world) { w.job.TaskGroups[0].Count = 1 }, want: []string{"P9/over"}},
		{name: "under is allowed here", wrong: func(w *world) { w.job.TaskGroups[0].Count = 3 }},
		{name: "stopped job", wrong: func(w *world) { w.job.Stop = true }, want: []string{"P9/stopped"}},
		{name: "purged job", wrong: func(w *world) { w.Jobs = nil }, want: []string{"P9/stopped"}},
		{name: "removed group", wrong: func(w *world) { w.a0.TaskGroup = "old" }, want: []string{"P9/stopped"}},
		{name: "system", job: system},
		{name: "system twice", job: system, wrong: func(w *world) { w.a1.NodeID = w.n0.ID }, want: []string{"P9/twice"}},
	}, func(w *world) []check.Violation { return check.Counts(w.Cluster, w.job.Namespace, w.job.ID) })
}

func TestUpdates(t *testing.T) {
	// The plan replaces a0 and a1 by the version 1
	parallel := func(n int) func(*simtest.JobSpec) {
		return func(j *simtest.JobSpec) { j.Groups[0].Update = &simtest.UpdateSpec{MaxParallel: n} }
	}
	runDeliberate(t, []deliberate{
		{name: "both allowed", job: parallel(2)},
		{name: "no update block"},
		{name: "both", job: parallel(1), want: []string{"update/max_parallel"}},
		{name: "one migrates", job: parallel(1), wrong: func(w *world) { w.a0.DesiredTransition.Migrate = pointer.Of(true) }},
		{name: "one is on a node that is down", job: parallel(1), wrong: func(w *world) { w.n0.Status = "down" }},
		{name: "one waits for its health", job: parallel(2), wrong: func(w *world) {
			d := &structs.Deployment{ID: "d", Namespace: w.job.Namespace, JobID: w.job.ID, JobVersion: 1, JobCreateIndex: w.job.CreateIndex}
			w.Deployments = []*structs.Deployment{d}
			waiting := w.alloc(w.n1, 2)
			waiting.DeploymentID = d.ID
			w.Allocs = append(w.Allocs, waiting)
		}, want: []string{"update/max_parallel"}},
		{name: "one is lost", job: parallel(1), wrong: func(w *world) { w.a0.ClientStatus = "unknown" }},
		{name: "one was replaced earlier, while its client was away", job: parallel(1), wrong: func(w *world) {
			next := w.alloc(w.n1, 2)
			next.PreviousAllocation = w.a0.ID
			w.Allocs = append(w.Allocs, next)
		}},
	}, func(w *world) []check.Violation {
		job := w.job.Copy()
		job.Version = 1
		after := *w.Cluster
		after.Allocs = slices.Clone(w.Allocs)
		for i, a := range []*structs.Allocation{w.a0, w.a1} {
			stopped := *a
			stopped.DesiredStatus = "stop"
			if a.ClientStatus == "unknown" {
				stopped.ClientStatus = "lost"
			}
			after.Allocs[i] = &stopped
			if slices.ContainsFunc(w.Allocs, func(next *structs.Allocation) bool { return next.PreviousAllocation == a.ID }) {
				continue
			}
			next := *a
			next.ID, next.Job, next.PreviousAllocation = simtest.ID("next", i), job, a.ID
			after.Allocs = append(after.Allocs, &next)
		}
		return check.Updates(w.Cluster, &after, job)
	})
}

func TestSettled(t *testing.T) {
	system := func(j *simtest.JobSpec) { plain(j); j.Type, j.Groups[0].Count = "system", 1 }
	drop := func(w *world) { w.Allocs = w.Allocs[:1]; w.store(100, 100, 100, 1) }
	old := func(w *world, list ...*structs.Allocation) {
		was := w.job.Copy()
		w.job.Version = 1
		for _, a := range w.Allocs {
			if slices.Contains(list, a) {
				a.Job = was
			}
		}
	}
	block := func(w *world) {
		w.Evals = append(w.Evals, &structs.Evaluation{ID: "b", Namespace: w.job.Namespace, JobID: w.job.ID, Status: "blocked"})
	}
	full := func(w *world) {
		w.n1.ReservedResources.Cpu.CpuShares = 950
	}
	// On n1 is the neighbour that one rule does not allow, and not the one that the
	// other rule needs
	twoRules := func(j *simtest.JobSpec) {
		system(j)
		j.Groups[0].Separate = []simtest.RuleSpec{{App: "other"}}
		j.Groups[0].Colocate = []simtest.RuleSpec{{App: "db"}}
	}
	between := func(w *world) {
		other := w.a1.Copy()
		other.JobID, other.Job = "other", w.job.Copy()
		other.Job.ID, other.Job.Meta = "other", map[string]string{"app": "other"}
		w.Allocs = []*structs.Allocation{w.a0, other}
	}
	waitFor := func(w *world, reason string) {
		block(w)
		w.Evals[0].FailedTGAllocs = map[string]*structs.AllocMetric{"g": {ConstraintFiltered: map[string]int{reason + " {app=db}": 1}}}
	}
	moved := func(w *world) {
		w.a1.Name = "web.g[2]"
		for i, id := range []string{"before a0", "before a1"} {
			a := w.a0.Copy()
			a.ID, a.Name, a.CreateIndex = id, fmt.Sprintf("web.g[%d]", i), 0
			a.DesiredStatus, a.ClientStatus, a.DesiredDescription = "stop", "complete", "alloc is being migrated"
			w.Allocs = append(w.Allocs, a)
		}
	}
	runDeliberate(t, []deliberate{
		{name: "correct"},
		{name: "missing", wrong: drop, want: []string{"P9/forgotten", "P9/unplaced"}},
		{name: "missing, fits, somebody waits", wrong: func(w *world) { drop(w); block(w) }, want: []string{"P9/unplaced"}},
		// n0 has the static port in use, n1 is full
		{name: "missing, no room, nobody waits", wrong: func(w *world) { drop(w); full(w) }, want: []string{"P9/forgotten"}},
		{name: "missing with a reason", wrong: func(w *world) { drop(w); full(w); block(w) }},
		{name: "missing because of the quota", wrong: func(w *world) {
			drop(w)
			block(w)
			w.Quotas[0].Limits[0].Allocations = pointer.Of(1)
		}},
		{name: "too many", wrong: func(w *world) { w.job.TaskGroups[0].Count = 1 }, want: []string{"P9/index", "P9/over"}},
		{name: "index too high", wrong: func(w *world) { w.a1.Name = "web.g[2]" }, want: []string{"P9/index"}},
		// web.g[0] and web.g[1] were preempted, and web.g[2] runs on
		{name: "missing index preempted", wrong: func(w *world) {
			moved(w)
			for _, a := range w.Allocs[2:] {
				a.DesiredStatus, a.DesiredDescription = "evict", ""
			}
		}},
		// web.g[0] was preempted and placed when there was room, and web.g[1] had to migrate
		{name: "missing index after a preemption", wrong: func(w *world) {
			moved(w)
			w.a0.CreateIndex = 5
			w.Allocs[2].DesiredStatus, w.Allocs[2].DesiredDescription = "evict", ""
		}},
		// web.g[1] had to migrate, and web.g[0] was placed
		{name: "missing index moved", wrong: func(w *world) { moved(w); w.Stopped = map[string]bool{"before a0": true} }},
		{name: "missing index is new", wrong: moved, want: []string{"P9/index"}},
		// web.g[0] was missing before, was placed when there was room, and had to migrate again
		{name: "missing index twice", wrong: func(w *world) {
			moved(w)
			w.a0.CreateIndex, w.a0.DesiredStatus, w.a0.ClientStatus = 5, "stop", "complete"
			w.a0.DesiredDescription = "alloc is being migrated"
			w.store(100, 100, 100, 1)
			w.n0.SchedulingEligibility = "ineligible"
			full(w)
			block(w)
			w.Stopped = map[string]bool{"before a0": true}
		}},
		// web.g[0] had done its work in the version before, and was placed when there was room
		{name: "missing index after finished work", wrong: func(w *world) {
			moved(w)
			for _, a := range w.Allocs {
				if a.ID == "before a0" {
					old(w, a)
					a.DesiredStatus, a.DesiredDescription = "run", ""
				}
			}
		}},
		{name: "name twice", wrong: func(w *world) { w.a1.Name = w.a0.Name }, want: []string{"P9/names"}},
		{name: "old version", wrong: func(w *world) { old(w, w.a0) }, want: []string{"P9/outdated"}},
		{name: "node down", wrong: func(w *world) { w.n0.Status = "down" }, want: []string{"P9/node"}},
		{name: "node drains", wrong: func(w *world) { w.n0.DrainStrategy = &structs.DrainStrategy{} }, want: []string{"P9/node"}},
		{name: "evaluation left over", wrong: func(w *world) { block(w); w.Evals[0].Status = "pending" }, want: []string{"P9/evaluation"}},
		{name: "evaluation of a purged job", wrong: func(w *world) { block(w); w.Jobs, w.Allocs = nil, nil }, want: []string{"P9/evaluation"}},
		{name: "system", job: system},
		{name: "system missing", job: system, wrong: drop, want: []string{"P9/unplaced"}},
		{name: "system missing, nobody waits", job: system, wrong: func(w *world) { drop(w); full(w) }, want: []string{"P9/forgotten"}},
		{name: "system missing, waits for another class", job: system, wrong: func(w *world) {
			drop(w)
			full(w)
			block(w)
			w.Evals[0].ClassEligibility = map[string]bool{w.n1.ComputedClass: false}
		}, want: []string{"P9/forgotten"}},
		{name: "system missing with a reason", job: system, wrong: func(w *world) { drop(w); full(w); block(w) }},
		{name: "system missing because of the quota", job: system, wrong: func(w *world) {
			drop(w)
			block(w)
			w.Quotas[0].Limits[0].Allocations = pointer.Of(1)
		}, want: []string{"P9/forgotten"}},
		{name: "system missing because of the quota, waits for it", job: system, wrong: func(w *world) {
			drop(w)
			block(w)
			w.Evals[0].QuotaLimitReached = w.Namespaces[w.job.Namespace]
			w.Quotas[0].Limits[0].Allocations = pointer.Of(1)
		}},
		{name: "system missing, waits for the quota on a full node of another class", job: system, wrong: func(w *world) {
			drop(w)
			full(w)
			block(w)
			w.Evals[0].QuotaLimitReached = w.Namespaces[w.job.Namespace]
			w.Evals[0].ClassEligibility = map[string]bool{w.n1.ComputedClass: false}
			w.Quotas[0].Limits[0].Allocations = pointer.Of(1)
		}},
		{name: "system missing where a rule has no scope", job: func(j *simtest.JobSpec) {
			system(j)
			j.Groups[0].Separate = []simtest.RuleSpec{{App: "db", Scope: "${meta.zone}"}}
		}, wrong: func(w *world) {
			w.n0.Meta["zone"] = "z1"
			drop(w)
		}},
		{name: "system missing because of two rules, waits for one", job: twoRules, wrong: func(w *world) {
			between(w)
			waitFor(w, "colocate")
		}},
		{name: "system missing because of two rules, nobody waits for one", job: twoRules, wrong: func(w *world) {
			between(w)
			waitFor(w, "missing drivers")
		}, want: []string{"P9/forgotten"}},
		{name: "system missing because of separate, waits for colocate", job: twoRules, wrong: func(w *world) {
			between(w)
			waitFor(w, "colocate")
			db := w.a1.Copy()
			db.ID, db.JobID, db.Job = "db", "db", w.job.Copy()
			db.Job.ID, db.Job.Meta = "db", map[string]string{"app": "db"}
			w.Allocs = append(w.Allocs, db)
		}, want: []string{"P9/forgotten"}},
		{name: "system old version", job: system, wrong: func(w *world) { old(w, w.a0) }, want: []string{"P9/unplaced"}},
	}, func(w *world) []check.Violation { return check.Settled(w.Cluster) })
}

// TestFits checks that each reason to refuse a node is seen: n1 is the only node
// the third allocation could go to.
func TestFits(t *testing.T) {
	for _, c := range []struct {
		name  string
		job   func(*simtest.JobSpec)
		wrong func(*world)
		fits  bool
	}{
		{name: "fits", fits: true},
		{name: "cpu", wrong: func(w *world) { w.n1.ReservedResources.Cpu.CpuShares = 901 }},
		{name: "cpu just enough", wrong: func(w *world) { w.n1.ReservedResources.Cpu.CpuShares = 900 }, fits: true},
		{name: "memory", wrong: func(w *world) { w.n1.ReservedResources.Memory.MemoryMB = 901 }},
		{name: "disk", wrong: func(w *world) { w.n1.ReservedResources.Disk.DiskMB = 991 }},
		{name: "static port", wrong: func(w *world) { w.n1.ReservedResources.Networks.ReservedHostPorts = "8000" }},
		{name: "dynamic ports", wrong: func(w *world) { w.n1.ReservedResources.Networks.ReservedHostPorts = "21000-21002" }},
		{name: "one dynamic port", wrong: func(w *world) { w.n1.ReservedResources.Networks.ReservedHostPorts = "21000-21001" }, fits: true},
		{name: "devices", wrong: func(w *world) { w.n1.NodeResources.Devices = nil }},
		{name: "devices of two models", job: twoDevices, wrong: func(w *world) {
			// t4 for the second request leaves a100 for the first
			w.n1.NodeResources.Devices[0].Instances = w.n1.NodeResources.Devices[0].Instances[:1]
			w.n1.NodeResources.Devices = append(w.n1.NodeResources.Devices, &structs.NodeDeviceResource{
				Vendor: "nvidia", Type: "gpu", Name: "a100", Instances: []*structs.NodeDevice{{ID: "x", Healthy: true}},
			})
		}, fits: true},
		{name: "cores", job: func(j *simtest.JobSpec) { j.Groups[0].Tasks[0].CPU, j.Groups[0].Tasks[0].Cores = 0, 1 },
			wrong: func(w *world) { w.n1.ReservedResources.Cpu.ReservedCpuCores = []uint16{0, 1} }},
		{name: "quota", wrong: func(w *world) { w.Quotas[0].Limits[0].RegionLimit.CPU = 199 }},
		{name: "quota just enough", wrong: func(w *world) { w.Quotas[0].Limits[0].RegionLimit.CPU = 200 }, fits: true},
	} {
		t.Run(c.name, func(t *testing.T) {
			w := newWorld(t, c.job)
			w.Allocs = w.Allocs[:1] // only a0, which holds the port 8000 of n0
			if c.wrong != nil {
				c.wrong(w)
			}
			want := []string(nil)
			if c.fits {
				want = []string{"n1"}
			}
			must.Eq(t, want, w.Fits(w.job, "g"))
		})
	}
}

func twoDevices(j *simtest.JobSpec) {
	j.Groups[0].Tasks[0].Devices = append(j.Groups[0].Tasks[0].Devices, simtest.RequestSpec{Name: "nvidia/gpu/t4", Count: 1})
}
