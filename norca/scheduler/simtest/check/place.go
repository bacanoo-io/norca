// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package check

import (
	"fmt"
	"slices"
	"strconv"
	"strings"

	"github.com/bacanoo-io/norca/norca/norca/structs"
)

// Dynamic ports come from this range when the node sets none, both ends
// included.
const (
	defaultMinDynamicPort = 20000
	defaultMaxDynamicPort = 32000
)

// attribute looks up an interpolation such as ${node.datacenter} or
// ${meta.rack} on the node. A plain text stands for itself.
func attribute(n *structs.Node, target string) (string, bool) {
	name, ok := strings.CutPrefix(target, "${")
	if !ok {
		return target, true
	}
	name = strings.TrimSuffix(name, "}")
	switch name {
	case "node.unique.id":
		return n.ID, true
	case "node.unique.name":
		return n.Name, true
	case "node.datacenter":
		return n.Datacenter, true
	case "node.class":
		return n.NodeClass, true
	case "node.pool":
		return n.NodePool, true
	}
	if key, ok := strings.CutPrefix(name, "attr."); ok {
		v, found := n.Attributes[key]
		return v, found
	}
	if key, ok := strings.CutPrefix(name, "meta."); ok {
		v, found := n.Meta[key]
		return v, found
	}
	return "", false
}

// compare orders two values as the documentation says: as integers, then as
// floats, then as text.
func compare(a, b string) int {
	if x, err := strconv.ParseInt(a, 10, 64); err == nil {
		if y, err := strconv.ParseInt(b, 10, 64); err == nil {
			switch {
			case x < y:
				return -1
			case x > y:
				return 1
			}
			return 0
		}
	}
	if x, err := strconv.ParseFloat(a, 64); err == nil {
		if y, err := strconv.ParseFloat(b, 64); err == nil {
			switch {
			case x < y:
				return -1
			case x > y:
				return 1
			}
			return 0
		}
	}
	return strings.Compare(a, b)
}

// constraintHolds returns whether the node meets the constraint, and whether
// the checker knows the operand. The distinct_* operands are not about one node
// and are checked elsewhere.
func constraintHolds(n *structs.Node, c *structs.Constraint) (holds, known bool) {
	l, lok := attribute(n, c.LTarget)
	r, rok := attribute(n, c.RTarget)
	both := lok && rok
	switch c.Operand {
	case structs.ConstraintDistinctHosts, structs.ConstraintDistinctProperty:
		return true, true
	case "=", "==", "is":
		return both && l == r, true
	case "!=", "not":
		return lok != rok || l != r, true
	case "<":
		return both && compare(l, r) < 0, true
	case "<=":
		return both && compare(l, r) <= 0, true
	case ">":
		return both && compare(l, r) > 0, true
	case ">=":
		return both && compare(l, r) >= 0, true
	case structs.ConstraintAttributeIsSet:
		return lok, true
	case structs.ConstraintAttributeIsNotSet:
		return !lok, true
	case structs.ConstraintSetContainsAny:
		return both && slices.ContainsFunc(list(r), func(v string) bool { return slices.Contains(list(l), v) }), true
	case structs.ConstraintSetContains, structs.ConstraintSetContainsAll:
		return both && !slices.ContainsFunc(list(r), func(v string) bool { return !slices.Contains(list(l), v) }), true
	}
	return false, false
}

func list(s string) []string {
	parts := strings.Split(s, ",")
	for i := range parts {
		parts[i] = strings.TrimSpace(parts[i])
	}
	return parts
}

// constraintsOf returns the constraints of the job, the group and its tasks.
func constraintsOf(job *structs.Job, tg *structs.TaskGroup) []*structs.Constraint {
	out := slices.Concat(job.Constraints, tg.Constraints)
	for _, t := range tg.Tasks {
		out = append(out, t.Constraints...)
	}
	return out
}

func groupOf(job *structs.Job, name string) *structs.TaskGroup {
	if job == nil {
		return nil
	}
	for _, tg := range job.TaskGroups {
		if tg.Name == name {
			return tg
		}
	}
	return nil
}

