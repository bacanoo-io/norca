// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

// Package check looks at a cluster and says which rules of the scheduling it
// breaks. It is the independent half of the simulation in simtest: it reads the
// data types of the structs package and nothing else. It calls no function and
// no method of the scheduler, of the plan applier, or of the resource, port,
// device and quota arithmetic in structs, and calculates everything again from
// the documented meaning. A test holds the import list to that.
//
// Every function returns the broken rules as a list of Violation, in a fixed
// order, and never changes what it reads.
//
// What counts as live. An allocation holds its resources, its quota and its
// place in the count until the servers stop or evict it, or the client reports
// it complete, failed or lost. The servers give the room of a stopped
// allocation away at once, while its tasks may still be shutting down; the
// checker follows that rule and does not question it.
package check

import (
	"cmp"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/bacanoo-io/norca/norca/norca/structs"
)

// Rules. The names are those of the properties in the review plan of the
// scheduler, extended by the ones that have no number there.
const (
	RuleDeterministic = "P1"
	RuleOrderFree     = "P2"
	RuleConserved     = "P3"
	RuleFinite        = "P4"
	RuleNoWrap        = "P5"
	RuleMonotone      = "P6"
	RuleOvercommit    = "P7"
	RuleAccepted      = "P8"
	RuleCount         = "P9"
	RuleLeftover      = "P10"

	// RuleQuota: the stored usage equals a recount, and no plan passes a
	// limit.
	RuleQuota = "quota"

	// RulePlacement: a new allocation is on a node its job allows, with
	// what its group asked for.
	RulePlacement = "placement"

	// RuleUpdate: a rolling update stays within max_parallel.
	RuleUpdate = "update"

	// RuleVersion: a new allocation has the version of the job that is due.
	RuleVersion = "version"

	// RuleReadOnly: a scheduler does not write to an object of the state.
	RuleReadOnly = "read-only"

	// RuleError: an evaluation or an event ended with an error or a panic.
	RuleError = "error"
)

// Violation is one broken rule.
type Violation struct {
	// Rule is one of the constants above.
	Rule string

	// Check names the check of the rule, for example "cpu" or "ports". The
	// pair of both identifies a kind of defect: the shortening of a failing
	// run keeps it.
	Check string

	Namespace string
	Job       string
	Group     string
	Node      string
	Alloc     string

	// Detail is for the reader.
	Detail string
}

// Kind returns the rule and the check.
func (v Violation) Kind() string { return v.Rule + "/" + v.Check }

func (v Violation) String() string {
	var b strings.Builder
	b.WriteString(v.Kind())
	for _, f := range []struct{ name, value string }{
		{"job", v.Job}, {"group", v.Group}, {"node", v.Node}, {"alloc", v.Alloc},
	} {
		if f.value != "" {
			fmt.Fprintf(&b, " %s=%s", f.name, f.value)
		}
	}
	b.WriteString(": ")
	b.WriteString(v.Detail)
	return b.String()
}

// Cluster is a state to check. The objects are only read.
type Cluster struct {
	Nodes       map[string]*structs.Node
	Pools       map[string]*structs.NodePool
	Jobs        []*structs.Job
	Allocs      []*structs.Allocation
	Evals       []*structs.Evaluation
	Deployments []*structs.Deployment

	// Namespaces maps the name of a namespace to that of its quota, "" for
	// none.
	Namespaces map[string]string
	Quotas     []*structs.QuotaSpec
	Usages     map[string]*structs.QuotaUsage

	// Lost maps the allocations that were lost to when they were. The caller
	// noted it: the state may have it wrong.
	Lost map[string]Moment

	// ClientEnd maps the allocations whose client is cut off to when it will have stopped them,
	// by what it has of the changes of the servers. The caller noted it: the servers do not
	// know it. Only those are here that the client stops by itself.
	ClientEnd map[string]time.Time

	// Window is how much of a time may be left when the scheduler takes it as over, so that
	// evaluations come together. It is a rule of the scheduler: the caller has it from there.
	Window time.Duration

	// NewWork has, for each job and group, the versions of the job from which on the tasks
	// are other ones than before, and those for which all work was asked for again, in
	// ascending order. The caller noted it when it registered them. A version that is not
	// here has the work of the one before.
	NewWork map[JobKey]map[string][]uint64

	// Region is the region of the servers.
	Region string
}

// Moment is a time and the index that the state had then.
type Moment struct {
	Time  time.Time
	Index uint64
}

// JobKey identifies a job.
type JobKey struct{ Namespace, ID string }

