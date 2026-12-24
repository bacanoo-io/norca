// Copyright (c) HashiCorp, Inc.
// Modifications Copyright (c) 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package scheduler

import (
	"cmp"
	"maps"
	"math"
	"net/netip"
	"slices"
	"sort"

	"github.com/bacanoo-io/norca/norca/lib/cpuset"
	"github.com/bacanoo-io/norca/norca/norca/structs"
)

// maxParallelPenalty is a score penalty applied to allocations to mitigate against
// too many allocations of the same job being preempted. This penalty is applied after the
// number of allocations being preempted exceeds max_parallel value in the job's migrate block
const maxParallelPenalty = 50.0

// maxNeighbourTries is how often a preemption on one node looks for other
// victims because the ones it found are needed as neighbours.
const maxNeighbourTries = 16

type groupedAllocs struct {
	priority int
	allocs   []*structs.Allocation
}

type allocInfo struct {
	maxParallel int
	resources   *structs.ComparableResources
}

// Preemptor is used to track existing allocations
// and find suitable allocations to preempt
type Preemptor struct {

	// allocDetails is a map computed when SetCandidates is called
	// it stores some precomputed details about the allocation needed
	// when scoring it for preemption
	allocDetails map[string]*allocInfo

	// jobPriority is the priority of the job being preempted
	jobPriority int

	// jobID is the ID of the job being preempted
	jobID *structs.NamespacedID

	// nodeRemainingResources are the resources of the node without those it
	// reserves for itself
	nodeRemainingResources *structs.ComparableResources

	// currentAllocs is the candidate set used to find preemptible allocations,
	// the newest first: where nothing else decides, the first one is stopped.
	currentAllocs []*structs.Allocation

	// staying are the allocations of the node that are no candidates: whatever is
	// preempted, their resources stay in use.
	staying []*structs.Allocation

	// neighbours returns the victims of which one has to stay, because a
	// placement needs it beside itself. nil when nothing is needed.
	neighbours func(victims []*structs.Allocation) []*structs.Allocation

	// kept are the IDs of the allocations that stay as such a neighbour, and
	// chosen the victims of search. tries limits how often it looks for others.
	// steps counts how often it found victims.
	kept   map[string]struct{}
	chosen []*structs.Allocation
	tries  int
	steps  int

	// protected is whether an allocation stays only because it may not be preempted
	// (structs.TaskGroup.Preemptible), and ignoreProtection lets such ones go: to find
	// out what is wrong, not to preempt them.
	protected, ignoreProtection bool

	// ctx is the context from the scheduler stack
	ctx Context
}

func NewPreemptor(jobPriority int, ctx Context, jobID *structs.NamespacedID) *Preemptor {
	return &Preemptor{
		jobPriority:  jobPriority,
		jobID:        jobID,
		allocDetails: make(map[string]*allocInfo),
		ctx:          ctx,
		kept:         make(map[string]struct{}),
		tries:        maxNeighbourTries,
	}
}

// choose returns the victims that find finds among the candidates, nil when there are none.
// When only those that may not be preempted would make the room, it counts the node as held
// by them: that is what an operator has to know, and no more room is made.
func (p *Preemptor) choose(candidates []*structs.Allocation, find func() []*structs.Allocation) []*structs.Allocation {
	if victims := p.search(candidates, find); len(victims) > 0 {
		return victims
	}
	if !p.protected {
		return nil
	}
	without := *p
	without.kept = maps.Clone(p.kept)
	p.ignoreProtection, p.tries = true, maxNeighbourTries
	if len(p.search(candidates, find)) > 0 {
		p.ctx.Metrics().NodesHeld++
	}
	*p = without
	return nil
}

// search returns the victims that find finds among the candidates. When they
// have the last neighbour a placement needs, it looks again with one of them
// kept, those of the highest priority first and then the oldest. It returns nil
// when there are no victims without it.
func (p *Preemptor) search(candidates []*structs.Allocation, find func() []*structs.Allocation) []*structs.Allocation {
	p.SetCandidates(candidates)
	victims := find()
	if len(victims) == 0 {
		return nil
	}
	all := slices.Concat(p.chosen, victims)
	var needed []*structs.Allocation
	if p.neighbours != nil {
		needed = p.neighbours(all)
	}
	if len(needed) == 0 {
		p.chosen = all
		p.steps++
		return victims
	}

	// One that an earlier step chose goes in any case
	needed = slices.DeleteFunc(slices.Clone(needed), func(alloc *structs.Allocation) bool {
		return slices.ContainsFunc(p.chosen, func(gone *structs.Allocation) bool { return gone.ID == alloc.ID })
	})
	slices.SortFunc(needed, staysBefore)
	for _, alloc := range needed {
		if p.tries == 0 {
			break
		}
		p.tries--
		p.kept[alloc.ID] = struct{}{}
		if victims := p.search(candidates, find); len(victims) > 0 {
			return victims
		}
		delete(p.kept, alloc.ID)
	}
	return nil
}