func inDatacenters(job *structs.Job, dc string) bool {
	return slices.ContainsFunc(job.Datacenters, func(pattern string) bool {
		if prefix, ok := strings.CutSuffix(pattern, "*"); ok {
			return strings.HasPrefix(dc, prefix)
		}
		return pattern == dc
	})
}

// offers returns why the node is none for the group whatever runs on it, ""
// when it may be one.
func offers(n *structs.Node, job *structs.Job, tg *structs.TaskGroup) string {
	switch {
	case n.Status != "ready":
		return "the node is " + n.Status
	case n.DrainStrategy != nil || n.SchedulingEligibility != "eligible":
		return "the node is not eligible"
	case job.NodePool != "all" && job.NodePool != n.NodePool:
		return "the node is in the pool " + n.NodePool
	case !inDatacenters(job, n.Datacenter):
		return "the node is in the datacenter " + n.Datacenter
	}
	for _, t := range tg.Tasks {
		if d := n.Drivers[t.Driver]; d == nil || !d.Detected || !d.Healthy {
			return "the node has no healthy driver " + t.Driver
		}
	}
	for _, c := range constraintsOf(job, tg) {
		holds, known := constraintHolds(n, c)
		if !known {
			return "the checker does not know the operand " + c.Operand
		}
		if !holds {
			return fmt.Sprintf("the constraint %s %s %s does not hold", c.LTarget, c.Operand, c.RTarget)
		}
	}
	return ""
}

// ignored is a set of allocation IDs that are looked at as gone.
type ignored map[string]bool

// among returns the live allocations of a namespace that are not ignored.
func (c *Cluster) among(namespace string, skip ignored) []*structs.Allocation {
	var out []*structs.Allocation
	for _, a := range c.Allocs {
		if a.Namespace == namespace && Live(a) && !skip[a.ID] {
			out = append(out, a)
		}
	}
	return out
}

// distinctRefusal returns which distinct_hosts or distinct_property does not
// let one more allocation of the group on the node, beside the live ones that
// are not ignored.
func (c *Cluster) distinctRefusal(n *structs.Node, job *structs.Job, tg *structs.TaskGroup, skip ignored) string {
	siblings := c.among(job.Namespace, skip)
	siblings = slices.DeleteFunc(siblings, func(a *structs.Allocation) bool { return a.JobID != job.ID })
	refusal := func(con *structs.Constraint, group string) string {
		switch con.Operand {
		case structs.ConstraintDistinctHosts:
			for _, a := range siblings {
				if a.NodeID == n.ID && (group == "" || a.TaskGroup == group) {
					return "distinct_hosts: " + a.Name + " is on the node"
				}
			}
		case structs.ConstraintDistinctProperty:
			limit := 1
			if con.RTarget != "" {
				v, err := strconv.Atoi(con.RTarget)
				if err != nil {
					return "distinct_property with the limit " + con.RTarget
				}
				limit = v
			}
			value, ok := attribute(n, con.LTarget)
			if !ok {
				return "distinct_property: the node has no " + con.LTarget
			}
			count := 0
			for _, a := range siblings {
				if group != "" && a.TaskGroup != group {
					continue
				}
				if other := c.Nodes[a.NodeID]; other != nil {
					if v, ok := attribute(other, con.LTarget); ok && v == value {
						count++
					}
				}
			}
			if count >= limit {
				return fmt.Sprintf("distinct_property: %s=%s is used by %d others, the limit is %d", con.LTarget, value, count, limit)
			}
		}
		return ""
	}
	for _, con := range job.Constraints {
		if why := refusal(con, ""); why != "" {
			return why
		}
	}
	for _, con := range tg.Constraints {
		if why := refusal(con, tg.Name); why != "" {
			return why
		}
	}
	return ""
}

func selects(rule *structs.AllocAffinity, a *structs.Allocation) bool {
	tg := groupOf(a.Job, a.TaskGroup)
	if tg == nil || len(rule.Selector) == 0 {
		return false
	}
	return selectsMeta(rule, a.Job, tg)
}

func selectsMeta(rule *structs.AllocAffinity, job *structs.Job, tg *structs.TaskGroup) bool {
	for key, want := range rule.Selector {
		got, ok := tg.Meta[key]
		if !ok {
			got, ok = job.Meta[key]
		}
		if !ok || got != want {
			return false
		}
	}
	return true
}

