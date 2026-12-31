// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package scheduler

import (
	"fmt"
	"math/rand/v2"
	"os"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/shoenig/test/must"

	"github.com/bacanoo-io/norca/norca/ci"
	"github.com/bacanoo-io/norca/norca/helper/testlog"
	"github.com/bacanoo-io/norca/norca/norca/mock"
	"github.com/bacanoo-io/norca/norca/norca/state"
	"github.com/bacanoo-io/norca/norca/norca/structs"
	psstructs "github.com/bacanoo-io/norca/norca/plugins/shared/structs"
)

// TestFeasibility_SharedClasses asks both stacks which nodes take the groups of random jobs,
// with many equal nodes in few computed classes. The answers have to be those without any
// class, and a class that a blocked evaluation would not wait for has no node that takes work.
//
// The nodes of a class differ in all that is not in the hash: names, addresses, unique
// attributes, measured sizes, the meta of a machine of the node scaling, the health of drivers
// and devices, networks, host volumes and CSI plugins.
//
// NORCA_SCHED_SEEDS=n runs so many seeds.
func TestFeasibility_SharedClasses(t *testing.T) {
	ci.Parallel(t)
	seeds := 400
	if n, err := strconv.Atoi(os.Getenv("NORCA_SCHED_SEEDS")); err == nil {
		seeds = n
	}
	asked, taken, refusedByClass, shared, short, escaped := 0, 0, 0, 0, 0, 0
	for seed := range uint64(seeds) {
		g := &classGen{Rand: rand.New(rand.NewPCG(seed, 1))}
		for range 3 {
			g.kinds = append(g.kinds, g.kind())
		}
		store := state.TestStateStore(t)
		for i, id := range []string{"vol0", "vol1"} {
			must.NoError(t, store.UpsertCSIVolume(uint64(10+i), []*structs.CSIVolume{{
				ID: id, Name: id, Namespace: structs.DefaultNamespace, PluginID: fmt.Sprint("csi", i),
				RequestedCapabilities: []*structs.CSIVolumeCapability{{AccessMode: structs.CSIVolumeAccessModeMultiNodeMultiWriter,
					AttachmentMode: structs.CSIVolumeAttachmentModeFilesystem}}}}))
		}
		if g.chance(40) {
			must.NoError(t, store.UpsertNetworkPolicies(structs.MsgTypeTestSetup, 20, []*structs.NetworkPolicy{{Name: "deny",
				Namespace: structs.DefaultNamespace, Selector: map[string]string{"app": "g1"}, DefaultDeny: []string{"ingress"},
				Enforcement: "required"}}))
		}
		var nodes []*structs.Node
		for i := range 14 {
			nodes = append(nodes, g.node(t, i))
		}
		classes := map[string][]*structs.Node{}
		for _, n := range nodes {
			classes[n.ComputedClass] = append(classes[n.ComputedClass], n)
		}
		shared += len(nodes) - len(classes)
		job := g.job()

		for _, kind := range []string{structs.JobTypeService, structs.JobTypeSystem} {
			newStack := func(ctx Context) Stack {
				if kind == structs.JobTypeSystem {
					return NewSystemStack(false, ctx)
				}
				return NewGenericStack(false, ctx)
			}
			newCtx := func() (*EvalContext, Stack) {
				ctx := NewEvalContext(nil, store, &structs.Plan{Job: job, NodeUpdate: map[string][]*structs.Allocation{},
					NodeAllocation: map[string][]*structs.Allocation{}, NodePreemptions: map[string][]*structs.Allocation{}}, testlog.HCLogger(t))
				stack := newStack(ctx)
				stack.SetJob(job)
				return ctx, stack
			}
			ask := func(stack Stack, n *structs.Node, tg *structs.TaskGroup) bool {
				stack.SetNodes([]*structs.Node{n})
				return stack.Select(tg, &SelectOptions{AllocName: structs.AllocName(job.ID, tg.Name, 0)}) != nil
			}

			ctx, stack := newCtx()
			fits := map[string]bool{} // the classes with a node that takes a group
			full := map[string]bool{} // those with a node that is refused only for the room or an address
			for round := range 2 {
				for _, tg := range job.TaskGroups {
					for _, i := range g.Perm(len(nodes)) {
						n := nodes[i]
						aloneCtx, alone := newCtx()
						want := ask(alone, n, tg)
						got := ask(stack, n, tg)
						if got != want {
							t.Fatalf("seed %d, %s, round %d: node %s of class %s takes %s: %v, without a class %v (%v)\nconstraints %v",
								seed, kind, round, n.Name, n.ComputedClass, tg.Name, got, want, ctx.Metrics().ConstraintFiltered, constraintsOf(job, tg))
						}
						asked++
						if aloneCtx.Metrics().NodesExhausted > 0 {
							full[n.ComputedClass] = true
						}
						if want {
							taken++
							fits[n.ComputedClass] = true
						}
						if ctx.Metrics().ConstraintFiltered[filteredByClass] > 0 {
							refusedByClass++
						}
						// The end of a policy wakes only an evaluation that names it
						reason := policyReason(aloneCtx)
						must.Eq(t, reason, policyReason(ctx), must.Sprintf("seed %d, %s, round %d: node %s and %s", seed, kind, round, n.Name, tg.Name))
					}
				}
			}
			elig := ctx.Eligibility()
			for class, eligible := range elig.GetClasses() {
				if !eligible && fits[class] && !elig.HasEscaped() {
					t.Fatalf("seed %d, %s: a blocked evaluation would not wait for the class %s, of which a node takes work", seed, kind, class)
				}
			}
			list := elig.DeviceShortClasses()
			for _, class := range list {
				short++
				if fits[class] {
					t.Fatalf("seed %d, %s: the class %s counts as short, and a node of it takes work", seed, kind, class)
				}
			}
			if elig.HasEscaped() && !slices.ContainsFunc(job.TaskGroups, func(tg *structs.TaskGroup) bool { return len(tg.Volumes) > 0 }) {
				// Without a volume only the node itself decides here: each class of which every
				// node is refused for what it is counts as short, else the end of an allocation wakes the work for nothing
				escaped++
				for class := range classes {
					if !fits[class] && !full[class] && !slices.Contains(list, class) {
						t.Fatalf("seed %d, %s: no node of the class %s takes work, and it does not count as short", seed, kind, class)
					}
				}
			}
		}
	}
	t.Logf("%d questions, %d yes, %d refused by the class, %d nodes in a class with others, %d short classes, %d jobs that escape", asked, taken, refusedByClass, shared, short, escaped)
	// The test says something only when the nodes share classes and the answers differ
	must.Positive(t, refusedByClass)
	must.Positive(t, short)
	must.Positive(t, escaped)
	must.Between(t, asked/20, taken, asked*19/20)
}