// Live returns whether the allocation holds its resources.
func Live(a *structs.Allocation) bool {
	switch a.DesiredStatus {
	case "stop", "evict":
		return false
	}
	switch a.ClientStatus {
	case "complete", "failed", "lost":
		return false
	}
	return true
}

// Job returns the current version of the job, nil if there is none.
func (c *Cluster) Job(namespace, id string) *structs.Job {
	for _, j := range c.Jobs {
		if j.Namespace == namespace && j.ID == id {
			return j
		}
	}
	return nil
}

// LiveOf returns the live allocations of a group ("" for the whole job).
func (c *Cluster) LiveOf(namespace, job, group string) []*structs.Allocation {
	var out []*structs.Allocation
	for _, a := range c.Allocs {
		if a.Namespace == namespace && a.JobID == job && (group == "" || a.TaskGroup == group) && Live(a) {
			out = append(out, a)
		}
	}
	return out
}

// liveOn returns the live allocations of a node.
func (c *Cluster) liveOn(node string) []*structs.Allocation {
	var out []*structs.Allocation
	for _, a := range c.Allocs {
		if a.NodeID == node && Live(a) {
			out = append(out, a)
		}
	}
	return out
}

func (c *Cluster) nodeName(id string) string {
	if n := c.Nodes[id]; n != nil {
		return n.Name
	}
	return id
}

// sortedNodes returns the nodes by ID, so that reports have a fixed order.
func (c *Cluster) sortedNodes() []*structs.Node {
	out := make([]*structs.Node, 0, len(c.Nodes))
	for _, n := range c.Nodes {
		out = append(out, n)
	}
	slices.SortFunc(out, func(a, b *structs.Node) int { return cmp.Compare(a.ID, b.ID) })
	return out
}

// usage is what an allocation holds of the plain dimensions. The CPU of a task is
// that of its reserved cores if cores is set.
type usage struct {
	cpu, memory, memoryMax, disk int64
	cores                        bool
}

func (u usage) plus(o usage) usage {
	return usage{cpu: u.cpu + o.cpu, memory: u.memory + o.memory, memoryMax: u.memoryMax + o.memoryMax, disk: u.disk + o.disk}
}

func (u usage) most(o usage) usage {
	return usage{cpu: max(u.cpu, o.cpu), memory: max(u.memory, o.memory), memoryMax: max(u.memoryMax, o.memoryMax), disk: max(u.disk, o.disk)}
}

// Tasks run in three phases: before the main tasks, with them, and after
// them. A prestart task with a sidecar runs through all three. What the
// allocation holds is the largest phase, for each dimension by itself. Its
// reserved cores are its own through all three.
func phases(tasks map[string]usage, hooks map[string]*structs.TaskLifecycleConfig) usage {
	var always, before, during, after usage
	for name, u := range tasks {
		if u.cores {
			always.cpu += u.cpu
			u.cpu = 0
		}
		hook, sidecar := "", false
		if lc := hooks[name]; lc != nil {
			hook, sidecar = lc.Hook, lc.Sidecar
		}
		switch hook {
		case "prestart":
			if sidecar {
				always = always.plus(u)
			} else {
				before = before.plus(u)
			}
		case "poststop":
			after = after.plus(u)
		default:
			during = during.plus(u)
		}
	}
	return always.plus(before.most(during).most(after))
}

func allocUsage(a *structs.Allocation) usage {
	if a.AllocatedResources == nil {
		return usage{}
	}
	tasks := make(map[string]usage, len(a.AllocatedResources.Tasks))
	for name, t := range a.AllocatedResources.Tasks {
		u := usage{cpu: t.Cpu.CpuShares, memory: t.Memory.MemoryMB, memoryMax: t.Memory.MemoryMaxMB, cores: len(t.Cpu.ReservedCores) > 0}
		if u.memoryMax == 0 {
			u.memoryMax = u.memory
		}
		tasks[name] = u
	}
	u := phases(tasks, a.AllocatedResources.TaskLifecycles)
	u.disk = a.AllocatedResources.Shared.DiskMB
	return u
}

// room returns what the node offers to allocations.
func room(n *structs.Node) usage {
	u := usage{
		cpu:    n.NodeResources.Cpu.CpuShares,
		memory: n.NodeResources.Memory.MemoryMB,
		disk:   n.NodeResources.Disk.DiskMB,
	}
	if r := n.ReservedResources; r != nil {
		cpu, total := r.Cpu.CpuShares, int64(n.NodeResources.Cpu.TotalCpuCores)
		if cores := int64(len(r.Cpu.ReservedCpuCores)); cores > 0 && total > 0 {
			// the cores of the host take their MHz with them
			cpu = max(cpu, n.NodeResources.Cpu.CpuShares*min(cores, total)/total)
		}
		u.cpu -= cpu
		u.memory -= r.Memory.MemoryMB
		u.disk -= r.Disk.DiskMB
	}
	return u
}