// neighbourRefusal returns which required separate or colocate rule does not
// let one more allocation of the group on the node. notSeparated holds
// allocations that a separate rule passes over, see Placements. The rules of a job that
// runs on each node have no effect.
func (c *Cluster) neighbourRefusal(n *structs.Node, job *structs.Job, tg *structs.TaskGroup, skip, notSeparated ignored) string {
	if perNode(job) {
		return ""
	}
	look := func(rule *structs.AllocAffinity, pass ignored) (here, anywhere bool, why string) {
		scope := rule.Scope
		if scope == "" {
			scope = "${node.unique.id}"
		}
		domain, ok := attribute(n, scope)
		if !ok {
			return false, false, "the node has no " + scope
		}
		namespace := rule.Namespace
		if namespace == "" {
			namespace = job.Namespace
		}
		for _, a := range c.among(namespace, skip) {
			if pass[a.ID] || !selects(rule, a) {
				continue
			}
			// A neighbour on a node without the property is in no domain:
			// nothing can be placed beside it, so it does not count
			if other := c.Nodes[a.NodeID]; other != nil {
				if v, ok := attribute(other, scope); ok {
					anywhere = true
					here = here || v == domain
				}
			}
		}
		return here, anywhere, ""
	}
	for _, rule := range tg.Separate {
		if !rule.Required {
			continue
		}
		here, _, why := look(rule, notSeparated)
		if why != "" || here {
			return fmt.Sprintf("separate %v by %s: %s", rule.Selector, rule.Scope, why)
		}
	}
	for _, rule := range tg.Colocate {
		if !rule.Required {
			continue
		}
		here, anywhere, why := look(rule, nil)
		// The first allocation of a group that selects itself may go anywhere
		first := !anywhere && selectsMeta(rule, job, tg)
		if why != "" || !here && !first {
			return fmt.Sprintf("colocate %v by %s: %s", rule.Selector, rule.Scope, why)
		}
	}
	return ""
}

// Placements checks the allocations of after that before does not have: their
// node is one their job allows, and they got what their group asks for. The steps
// are the IDs of the allocations of the plan in its order (structs.Plan.Steps).
func Placements(before, after *Cluster, steps []string) []Violation {
	known := make(map[string]bool, len(before.Allocs))
	for _, a := range before.Allocs {
		known[a.ID] = true
	}
	var fresh []*structs.Allocation
	for _, a := range after.Allocs {
		if !known[a.ID] && Live(a) {
			fresh = append(fresh, a)
		}
	}

	isFresh := ignored{}
	for _, a := range fresh {
		isFresh[a.ID] = true
	}
	firstUsed := false

	// withLeaving is the state in which also those run that the plan stops
	// after the step: they were neighbours when the allocation was placed
	withLeaving := func(step int) *Cluster {
		c := *after
		c.Allocs = slices.Clone(after.Allocs)
		stays := map[string]bool{}
		for _, a := range after.Allocs {
			stays[a.ID] = Live(a)
		}
		for _, a := range before.Allocs {
			if Live(a) && !stays[a.ID] && slices.Index(steps, a.ID) > step {
				c.Allocs = append(c.Allocs, a)
			}
		}
		return &c
	}

	var out []Violation
	for _, a := range fresh {
		add := func(check, format string, args ...any) {
			out = append(out, Violation{Rule: RulePlacement, Check: check, Namespace: a.Namespace, Job: a.JobID, Group: a.TaskGroup,
				Node: after.nodeName(a.NodeID), Alloc: a.Name, Detail: fmt.Sprintf(format, args...)})
		}
		n, tg := after.Nodes[a.NodeID], groupOf(a.Job, a.TaskGroup)
		if n == nil || tg == nil {
			add("node", "the node or the group does not exist")
			continue
		}
		if why := offers(n, a.Job, tg); why != "" {
			add("node", "%s", why)
		}
		// While canaries wait, a plan can place two versions of a group. One that comes
		// later need not have the constraints of this one.
		self, beside := ignored{a.ID: true}, ignored{a.ID: true}
		for _, o := range fresh {
			if o.JobID == a.JobID && o.TaskGroup == a.TaskGroup && o.Job.Version != a.Job.Version &&
				slices.Index(steps, o.ID) > slices.Index(steps, a.ID) {
				beside[o.ID] = true
			}
		}
		if why := after.distinctRefusal(n, a.Job, tg, beside); why != "" {
			add("distinct", "%s", why)
		}
		// The rules hold when an allocation is placed, and only for the
		// group that has them. Another group of the same plan may have been
		// placed beside it later, which is allowed; the order is not known
		// here.
		later := ignored{}
		for _, o := range fresh {
			if o.JobID == a.JobID && o.TaskGroup != a.TaskGroup {
				later[o.ID] = true
			}
		}
		if why := after.neighbourRefusal(n, a.Job, tg, self, later); why != "" {
			step := slices.Index(steps, a.ID)
			if step < 0 || withLeaving(step).neighbourRefusal(n, a.Job, tg, self, later) != "" {
				// One allocation of the plan may have been there before all the
				// others, when it had no neighbour to go to yet
				if firstUsed || after.neighbourRefusal(n, a.Job, tg, isFresh, later) != "" {
					add("neighbours", "%s", why)
				}
				firstUsed = true
			}
		}
		out = append(out, given(after, a, n, tg)...)
	}
	return out
}