// policyReason returns the reason of a network policy why the last node was filtered, or "".
func policyReason(ctx *EvalContext) string {
	for reason := range ctx.Metrics().ConstraintFiltered {
		if structs.NetworkPolicyFiltered(reason) {
			return reason
		}
	}
	return ""
}

func constraintsOf(job *structs.Job, tg *structs.TaskGroup) string {
	var out []string
	for _, list := range [][]*structs.Constraint{job.Constraints, tg.Constraints, tg.Tasks[0].Constraints} {
		for _, c := range list {
			out = append(out, c.String())
		}
	}
	return strings.Join(out, "; ")
}

type classGen struct {
	*rand.Rand
	kinds []nodeKind
}

// nodeKind is what the nodes of a computed class have in common.
type nodeKind struct {
	class, zone, rack string
	nftables, driver  bool
	models            map[string]int64 // to the GiB of memory
}

func (g *classGen) kind() nodeKind {
	k := nodeKind{class: choose(g, "a", "b"), zone: choose(g, "1", "2"), rack: choose(g, "1", "1", "2"),
		nftables: g.chance(50), driver: g.chance(80), models: map[string]int64{}}
	for _, model := range []string{"m1", "m2"} {
		if g.chance(70) {
			k.models[model] = choose(g, int64(8), 16)
		}
	}
	return k
}

func (g *classGen) chance(percent int) bool { return g.IntN(100) < percent }

func choose[T any](g *classGen, values ...T) T { return values[g.IntN(len(values))] }