// SetNode sets the node
func (p *Preemptor) SetNode(node *structs.Node) {
	nodeRemainingResources := node.ComparableResources()

	// Subtract the reserved resources of the node
	if c := node.ComparableReservedResources(); c != nil {
		nodeRemainingResources.Subtract(c)
	}
	p.nodeRemainingResources = nodeRemainingResources
}

// SetCandidates initializes the candidate set from which preemptions are chosen.
// allocs are all the allocations of the node, those that cannot be preempted too.
func (p *Preemptor) SetCandidates(allocs []*structs.Allocation) {
	// Reset candidate set
	p.currentAllocs = []*structs.Allocation{}
	p.staying, p.protected = nil, false
	for _, alloc := range allocs {
		// Ignore any allocations of the job being placed
		// This filters out any previous allocs of the job, and any new allocs in the plan
		_, kept := p.kept[alloc.ID]
		if kept || alloc.JobID == p.jobID.ID && alloc.Namespace == p.jobID.Namespace {
			p.staying = append(p.staying, alloc)
			continue
		}
		if !p.ignoreProtection && !alloc.IsPreemptible() {
			p.staying, p.protected = append(p.staying, alloc), true
			continue
		}

		maxParallel := 0
		tg := alloc.Job.LookupTaskGroup(alloc.TaskGroup)
		if tg != nil && tg.Migrate != nil {
			maxParallel = tg.Migrate.MaxParallel
		}
		resources := alloc.ComparableResources()
		p.allocDetails[alloc.ID] = &allocInfo{maxParallel: maxParallel, resources: resources}
		p.currentAllocs = append(p.currentAllocs, alloc)
	}

	// The proposed allocations come in map order
	slices.SortFunc(p.currentAllocs, func(a, b *structs.Allocation) int {
		return cmp.Or(cmp.Compare(b.CreateIndex, a.CreateIndex), cmp.Compare(b.ID, a.ID))
	})
}

// jobGroup is a task group of a job.
type jobGroup struct {
	job   structs.NamespacedID
	group string
}

func groupOf(alloc *structs.Allocation) jobGroup {
	return jobGroup{job: structs.NewNamespacedID(alloc.JobID, alloc.Namespace), group: alloc.TaskGroup}
}

// preemptionCount counts the allocations of each task group that are preempted: those
// of the plan, and those that are chosen on this node. This is used as a scoring factor
// to minimize too many allocs of the same job being preempted at once.
type preemptionCount struct {
	plan   *structs.Plan
	chosen map[jobGroup]int
}

// countPreemptions returns the count of the plan and of the earlier steps on this
// node. A step adds those that it chooses.
func (p *Preemptor) countPreemptions() *preemptionCount {
	count := &preemptionCount{plan: p.ctx.Plan(), chosen: make(map[jobGroup]int)}
	for _, alloc := range p.chosen {
		count.add(alloc)
	}
	return count
}

func (c *preemptionCount) add(alloc *structs.Allocation) { c.chosen[groupOf(alloc)]++ }

// of returns how many allocations of the task group of alloc are preempted.
func (c *preemptionCount) of(alloc *structs.Allocation) int {
	group := groupOf(alloc)
	return c.plan.NumPreempted(group.job, group.group) + c.chosen[group]
}