// given checks that the allocation holds what the group asks for.
func given(c *Cluster, a *structs.Allocation, n *structs.Node, tg *structs.TaskGroup) []Violation {
	var out []Violation
	add := func(check, format string, args ...any) {
		out = append(out, Violation{Rule: RulePlacement, Check: check, Namespace: a.Namespace, Job: a.JobID, Group: a.TaskGroup,
			Node: n.Name, Alloc: a.Name, Detail: fmt.Sprintf(format, args...)})
	}
	if a.AllocatedResources == nil {
		add("resources", "it holds nothing")
		return out
	}
	if disk := int64(tg.EphemeralDisk.SizeMB); a.AllocatedResources.Shared.DiskMB != disk {
		add("resources", "disk %d, asked %d", a.AllocatedResources.Shared.DiskMB, disk)
	}
	for _, t := range tg.Tasks {
		got := a.AllocatedResources.Tasks[t.Name]
		if got == nil {
			add("resources", "task %s holds nothing", t.Name)
			continue
		}
		cpu := int64(t.Resources.CPU)
		if t.Resources.Cores > 0 {
			cpu = n.NodeResources.Cpu.CpuShares / int64(max(n.NodeResources.Cpu.TotalCpuCores, 1)) * int64(t.Resources.Cores)
		}
		if got.Cpu.CpuShares != cpu {
			add("resources", "task %s: cpu %d, asked %d", t.Name, got.Cpu.CpuShares, cpu)
		}
		if len(got.Cpu.ReservedCores) != t.Resources.Cores {
			add("resources", "task %s: cores %v, asked %d", t.Name, got.Cpu.ReservedCores, t.Resources.Cores)
		}
		if got.Memory.MemoryMB != int64(t.Resources.MemoryMB) {
			add("resources", "task %s: memory %d, asked %d", t.Name, got.Memory.MemoryMB, t.Resources.MemoryMB)
		}
		var asked, held int
		for _, d := range t.Resources.Devices {
			asked += int(d.Count)
		}
		for _, d := range got.Devices {
			held += len(d.DeviceIDs)
		}
		if asked != held {
			add("devices", "task %s: %d devices, asked %d", t.Name, held, asked)
		}
	}
	for _, nw := range tg.Networks {
		for _, want := range slices.Concat(nw.ReservedPorts, nw.DynamicPorts) {
			i := slices.IndexFunc(a.AllocatedResources.Shared.Ports, func(p structs.AllocatedPortMapping) bool { return p.Label == want.Label })
			if i < 0 {
				add("ports", "no port %q", want.Label)
				continue
			}
			got := a.AllocatedResources.Shared.Ports[i].Value
			lo, hi := DynamicPorts(n)
			if want.Value != 0 && got != want.Value {
				add("ports", "port %q is %d, asked %d", want.Label, got, want.Value)
			}
			if want.Value == 0 && (got < lo || got > hi) {
				add("ports", "port %q is %d, outside %d-%d", want.Label, got, lo, hi)
			}
		}
	}
	return out
}