// Overcommit checks P7: no node over its resources, and no port, core or
// device in two hands.
func Overcommit(c *Cluster) []Violation {
	var out []Violation
	for _, n := range c.sortedNodes() {
		add := func(check, alloc, format string, args ...any) {
			out = append(out, Violation{Rule: RuleOvercommit, Check: check, Node: n.Name, Alloc: alloc,
				Detail: fmt.Sprintf(format, args...)})
		}
		allocs := c.liveOn(n.ID)
		var used usage
		for _, a := range allocs {
			used = used.plus(allocUsage(a))
		}
		has := room(n)
		for _, d := range []struct {
			name      string
			used, has int64
		}{{"cpu", used.cpu, has.cpu}, {"memory", used.memory, has.memory}, {"disk", used.disk, has.disk}} {
			if d.used > 0 && d.used > d.has {
				add(d.name, "", "%d used of %d by %d allocations", d.used, d.has, len(allocs))
			}
		}

		cores := coresOf(n)
		ports := portsOf(n)
		devices := devicesOf(n)
		for _, a := range allocs {
			if a.AllocatedResources == nil {
				continue
			}
			for _, name := range sortedKeys(a.AllocatedResources.Tasks) {
				t := a.AllocatedResources.Tasks[name]
				for _, id := range t.Cpu.ReservedCores {
					owner, known := cores[id]
					switch {
					case !known:
						add("cores", a.Name, "core %d does not exist or is not reservable", id)
					case owner != "":
						add("cores", a.Name, "core %d is also held by %s", id, owner)
					default:
						cores[id] = a.Name + "/" + name
					}
				}
				for _, dev := range t.Devices {
					for _, id := range dev.DeviceIDs {
						key := deviceKey(dev.Vendor, dev.Type, dev.Name, id)
						owner, known := devices[key]
						switch {
						case !known:
							add("devices", a.Name, "device %s does not exist or is not healthy", key)
						case owner != "":
							add("devices", a.Name, "device %s is also held by %s", key, owner)
						default:
							devices[key] = a.Name + "/" + name
						}
					}
				}
			}
			for _, p := range a.AllocatedResources.Shared.Ports {
				key := portKey(p.HostIP, p.Value)
				switch owner, taken := ports[key]; {
				case p.Value <= 0 || p.Value > 65535:
					add("ports", a.Name, "port %q has the number %d", p.Label, p.Value)
				case taken:
					add("ports", a.Name, "port %s is also held by %s", key, owner)
				default:
					ports[key] = a.Name
				}
			}
		}
	}
	return out
}

// coresOf returns the cores that can be given to tasks, with no owner.
func coresOf(n *structs.Node) map[uint16]string {
	out := make(map[uint16]string)
	for _, id := range n.NodeResources.Cpu.ReservableCpuCores {
		out[id] = ""
	}
	if n.ReservedResources != nil {
		for _, id := range n.ReservedResources.Cpu.ReservedCpuCores {
			delete(out, id)
		}
	}
	return out
}

func portKey(ip string, port int) string { return ip + ":" + strconv.Itoa(port) }

// portsOf returns the ports that the node keeps for itself.
func portsOf(n *structs.Node) map[string]string {
	out := make(map[string]string)
	for _, nw := range n.NodeResources.NodeNetworks {
		for _, addr := range nw.Addresses {
			lists := []string{addr.ReservedPorts}
			if n.ReservedResources != nil {
				lists = append(lists, n.ReservedResources.Networks.ReservedHostPorts)
			}
			for _, list := range lists {
				for _, p := range portList(list) {
					out[portKey(addr.Address, p)] = "the node"
				}
			}
		}
	}
	return out
}

// ReservedPorts returns the ports that the node keeps for itself on its first
// address.
func ReservedPorts(n *structs.Node) []int {
	if n.ReservedResources == nil {
		return nil
	}
	return portList(n.ReservedResources.Networks.ReservedHostPorts)
}