// PreemptForTaskGroup computes a list of allocations to preempt to accommodate
// the resources asked for. Only allocs with a job priority < 10 of jobPriority are considered
// This method is meant only for finding preemptible allocations based on CPU/Memory/Disk
func (p *Preemptor) PreemptForTaskGroup(resourceAsk *structs.AllocatedResources) []*structs.Allocation {
	resourcesNeeded := resourceAsk.Comparable()

	// Subtract current allocations
	remainingResources := p.nodeRemainingResources.Copy()
	for _, alloc := range p.staying {
		remainingResources.Subtract(alloc.ComparableResources())
	}
	for _, alloc := range p.currentAllocs {
		allocResources := p.allocDetails[alloc.ID].resources
		remainingResources.Subtract(allocResources)
	}

	// Group candidates by priority, filter out ineligible allocs
	allocsByPriority := filterAndGroupPreemptibleAllocs(p.jobPriority, p.currentAllocs)

	var bestAllocs []*structs.Allocation
	allRequirementsMet := false

	// Initialize variable to track resources as they become available from preemption
	availableResources := remainingResources.Copy()

	resourcesAsked := resourceAsk.Comparable()
	preemptions := p.countPreemptions()
	// Iterate over allocations grouped by priority to find preemptible allocations
	for _, allocGrp := range allocsByPriority {
		for len(allocGrp.allocs) > 0 && !allRequirementsMet {
			closestAllocIndex := -1
			bestDistance := math.MaxFloat64
			// Find the alloc with the closest distance
			for index, alloc := range allocGrp.allocs {
				allocDetails := p.allocDetails[alloc.ID]
				distance := scoreForTaskGroup(resourcesNeeded, allocDetails.resources, allocDetails.maxParallel, preemptions.of(alloc))
				if distance < bestDistance {
					bestDistance = distance
					closestAllocIndex = index
				}
			}
			closestAlloc := allocGrp.allocs[closestAllocIndex]
			closestResources := p.allocDetails[closestAlloc.ID].resources
			availableResources.Add(closestResources)

			// This step needs the original resources asked for as the second arg, can't use the running total
			allRequirementsMet, _ = availableResources.Superset(resourcesAsked)

			bestAllocs = append(bestAllocs, closestAlloc)
			preemptions.add(closestAlloc)

			allocGrp.allocs = slices.Delete(allocGrp.allocs, closestAllocIndex, closestAllocIndex+1)

			// This is the remaining total of resources needed
			resourcesNeeded.Subtract(closestResources)
		}
		if allRequirementsMet {
			break
		}
	}

	// Early return if all allocs examined and requirements were not met
	if !allRequirementsMet {
		return nil
	}

	spare := newSpareResources(availableResources, resourcesAsked)
	return withoutUnneeded(bestAllocs, func(alloc *structs.Allocation) bool {
		return spare.take(p.allocDetails[alloc.ID].resources)
	})
}

// spareResources are the CPU, memory and disk that are left on a node.
type spareResources struct {
	cpu, memory, disk int64
}

func newSpareResources(available, used *structs.ComparableResources) *spareResources {
	return &spareResources{
		cpu:    available.Flattened.Cpu.CpuShares - used.Flattened.Cpu.CpuShares,
		memory: available.Flattened.Memory.MemoryMB - used.Flattened.Memory.MemoryMB,
		disk:   available.Shared.DiskMB - used.Shared.DiskMB,
	}
}

// has returns whether the resources fit into what is left.
func (s *spareResources) has(r *structs.ComparableResources) bool {
	return r.Flattened.Cpu.CpuShares <= s.cpu && r.Flattened.Memory.MemoryMB <= s.memory && r.Shared.DiskMB <= s.disk
}

// take takes the resources if they fit, and returns whether they do.
func (s *spareResources) take(r *structs.ComparableResources) bool {
	if !s.has(r) {
		return false
	}
	s.cpu -= r.Flattened.Cpu.CpuShares
	s.memory -= r.Flattened.Memory.MemoryMB
	s.disk -= r.Shared.DiskMB
	return true
}

// withoutUnneeded returns the victims without those that can stay. canStay returns
// whether the others give enough without the allocation, and then counts it as one
// that stays. The allocations are asked in the order of staysBefore, so what is left
// is a set of which none can stay.
func withoutUnneeded(victims []*structs.Allocation, canStay func(*structs.Allocation) bool) []*structs.Allocation {
	needed := slices.Clone(victims)
	for _, alloc := range slices.SortedFunc(slices.Values(victims), staysBefore) {
		if canStay(alloc) {
			needed = slices.DeleteFunc(needed, func(a *structs.Allocation) bool { return a.ID == alloc.ID })
		}
	}
	return needed
}

// stoppingPriority is the priority of the allocations that the servers have stopped
// and whose client has not reported the end yet. They give their room back in any
// case, so they go before all that keeps running.
const stoppingPriority = math.MinInt

// victimPriority returns the priority by which an allocation is chosen to go.
func victimPriority(alloc *structs.Allocation) int {
	if alloc.ServerTerminalStatus() {
		return stoppingPriority
	}
	return alloc.Job.Priority
}

// staysBefore is the order in which victims are kept when not all of them have to
// go: those of the highest priority first and then the oldest.
func staysBefore(a, b *structs.Allocation) int {
	return cmp.Or(cmp.Compare(victimPriority(b), victimPriority(a)),
		cmp.Compare(a.CreateIndex, b.CreateIndex), cmp.Compare(a.ID, b.ID))
}