// DynamicPorts returns the range of the dynamic ports of the node, both ends
// included.
func DynamicPorts(n *structs.Node) (int, int) {
	lo, hi := n.NodeResources.MinDynamicPort, n.NodeResources.MaxDynamicPort
	if lo == 0 {
		lo = defaultMinDynamicPort
	}
	if hi == 0 {
		hi = defaultMaxDynamicPort
	}
	return lo, hi
}

// lacks returns what the node has too little of for one more allocation of
// the group, "" when it fits beside the live ones that are not ignored.
func (c *Cluster) lacks(n *structs.Node, tg *structs.TaskGroup, skip ignored) string {
	need := map[string]usage{}
	hooks := map[string]*structs.TaskLifecycleConfig{}
	cores := 0
	var devices []*structs.RequestedDevice
	for _, t := range tg.Tasks {
		cpu := int64(t.Resources.CPU)
		if t.Resources.Cores > 0 {
			cpu = n.NodeResources.Cpu.CpuShares / int64(max(n.NodeResources.Cpu.TotalCpuCores, 1)) * int64(t.Resources.Cores)
		}
		need[t.Name] = usage{cpu: cpu, memory: int64(t.Resources.MemoryMB), cores: t.Resources.Cores > 0}
		hooks[t.Name] = t.Lifecycle
		cores += t.Resources.Cores
		devices = append(devices, t.Resources.Devices...)
	}
	sum := phases(need, hooks)
	sum.disk = int64(tg.EphemeralDisk.SizeMB)

	freeCores, freeDevices, ports := coresOf(n), devicesOf(n), portsOf(n)
	for _, a := range c.liveOn(n.ID) {
		if skip[a.ID] || a.AllocatedResources == nil {
			continue
		}
		sum = sum.plus(allocUsage(a))
		for _, t := range a.AllocatedResources.Tasks {
			for _, id := range t.Cpu.ReservedCores {
				delete(freeCores, id)
			}
			for _, d := range t.Devices {
				for _, id := range d.DeviceIDs {
					delete(freeDevices, deviceKey(d.Vendor, d.Type, d.Name, id))
				}
			}
		}
		for _, p := range a.AllocatedResources.Shared.Ports {
			ports[portKey(p.HostIP, p.Value)] = a.Name
		}
	}
	has := room(n)
	switch {
	case sum.cpu > has.cpu:
		return "cpu"
	case sum.memory > has.memory:
		return "memory"
	case sum.disk > has.disk:
		return "disk"
	case cores > len(freeCores):
		return "cores"
	}

	// Every address of the node must have the ports free: the generator
	// makes nodes with one address
	for _, nw := range tg.Networks {
		for _, addr := range addresses(n) {
			mine := map[int]bool{}
			for _, p := range nw.ReservedPorts {
				if _, taken := ports[portKey(addr, p.Value)]; taken {
					return "port " + strconv.Itoa(p.Value)
				}
				mine[p.Value] = true
			}
			lo, hi := DynamicPorts(n)
			free := 0
			for p := lo; p <= hi && free < len(nw.DynamicPorts); p++ {
				if _, taken := ports[portKey(addr, p)]; !taken && !mine[p] {
					free++
				}
			}
			if free < len(nw.DynamicPorts) {
				return "dynamic ports"
			}
		}
	}

	models := map[string]int{}
	for key := range freeDevices {
		model, _, _ := strings.Cut(key, "#")
		models[model]++
	}
	if !deal(devices, models) {
		return "devices"
	}
	return ""
}

// equipped says whether the empty node has the devices of the group.
func equipped(n *structs.Node, tg *structs.TaskGroup) bool {
	models := map[string]int{}
	for key := range devicesOf(n) {
		model, _, _ := strings.Cut(key, "#")
		models[model]++
	}
	var devices []*structs.RequestedDevice
	for _, t := range tg.Tasks {
		devices = append(devices, t.Resources.Devices...)
	}
	return deal(devices, models)
}