// portList reads "22,80,8000-8010".
func portList(s string) []int {
	var out []int
	for part := range strings.SplitSeq(s, ",") {
		from, to, isRange := strings.Cut(strings.TrimSpace(part), "-")
		a, err := strconv.Atoi(from)
		if err != nil {
			continue
		}
		b := a
		if isRange {
			if b, err = strconv.Atoi(to); err != nil {
				continue
			}
		}
		for p := a; p <= b; p++ {
			out = append(out, p)
		}
	}
	return out
}

func deviceKey(vendor, typ, name, id string) string {
	return vendor + "/" + typ + "/" + name + "#" + id
}

// devicesOf returns the healthy device instances of the node, with no owner.
func devicesOf(n *structs.Node) map[string]string {
	out := make(map[string]string)
	for _, d := range n.NodeResources.Devices {
		for _, inst := range d.Instances {
			if inst.Healthy {
				out[deviceKey(d.Vendor, d.Type, d.Name, inst.ID)] = ""
			}
		}
	}
	return out
}

func sortedKeys[V any](m map[string]V) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	slices.Sort(out)
	return out
}

// quotaUse is the recount of a quota.
type quotaUse struct{ cpu, memory, memoryMax, allocs int64 }

func (c *Cluster) quotaRecount(quota string) quotaUse {
	var sum quotaUse
	for _, a := range c.Allocs {
		if c.Namespaces[a.Namespace] != quota || !Live(a) {
			continue
		}
		u := allocUsage(a)
		sum.cpu += u.cpu
		sum.memory += u.memory
		sum.memoryMax += u.memoryMax
		sum.allocs++
	}
	return sum
}

func (c *Cluster) quotaLimit(q *structs.QuotaSpec) *structs.QuotaLimit {
	for _, l := range q.Limits {
		if l.Region == c.Region {
			return l
		}
	}
	return nil
}

// Quota checks that the stored usage of every quota equals a recount over the
// allocations and is not negative.
func Quota(c *Cluster) []Violation {
	var out []Violation
	for _, q := range c.Quotas {
		limit := c.quotaLimit(q)
		if limit == nil {
			continue
		}
		want := c.quotaRecount(q.Name)
		var got quotaUse
		stored := c.Usages[q.Name]
		if stored != nil {
			for _, used := range stored.Used {
				if used.Region != c.Region {
					continue
				}
				if r := used.RegionLimit; r != nil {
					got.cpu += int64(r.CPU)
					got.memory += int64(r.MemoryMB)
					got.memoryMax += int64(r.MemoryMaxMB)
				}
				if used.Allocations != nil {
					got.allocs += int64(*used.Allocations)
				}
			}
		}
		if got != want {
			out = append(out, Violation{Rule: RuleQuota, Check: "recount",
				Detail: fmt.Sprintf("quota %s stores %+v, the allocations add up to %+v", q.Name, got, want)})
		}
		if got.cpu < 0 || got.memory < 0 || got.memoryMax < 0 || got.allocs < 0 {
			out = append(out, Violation{Rule: RuleNoWrap, Check: "quota",
				Detail: fmt.Sprintf("quota %s has a negative usage %+v", q.Name, got)})
		}
	}
	return out
}

// QuotaGrowth checks that a plan did not raise a dimension of a quota beyond
// its limit: over the limit is allowed only for what was over it before and
// did not grow.
func QuotaGrowth(before, after *Cluster) []Violation {
	var out []Violation
	for _, q := range after.Quotas {
		limit := after.quotaLimit(q)
		if limit == nil {
			continue
		}
		was, is := before.quotaRecount(q.Name), after.quotaRecount(q.Name)
		type dim struct {
			name           string
			limit, was, is int64
		}
		dims := []dim{}
		if r := limit.RegionLimit; r != nil {
			dims = append(dims, dim{"cpu", int64(r.CPU), was.cpu, is.cpu},
				dim{"memory", int64(r.MemoryMB), was.memory, is.memory},
				dim{"memory_max", int64(r.MemoryMaxMB), was.memoryMax, is.memoryMax})
		}
		if limit.Allocations != nil {
			dims = append(dims, dim{"allocations", int64(*limit.Allocations), was.allocs, is.allocs})
		}
		for _, d := range dims {
			// 0 is unlimited, below 0 is nothing at all
			if d.limit == 0 {
				continue
			}
			if d.is > max(d.limit, 0) && d.is > d.was {
				out = append(out, Violation{Rule: RuleQuota, Check: "limit",
					Detail: fmt.Sprintf("quota %s: %s went from %d to %d, the limit is %d", q.Name, d.name, d.was, d.is, d.limit)})
			}
		}
	}
	return out
}