// addressPort is a port on an address of the node. A task or a group can have it.
type addressPort struct {
	address string
	port    int
}

// portHolders returns the allocations that have each port and may go for the job. A
// port that also one has which stays is left out. Static and dynamic ports are the same
// here: another one can have got as a dynamic port what is asked for as a static one.
func (p *Preemptor) portHolders() map[addressPort][]*structs.Allocation {
	holders := make(map[addressPort][]*structs.Allocation)
	forPorts := func(allocs []*structs.Allocation, do func(addressPort, *structs.Allocation)) {
		for _, alloc := range allocs {
			if alloc.AllocatedResources != nil {
				for _, port := range alloc.AllocatedResources.Shared.Ports {
					do(addressPort{address: port.HostIP, port: port.Value}, alloc)
				}
			}
			for _, network := range indexedNetworks(alloc) {
				for _, ports := range [][]structs.Port{network.ReservedPorts, network.DynamicPorts} {
					for _, port := range ports {
						do(addressPort{address: network.IP, port: port.Value}, alloc)
					}
				}
			}
		}
	}
	forPorts(p.currentAllocs, func(key addressPort, alloc *structs.Allocation) {
		if p.mayGo(alloc) {
			holders[key] = append(holders[key], alloc)
		}
	})
	stays := func(key addressPort, _ *structs.Allocation) { delete(holders, key) }
	forPorts(p.staying, stays)
	forPorts(slices.DeleteFunc(slices.Clone(p.currentAllocs), p.mayGo), stays)
	return holders
}

// mayGo returns whether the priority of a candidate is low enough to preempt it.
func (p *Preemptor) mayGo(alloc *structs.Allocation) bool {
	return alloc.Job != nil && p.jobPriority-alloc.Job.Priority >= 10
}

// indexedNetworks returns the networks of an allocation that the network index of its
// node counts, beside the ports of the group: the first one of each task, and those of
// the group when it has no list of ports.
func indexedNetworks(alloc *structs.Allocation) []*structs.NetworkResource {
	var networks []*structs.NetworkResource
	if alloc.AllocatedResources == nil {
		for _, task := range alloc.TaskResources {
			if len(task.Networks) > 0 {
				networks = append(networks, task.Networks[0])
			}
		}
		return networks
	}
	if len(alloc.AllocatedResources.Shared.Ports) == 0 {
		networks = append(networks, alloc.AllocatedResources.Shared.Networks...)
	}
	for _, task := range alloc.AllocatedResources.Tasks {
		if len(task.Networks) > 0 {
			networks = append(networks, task.Networks[0])
		}
	}
	return networks
}

// bandwidthOn returns the bandwidth that the allocation has on a device of the node.
func bandwidthOn(alloc *structs.Allocation, device string) int {
	mbits := 0
	for _, network := range indexedNetworks(alloc) {
		if network.Device == device {
			mbits += max(network.MBits, 0)
		}
	}
	return mbits
}

// portWays are the ways to get one static port: for each address on which it can be
// free, the allocations that have it there. No allocation has it where it is free.
type portWays [][]*structs.Allocation

// waysToGet returns the ways to get the port on one of the addresses. It is empty when
// the node reserves the port, or when what has it does not go, on each of them.
func waysToGet(port int, addresses []string, netIdx *structs.NetworkIndex, holders map[addressPort][]*structs.Allocation) portWays {
	var ways portWays
	if port < 0 || port >= structs.MaxValidPort {
		return nil
	}
	for _, address := range addresses {
		if used := netIdx.UsedPorts[address]; used == nil || !used.Check(uint(port)) {
			return portWays{nil}
		}
		if has := holders[addressPort{address: address, port: port}]; len(has) > 0 {
			ways = append(ways, has)
		}
	}
	return ways
}

// freeWith returns whether the port is free on one of the addresses without the
// victims.
func (w portWays) freeWith(victims map[string]struct{}) bool {
	return slices.ContainsFunc(w, func(holders []*structs.Allocation) bool {
		return !slices.ContainsFunc(holders, func(alloc *structs.Allocation) bool {
			_, goes := victims[alloc.ID]
			return !goes
		})
	})
}

// holdersOf returns the allocations that have to go for the ports, each one once: for
// each port those on the address where the highest priority among them is the lowest.
func holdersOf(ports []portWays) []*structs.Allocation {
	var victims []*structs.Allocation
	goes := make(map[string]struct{})
	for _, ways := range ports {
		if ways.freeWith(goes) {
			continue
		}
		cheapest := slices.MinFunc(ways, func(a, b []*structs.Allocation) int {
			highest := func(holders []*structs.Allocation) int {
				priority := stoppingPriority
				for _, alloc := range holders {
					priority = max(priority, victimPriority(alloc))
				}
				return priority
			}
			return cmp.Compare(highest(a), highest(b))
		})
		for _, alloc := range cheapest {
			if _, ok := goes[alloc.ID]; !ok {
				goes[alloc.ID] = struct{}{}
				victims = append(victims, alloc)
			}
		}
	}
	return victims
}