func addresses(n *structs.Node) []string {
	var out []string
	for _, nw := range n.NodeResources.NodeNetworks {
		for _, a := range nw.Addresses {
			out = append(out, a.Address)
		}
	}
	return out
}

// deal says whether every request can have its devices, all of one model, by
// trying each model for each request.
func deal(requests []*structs.RequestedDevice, models map[string]int) bool {
	if len(requests) == 0 {
		return true
	}
	first, rest := requests[0], requests[1:]
	for _, model := range sortedKeys(models) {
		if models[model] < int(first.Count) || !isModel(first.Name, model) {
			continue
		}
		models[model] -= int(first.Count)
		ok := deal(rest, models)
		models[model] += int(first.Count)
		if ok {
			return true
		}
	}
	return false
}

// isModel: a request names a type, a vendor/type, or a vendor/type/name.
func isModel(request, model string) bool {
	want, have := strings.SplitN(request, "/", 3), strings.SplitN(model, "/", 3)
	switch len(want) {
	case 1:
		return want[0] == have[1]
	case 2:
		return want[0] == have[0] && want[1] == have[1]
	}
	return request == model
}

// quotaRefusal returns the dimension of the namespace's quota that has no room
// for one more allocation of the group on the node.
func (c *Cluster) quotaRefusal(n *structs.Node, job *structs.Job, tg *structs.TaskGroup, skip ignored) string {
	quota := c.Namespaces[job.Namespace]
	for _, q := range c.Quotas {
		limit := c.quotaLimit(q)
		if q.Name != quota || limit == nil {
			continue
		}
		sub := *c
		sub.Allocs = slices.DeleteFunc(slices.Clone(c.Allocs), func(a *structs.Allocation) bool { return skip[a.ID] })
		used := sub.quotaRecount(quota)
		need, hooks := map[string]usage{}, map[string]*structs.TaskLifecycleConfig{}
		for _, t := range tg.Tasks {
			cpu := int64(t.Resources.CPU)
			if t.Resources.Cores > 0 {
				cpu = n.NodeResources.Cpu.CpuShares / int64(max(n.NodeResources.Cpu.TotalCpuCores, 1)) * int64(t.Resources.Cores)
			}
			// Without memory oversubscription, which the generator leaves off
			need[t.Name] = usage{cpu: cpu, memory: int64(t.Resources.MemoryMB), memoryMax: int64(t.Resources.MemoryMB), cores: t.Resources.Cores > 0}
			hooks[t.Name] = t.Lifecycle
		}
		u := phases(need, hooks)
		over := func(limit int, value int64) bool { return limit != 0 && value > int64(max(limit, 0)) }
		if r := limit.RegionLimit; r != nil {
			switch {
			case over(r.CPU, used.cpu+u.cpu):
				return "quota cpu"
			case over(r.MemoryMB, used.memory+u.memory):
				return "quota memory"
			case over(r.MemoryMaxMB, used.memoryMax+u.memoryMax):
				return "quota memory_max"
			}
		}
		if limit.Allocations != nil && over(*limit.Allocations, used.allocs+1) {
			return "quota allocations"
		}
	}
	return ""
}

// refusal returns why one more allocation of the group cannot go to the node
// without stopping anything but skip, "" when it can.
func (c *Cluster) refusal(n *structs.Node, job *structs.Job, tg *structs.TaskGroup, skip ignored) string {
	if why := offers(n, job, tg); why != "" {
		return why
	}
	if why := c.distinctRefusal(n, job, tg, skip); why != "" {
		return why
	}
	if why := c.neighbourRefusal(n, job, tg, skip, nil); why != "" {
		return why
	}
	if why := c.lacks(n, tg, skip); why != "" {
		return "no room: " + why
	}
	return c.quotaRefusal(n, job, tg, skip)
}

// Fits returns the nodes that can take one more allocation of the group
// without stopping anything.
func (c *Cluster) Fits(job *structs.Job, group string) []string {
	tg := groupOf(job, group)
	if tg == nil {
		return nil
	}
	var out []string
	for _, n := range c.sortedNodes() {
		if c.refusal(n, job, tg, nil) == "" {
			out = append(out, n.Name)
		}
	}
	return out
}