func (g *classGen) node(t *testing.T, i int) *structs.Node {
	n := mock.Node()
	n.ID, n.Name = fmt.Sprintf("%08x-0000-0000-0000-%012d", g.Uint32(), i), fmt.Sprint("n", i)
	n.HostVolumes, n.CSINodePlugins = map[string]*structs.ClientHostVolumeConfig{}, map[string]*structs.CSIInfo{}

	// In the hash
	k := choose(g, g.kinds...)
	n.NodeClass, n.Attributes["zone"], n.Meta["rack"] = k.class, k.zone, k.rack
	if k.nftables {
		n.Attributes[structs.NetworkPolicyNftablesAttr] = "true"
	}
	if !k.driver {
		delete(n.Attributes, "driver.exec")
		delete(n.Drivers, "exec")
	}

	// Not in the hash
	n.Attributes["unique.hostname"] = n.Name
	n.Attributes[structs.NodeAttrAdvertiseAddress] = fmt.Sprint("10.0.0.", i%4)
	n.Attributes[structs.NodeAttrAllocMigrateAddress] = fmt.Sprint("10.0.1.", i%4)
	n.Meta["unique.slot"] = fmt.Sprint(i % 3)
	for _, name := range measuredAttributes {
		n.Attributes[name] = fmt.Sprint(1000 + g.IntN(4))
	}
	if g.chance(70) {
		n.Meta[structs.NodeMetaInstance], n.Meta[structs.NodeMetaRequest] = n.Name, fmt.Sprint("r", i%3)
		n.Meta[structs.NodeMetaCreatedAt] = fmt.Sprintf("2026-12-%02dT00:00:00Z", 1+i)
		n.Meta[structs.NodeMetaCertExpires] = fmt.Sprintf("2027-02-%02dT00:00:00Z", 1+i)
	}
	if info := n.Drivers["exec"]; info != nil {
		n.Drivers["exec"] = &structs.DriverInfo{Detected: true, Healthy: g.chance(80)}
	}
	if g.chance(50) {
		n.HostVolumes["data"] = &structs.ClientHostVolumeConfig{Name: "data", ReadOnly: g.chance(40)}
	}
	for p := range 2 {
		if g.chance(70) {
			n.CSINodePlugins[fmt.Sprint("csi", p)] = &structs.CSIInfo{PluginID: fmt.Sprint("csi", p), Healthy: g.chance(80),
				NodeInfo: &structs.CSINodeInfo{MaxVolumes: int64(g.IntN(3))}}
		}
	}
	n.NodeResources.Networks = []*structs.NetworkResource{{Mode: "host", Device: "eth0", IP: "192.168.0.100", CIDR: "192.168.0.100/32"}}
	if g.chance(70) {
		n.NodeResources.Networks = append(n.NodeResources.Networks, &structs.NetworkResource{Mode: "bridge"})
	}
	addresses := []structs.NodeNetworkAddress{{Alias: "default", Address: "192.168.0.100", Family: structs.NodeNetworkAF_IPv4}}
	if g.chance(50) {
		addresses = append(addresses, structs.NodeNetworkAddress{Alias: choose(g, "public", n.Name), Address: "192.168.0.101", Family: structs.NodeNetworkAF_IPv4})
	}
	n.NodeResources.NodeNetworks = []*structs.NodeNetworkResource{{Mode: "host", Device: "eth0", Addresses: addresses}}

	// The models of the devices are in the hash, the instances are not
	n.NodeResources.Devices = nil
	for _, model := range []string{"m1", "m2"} {
		memory, ok := k.models[model]
		if !ok {
			continue
		}
		dev := &structs.NodeDeviceResource{Vendor: "v", Type: "gpu", Name: model, Attributes: map[string]*psstructs.Attribute{
			"memory":        psstructs.NewIntAttribute(memory, psstructs.UnitGiB),
			"unique.serial": psstructs.NewStringAttribute(fmt.Sprint(i % 2)),
		}}
		for d := range g.IntN(4) {
			dev.Instances = append(dev.Instances, &structs.NodeDevice{ID: fmt.Sprintf("%s-%d-%d", model, i, d), Healthy: g.chance(70)})
		}
		n.NodeResources.Devices = append(n.NodeResources.Devices, dev)
	}
	must.NoError(t, n.ComputeClass())
	return n
}

var measuredAttributes = []string{"memory.totalbytes", "cpu.totalcompute", "cpu.frequency", "cpu.frequency.power", "cpu.frequency.efficiency"}