// allFreeWith returns whether each of the ports is free without the victims.
func allFreeWith(ports []portWays, victims map[string]struct{}) bool {
	return !slices.ContainsFunc(ports, func(ways portWays) bool { return !ways.freeWith(victims) })
}

func idsOf(allocs []*structs.Allocation) map[string]struct{} {
	ids := make(map[string]struct{}, len(allocs))
	for _, alloc := range allocs {
		ids[alloc.ID] = struct{}{}
	}
	return ids
}

// PreemptForPorts finds allocations to preempt for the static ports of the network of
// a group. The ask has the names of the host networks, without variables.
func (p *Preemptor) PreemptForPorts(ask *structs.NetworkResource, netIdx *structs.NetworkIndex) []*structs.Allocation {
	holders := p.portHolders()
	ports := make([]portWays, 0, len(ask.ReservedPorts))
	for _, port := range ask.ReservedPorts {
		var addresses []string
		for _, address := range netIdx.HostNetworks[port.HostNetwork] {
			addresses = append(addresses, address.Address)
		}
		ways := waysToGet(port.Value, addresses, netIdx, holders)
		if len(ways) == 0 {
			return nil
		}
		ports = append(ports, ways)
	}

	victims := holdersOf(ports)
	goes := idsOf(victims)
	return withoutUnneeded(victims, func(alloc *structs.Allocation) bool {
		delete(goes, alloc.ID)
		if allFreeWith(ports, goes) {
			return true
		}
		goes[alloc.ID] = struct{}{}
		return false
	})
}

// PreemptForNetwork finds allocations to preempt for the network of a task: the
// holders of its static ports, and then what gives enough bandwidth. A task gets all
// from one address of the node, so nothing is preempted on another one for it.
func (p *Preemptor) PreemptForNetwork(ask *structs.NetworkResource, netIdx *structs.NetworkIndex) []*structs.Allocation {
	holders := p.portHolders()
	for _, network := range netIdx.TaskNetworks {
		if netIdx.AvailBandwidth[network.Device] < ask.MBits {
			continue
		}
		prefix, err := netip.ParsePrefix(network.CIDR)
		if err != nil {
			continue
		}
		for address := prefix.Masked().Addr(); address.IsValid() && prefix.Contains(address); address = address.Next() {
			if victims := p.preemptOnAddress(ask, address.String(), network.Device, netIdx, holders); len(victims) > 0 {
				return victims
			}
			if len(ask.ReservedPorts) == 0 {
				break // the other addresses of the device have the same bandwidth
			}
		}
	}
	return nil
}

// preemptOnAddress is PreemptForNetwork for one address of the node.
func (p *Preemptor) preemptOnAddress(ask *structs.NetworkResource, address, device string, netIdx *structs.NetworkIndex,
	holders map[addressPort][]*structs.Allocation) []*structs.Allocation {
	ports := make([]portWays, 0, len(ask.ReservedPorts))
	for _, port := range ask.ReservedPorts {
		ways := waysToGet(port.Value, []string{address}, netIdx, holders)
		if len(ways) == 0 {
			return nil
		}
		ports = append(ports, ways)
	}
	victims := holdersOf(ports)
	mbits := func(alloc *structs.Allocation) int { return bandwidthOn(alloc, device) }
	spare := netIdx.AvailBandwidth[device] - netIdx.UsedBandwidth[device] - ask.MBits
	victims, spare = p.addClosest(victims, ask.MBits, spare, mbits)
	if spare < 0 {
		return nil
	}

	goes := idsOf(victims)
	return withoutUnneeded(victims, func(alloc *structs.Allocation) bool {
		delete(goes, alloc.ID)
		if mbits(alloc) <= spare && allFreeWith(ports, goes) {
			spare -= mbits(alloc)
			return true
		}
		goes[alloc.ID] = struct{}{}
		return false
	})
}

// addClosest adds candidates to the victims until they give enough of one resource. spare
// is what is left of it before the victims go, below zero when it is not enough, asked is
// what the job asks for, and gives what an allocation has of it. Of one priority the
// one goes first that has the closest to what is asked for. It returns what is left
// then: below zero when all that may go is not enough.
func (p *Preemptor) addClosest(victims []*structs.Allocation, asked, spare int,
	gives func(*structs.Allocation) int) ([]*structs.Allocation, int) {
	goes := idsOf(victims)
	preemptions := p.countPreemptions()
	for _, alloc := range victims {
		spare += gives(alloc)
		preemptions.add(alloc)
	}
	if spare >= 0 {
		return victims, spare
	}
	for _, group := range filterAndGroupPreemptibleAllocs(p.jobPriority, p.currentAllocs) {
		candidates := slices.DeleteFunc(group.allocs, func(alloc *structs.Allocation) bool {
			_, chosen := goes[alloc.ID]
			return chosen || gives(alloc) == 0
		})
		for spare < 0 && len(candidates) > 0 {
			closest, bestDistance := 0, math.MaxFloat64
			for i, alloc := range candidates {
				distance := scoreForCount(gives(alloc), asked,
					p.allocDetails[alloc.ID].maxParallel, preemptions.of(alloc))
				if distance < bestDistance {
					closest, bestDistance = i, distance
				}
			}
			alloc := candidates[closest]
			spare += gives(alloc)
			victims = append(victims, alloc)
			preemptions.add(alloc)
			candidates = slices.Delete(candidates, closest, closest+1)
		}
	}
	return victims, spare
}

// PreemptForCores finds allocations to preempt for reserved cores of a task. free is how
// many of the cores are free, and cores are all that the node can reserve.
func (p *Preemptor) PreemptForCores(asked, free int, cores cpuset.CPUSet) []*structs.Allocation {
	has := make(map[string]int)
	for _, alloc := range p.currentAllocs {
		reserved := p.allocDetails[alloc.ID].resources.Flattened.Cpu.ReservedCores
		if len(reserved) > 0 {
			has[alloc.ID] = cores.Size() - cores.Difference(cpuset.New(reserved...)).Size()
		}
	}
	gives := func(alloc *structs.Allocation) int { return has[alloc.ID] }
	victims, spare := p.addClosest(nil, asked, free-asked, gives)
	if spare < 0 {
		return nil
	}
	return withoutUnneeded(victims, func(alloc *structs.Allocation) bool {
		if gives(alloc) > spare {
			return false
		}
		spare -= gives(alloc)
		return true
	})
}

// deviceGroupAllocs represents a group of allocs that share a device
type deviceGroupAllocs struct {
	allocs []*structs.Allocation

	// deviceInstances tracks the number of instances used per alloc that the
	// request can use
	deviceInstances map[string]int

	// missing is how many instances the allocs have to give, beside the free ones
	missing int
}

func newAllocDeviceGroup() *deviceGroupAllocs {
	return &deviceGroupAllocs{
		deviceInstances: make(map[string]int),
	}
}