func (g *classGen) constraints(percent int) []*structs.Constraint {
	if !g.chance(percent) {
		return nil
	}
	if g.chance(40) {
		measured, number := "${attr."+choose(g, measuredAttributes...)+"}", fmt.Sprint(1000+g.IntN(4))
		return []*structs.Constraint{choose(g,
			&structs.Constraint{LTarget: measured, RTarget: number, Operand: choose(g, "=", "!=", ">=", "<")},
			&structs.Constraint{LTarget: number, RTarget: measured, Operand: choose(g, "=", "!=", ">=", "<")},
			&structs.Constraint{LTarget: "${attr.cpu.frequency}", RTarget: measured, Operand: "="},
			&structs.Constraint{LTarget: "${meta." + structs.NodeMetaInstance + "}", RTarget: fmt.Sprint("n", g.IntN(14)), Operand: choose(g, "=", "!=")},
			&structs.Constraint{LTarget: "${meta." + structs.NodeMetaInstance + "}", Operand: choose(g, structs.ConstraintAttributeIsSet, structs.ConstraintAttributeIsNotSet)},
			&structs.Constraint{LTarget: "r1", RTarget: "${meta." + structs.NodeMetaRequest + "}", Operand: choose(g, "=", "!=")},
			&structs.Constraint{LTarget: "${meta." + structs.NodeMetaCreatedAt + "}", RTarget: "2026-12-07T00:00:00Z", Operand: choose(g, "<", ">=")},
			&structs.Constraint{LTarget: "${meta." + structs.NodeMetaCertExpires + "}", RTarget: "2027-02-0.*", Operand: structs.ConstraintRegex})}
	}
	name, address := fmt.Sprint("n", g.IntN(14)), fmt.Sprint("10.0.0.", g.IntN(4))
	all := []*structs.Constraint{
		{LTarget: "${node.class}", RTarget: "a", Operand: "="},
		{LTarget: "${attr.zone}", RTarget: "1", Operand: "="},
		{LTarget: "${attr.zone}", RTarget: "${meta.rack}", Operand: "="},
		{LTarget: "2", RTarget: "${meta.rack}", Operand: "!="},
		{LTarget: "${meta.none}", Operand: structs.ConstraintAttributeIsNotSet},
		{LTarget: "${node.unique.name}", RTarget: name, Operand: "!="},
		{LTarget: "${node.unique.id}", RTarget: "[0-7].*", Operand: structs.ConstraintRegex},
		{LTarget: "${attr.unique.hostname}", RTarget: name + ",n1,n2,n3,n4", Operand: structs.ConstraintSetContainsAny},
		{LTarget: name, RTarget: "${attr.unique.hostname}", Operand: "!="},
		{LTarget: "${meta.unique.slot}", RTarget: "1", Operand: ">="},
		{LTarget: "${attr." + structs.NodeAttrAdvertiseAddress + "}", RTarget: address, Operand: "!="},
		{LTarget: address, RTarget: "${attr." + structs.NodeAttrAdvertiseAddress + "}", Operand: "!="},
		{LTarget: "${attr." + structs.NodeAttrAllocMigrateAddress + "}", RTarget: "10.0.1.1", Operand: "="},
		{LTarget: "x-${attr.unique.hostname}", RTarget: "x-" + name, Operand: "!="},
	}
	return []*structs.Constraint{all[g.IntN(len(all))]}
}

func (g *classGen) job() *structs.Job {
	job := mock.Job()
	job.ID, job.Meta, job.Constraints = "job", nil, g.constraints(25)
	first := job.TaskGroups[0]
	job.TaskGroups = nil
	for i := range 3 {
		tg := first.Copy()
		tg.Name, tg.Meta, tg.Networks = fmt.Sprint("g", i), map[string]string{"app": fmt.Sprint("g", i)}, nil
		tg.Constraints, tg.Tasks[0].Constraints = g.constraints(40), g.constraints(25)
		tg.Tasks[0].Services, tg.Tasks[0].Driver = nil, "exec"
		tg.Tasks[0].Resources.Networks = nil
		tg.Volumes = map[string]*structs.VolumeRequest{}
		if g.chance(50) {
			port := structs.Port{Label: "p", HostNetwork: choose(g, "default", "public", "${attr.unique.hostname}")}
			tg.Networks = []*structs.NetworkResource{{Mode: choose(g, "host", "bridge", "bridge", "none"), DynamicPorts: []structs.Port{port}}}
		}
		if g.chance(30) {
			tg.Volumes["h"] = &structs.VolumeRequest{Name: "h", Type: structs.VolumeTypeHost, Source: "data", ReadOnly: g.chance(50)}
		}
		if g.chance(30) {
			tg.Volumes["c"] = &structs.VolumeRequest{Name: "c", Type: structs.VolumeTypeCSI, Source: choose(g, "vol0", "vol1"),
				AccessMode: structs.CSIVolumeAccessModeMultiNodeMultiWriter, AttachmentMode: structs.CSIVolumeAttachmentModeFilesystem}
		}
		for range choose(g, 0, 0, 1, 2) {
			ask := &structs.RequestedDevice{Name: choose(g, "gpu", "v/gpu/m1"), Count: uint64(1 + g.IntN(2)), MixedModels: g.chance(30)}
			if g.chance(50) {
				ask.Constraints = []*structs.Constraint{choose(g,
					&structs.Constraint{LTarget: "${device.attr.memory}", Operand: ">=", RTarget: "10 GiB"},
					&structs.Constraint{LTarget: "${device.attr.unique.serial}", Operand: "=", RTarget: "1"},
					&structs.Constraint{LTarget: "${device.model}", Operand: "=", RTarget: "m2"},
					&structs.Constraint{LTarget: "${device.ids}", Operand: structs.ConstraintSetContainsAny, RTarget: "m1-1-0,m1-2-0,m2-3-0,m2-4-1"})}
			}
			tg.Tasks[0].Resources.Devices = append(tg.Tasks[0].Resources.Devices, ask)
		}
		job.TaskGroups = append(job.TaskGroups, tg)
	}
	return job
}