// PreemptForDevice tries to find allocations to preempt to meet devices needed
// This is called once per device request when assigning devices to the task
func (p *Preemptor) PreemptForDevice(ask *structs.RequestedDevice, devAlloc *deviceAllocator) []*structs.Allocation {

	// Group allocations by device, tracking the number of
	// instances used in each device by alloc id
	deviceToAllocs := make(map[structs.DeviceIdTuple]*deviceGroupAllocs)
	for _, alloc := range p.currentAllocs {
		for _, tr := range alloc.AllocatedResources.Tasks {
			// Ignore allocs that don't use devices
			if len(tr.Devices) == 0 {
				continue
			}

			// Go through each assigned device group
			for _, device := range tr.Devices {
				// Look up the device instance from the device allocator
				deviceIdTuple := *device.ID()
				devInst := devAlloc.Devices[deviceIdTuple]

				// devInst can be nil if the device is no longer healthy
				if devInst == nil {
					continue
				}

				// Ignore if the device doesn't match the ask
				if !nodeDeviceMatches(p.ctx, devInst.Device, ask) {
					continue
				}

				// Only the instances that the request can use help it
				usable := 0
				for _, id := range device.DeviceIDs {
					if devAlloc.usable(devInst, id, ask) {
						usable++
					}
				}
				if usable == 0 {
					continue
				}

				// Store both the alloc and the number of instances used
				// in our tracking map
				allocDeviceGrp := deviceToAllocs[deviceIdTuple]
				if allocDeviceGrp == nil {
					allocDeviceGrp = newAllocDeviceGroup()
					deviceToAllocs[deviceIdTuple] = allocDeviceGrp
				}
				// Another task may use the same model
				if _, seen := allocDeviceGrp.deviceInstances[alloc.ID]; !seen {
					allocDeviceGrp.allocs = append(allocDeviceGrp.allocs, alloc)
				}
				allocDeviceGrp.deviceInstances[alloc.ID] += usable
			}
		}
	}

	neededCount := ask.Count

	var preemptionOptions []*deviceGroupAllocs
	// Examine matching allocs by device
OUTER:
	for _, deviceIDTuple := range sortedDeviceIDs(deviceToAllocs) {
		allocsGrp := deviceToAllocs[deviceIDTuple]
		free := devAlloc.usableFree(devAlloc.Devices[deviceIDTuple], ask)

		// First group and sort allocations using this device by priority
		allocsByPriority := filterAndGroupPreemptibleAllocs(p.jobPriority, allocsGrp.allocs)

		// Reset preempted count for this device
		preemptedCount := 0

		// Initialize slice of preempted allocations
		var preemptedAllocs []*structs.Allocation

		for _, grpAllocs := range allocsByPriority {
			for _, alloc := range grpAllocs.allocs {
				// Add to preemption list because this device matches
				preemptedCount += allocsGrp.deviceInstances[alloc.ID]
				preemptedAllocs = append(preemptedAllocs, alloc)

				// Check if we met needed count
				if preemptedCount+free >= int(neededCount) {
					preemptionOptions = append(preemptionOptions, &deviceGroupAllocs{
						allocs:          preemptedAllocs,
						deviceInstances: allocsGrp.deviceInstances,
						missing:         int(neededCount) - free,
					})
					continue OUTER
				}
			}
		}
	}

	// A request with mixed_models may be served by the free and preempted
	// instances of several models. They count for the victims of one model too
	if ask.MixedModels {
		if option := p.mixedModelsOption(ask, devAlloc, deviceToAllocs); option != nil {
			for _, single := range preemptionOptions {
				single.deviceInstances, single.missing = option.deviceInstances, option.missing
			}
			preemptionOptions = append(preemptionOptions, option)
		}
	}

	// Find the combination of allocs with lowest net priority
	if len(preemptionOptions) > 0 {
		return selectBestAllocs(preemptionOptions)
	}

	return nil
}

// mixedModelsOption is the preemption option of a request with
// mixed_models over all the models that match it: the allocations using
// them, by priority, until their instances and the free instances of the
// models are enough. It is nil if they are not.
func (p *Preemptor) mixedModelsOption(ask *structs.RequestedDevice, devAlloc *deviceAllocator, deviceToAllocs map[structs.DeviceIdTuple]*deviceGroupAllocs) *deviceGroupAllocs {
	free := 0
	for _, devInst := range devAlloc.Devices {
		if nodeDeviceMatches(p.ctx, devInst.Device, ask) {
			free += devAlloc.usableFree(devInst, ask)
		}
	}

	// the instances each allocation uses of all the matching models
	instances := make(map[string]int)
	for _, grp := range deviceToAllocs {
		for id, n := range grp.deviceInstances {
			instances[id] += n
		}
	}
	var allocs []*structs.Allocation
	for _, alloc := range p.currentAllocs {
		if instances[alloc.ID] > 0 {
			allocs = append(allocs, alloc)
		}
	}

	preempted := 0
	var chosen []*structs.Allocation
	for _, grpAllocs := range filterAndGroupPreemptibleAllocs(p.jobPriority, allocs) {
		for _, alloc := range grpAllocs.allocs {
			preempted += instances[alloc.ID]
			chosen = append(chosen, alloc)
			if preempted+free >= int(ask.Count) {
				return &deviceGroupAllocs{allocs: chosen, deviceInstances: instances, missing: int(ask.Count) - free}
			}
		}
	}
	return nil
}

// selectBestAllocs finds the best allocations based on minimal net priority amongst
// all options. The net priority is the sum of unique priorities in each option
func selectBestAllocs(preemptionOptions []*deviceGroupAllocs) []*structs.Allocation {
	bestPriority := math.MaxInt32
	var bestAllocs []*structs.Allocation

	// We iterate over allocations in priority order, so its possible
	// that we have more allocations than needed to meet the needed count.
	// e.g we need 4 instances, and we get 3 from a priority 10 alloc, and 4 from
	// a priority 20 alloc. We should filter out the priority 10 alloc in that case.
	// This loop does a filter and chooses the set with the smallest net priority
	for _, allocGrp := range preemptionOptions {
		spare := -allocGrp.missing
		for _, alloc := range allocGrp.allocs {
			spare += allocGrp.deviceInstances[alloc.ID]
		}
		filteredAllocs := withoutUnneeded(allocGrp.allocs, func(alloc *structs.Allocation) bool {
			if instances := allocGrp.deviceInstances[alloc.ID]; instances <= spare {
				spare -= instances
				return true
			}
			return false
		})

		// Find unique priorities and add them to calculate net priority. What the
		// servers have stopped costs nothing.
		priorities := map[int]struct{}{}
		netPriority := 0
		for _, alloc := range filteredAllocs {
			if _, ok := priorities[alloc.Job.Priority]; !ok && !alloc.ServerTerminalStatus() {
				priorities[alloc.Job.Priority] = struct{}{}
				netPriority += alloc.Job.Priority
			}
		}
		if netPriority < bestPriority {
			bestPriority = netPriority
			bestAllocs = filteredAllocs
		}
	}
	return bestAllocs
}

// basicResourceDistance computes a distance using a coordinate system. It compares resource fields like CPU/Memory and Disk.
// Values emitted are in the range [0, maxFloat]
func basicResourceDistance(resourceAsk *structs.ComparableResources, resourceUsed *structs.ComparableResources) float64 {
	memoryCoord, cpuCoord, diskMBCoord := 0.0, 0.0, 0.0
	if resourceAsk.Flattened.Memory.MemoryMB > 0 {
		memoryCoord = (float64(resourceAsk.Flattened.Memory.MemoryMB) - float64(resourceUsed.Flattened.Memory.MemoryMB)) / float64(resourceAsk.Flattened.Memory.MemoryMB)
	}
	if resourceAsk.Flattened.Cpu.CpuShares > 0 {
		cpuCoord = (float64(resourceAsk.Flattened.Cpu.CpuShares) - float64(resourceUsed.Flattened.Cpu.CpuShares)) / float64(resourceAsk.Flattened.Cpu.CpuShares)
	}
	if resourceAsk.Shared.DiskMB > 0 {
		diskMBCoord = (float64(resourceAsk.Shared.DiskMB) - float64(resourceUsed.Shared.DiskMB)) / float64(resourceAsk.Shared.DiskMB)
	}
	originDist := math.Sqrt(
		math.Pow(memoryCoord, 2) +
			math.Pow(cpuCoord, 2) +
			math.Pow(diskMBCoord, 2))
	return originDist
}

// scoreForTaskGroup is used to calculate a score (lower is better) based on the distance between
// the needed resource and requirements. A penalty is added when the choice already has some existing
// allocations in the plan that are being preempted.
func scoreForTaskGroup(resourceAsk *structs.ComparableResources, resourceUsed *structs.ComparableResources, maxParallel int, numPreemptedAllocs int) float64 {
	maxParallelScorePenalty := 0.0
	if maxParallel > 0 && numPreemptedAllocs >= maxParallel {
		maxParallelScorePenalty = float64((numPreemptedAllocs+1)-maxParallel) * maxParallelPenalty
	}
	return basicResourceDistance(resourceAsk, resourceUsed) + maxParallelScorePenalty
}

// scoreForCount is similar to scoreForTaskGroup but for one resource that is counted:
// the megabits of a network or the reserved cores.
func scoreForCount(used, needed int, maxParallel int, numPreemptedAllocs int) float64 {
	distance := 0.0
	if needed != 0 {
		distance = math.Abs(float64(needed-used) / float64(needed))
	}
	if maxParallel > 0 && numPreemptedAllocs >= maxParallel {
		distance += float64((numPreemptedAllocs+1)-maxParallel) * maxParallelPenalty
	}
	return distance
}

// filterAndGroupPreemptibleAllocs groups allocations by priority after filtering allocs
// that are not preemptible based on the jobPriority arg. Those that the servers have
// stopped are the first group.
func filterAndGroupPreemptibleAllocs(jobPriority int, current []*structs.Allocation) []*groupedAllocs {
	allocsByPriority := make(map[int][]*structs.Allocation)
	for _, alloc := range current {
		if alloc.Job == nil {
			continue
		}

		// Skip allocs whose priority is within a delta of 10
		// This also skips any allocs of the current job
		// for which we are attempting preemption
		if jobPriority-alloc.Job.Priority < 10 {
			continue
		}
		priority := victimPriority(alloc)
		allocsByPriority[priority] = append(allocsByPriority[priority], alloc)
	}

	var groupedSortedAllocs []*groupedAllocs
	for priority, allocs := range allocsByPriority {
		groupedSortedAllocs = append(groupedSortedAllocs, &groupedAllocs{
			priority: priority,
			allocs:   allocs})
	}

	// Sort by priority
	sort.Slice(groupedSortedAllocs, func(i, j int) bool {
		return groupedSortedAllocs[i].priority < groupedSortedAllocs[j].priority
	})

	return groupedSortedAllocs
}
