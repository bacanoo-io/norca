// Copyright (c) HashiCorp, Inc.
// Modifications Copyright (c) 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package scheduler

import (
	"fmt"
	"math"
	"slices"

	"github.com/bacanoo-io/norca/norca/lib/cpuset"

	"github.com/bacanoo-io/norca/norca/norca/structs"
)

const (
	// binPackingMaxFitScore is the maximum possible bin packing fitness score.
	// This is used to normalize bin packing score to a value between 0 and 1
	binPackingMaxFitScore = 18.0
)

// Rank is used to provide a score and various ranking metadata
// along with a node when iterating. This state can be modified as
// various rank methods are applied.
type RankedNode struct {
	Node       *structs.Node
	FinalScore float64

	// Scores are the preferences: how good the node is by each scorer. The
	// final score is their mean, so a scorer that has anything to say about
	// the task group gives every node a score, also a 0.
	Scores []float64

	// Penalty is the sum of the penalties of the node, each below 0, and 0
	// without any. It is no preference: only some nodes have one.
	Penalty float64

	TaskResources  map[string]*structs.AllocatedTaskResources
	TaskLifecycles map[string]*structs.TaskLifecycleConfig
	AllocResources *structs.AllocatedSharedResources

	// Proposed is used to cache the proposed allocations on the
	// node. This can be shared between iterators that require it.
	Proposed []*structs.Allocation

	// PreemptedAllocs is used by the BinpackIterator to identify allocs
	// that should be preempted in order to make the placement
	PreemptedAllocs []*structs.Allocation
}

func (r *RankedNode) GoString() string {
	return fmt.Sprintf("<Node: %s Score: %0.3f>", r.Node.ID, r.FinalScore)
}

func (r *RankedNode) ProposedAllocs(ctx Context) ([]*structs.Allocation, error) {
	if r.Proposed != nil {
		return r.Proposed, nil
	}

	p, err := ctx.ProposedAllocs(r.Node.ID)
	if err != nil {
		return nil, err
	}
	r.Proposed = p
	return p, nil
}

func (r *RankedNode) SetTaskResources(task *structs.Task,
	resource *structs.AllocatedTaskResources) {
	if r.TaskResources == nil {
		r.TaskResources = make(map[string]*structs.AllocatedTaskResources)
		r.TaskLifecycles = make(map[string]*structs.TaskLifecycleConfig)
	}
	r.TaskResources[task.Name] = resource
	r.TaskLifecycles[task.Name] = task.Lifecycle
}

// RankIterator is used to iteratively yield nodes along
// with ranking metadata. The iterators may manage some state for
// performance optimizations.
type RankIterator interface {
	// Next yields a ranked option or nil if exhausted
	Next() *RankedNode

	// Reset is invoked when an allocation has been placed
	// to reset any stale state.
	Reset()
}

// FeasibleRankIterator is used to consume from a FeasibleIterator
// and return an unranked node with base ranking.
type FeasibleRankIterator struct {
	ctx    Context
	source FeasibleIterator
}

// NewFeasibleRankIterator is used to return a new FeasibleRankIterator
// from a FeasibleIterator source.
func NewFeasibleRankIterator(ctx Context, source FeasibleIterator) *FeasibleRankIterator {
	iter := &FeasibleRankIterator{
		ctx:    ctx,
		source: source,
	}
	return iter
}

func (iter *FeasibleRankIterator) Next() *RankedNode {
	option := iter.source.Next()
	if option == nil {
		return nil
	}
	ranked := &RankedNode{
		Node: option,
	}
	return ranked
}

func (iter *FeasibleRankIterator) Reset() {
	iter.source.Reset()
}

// StaticRankIterator is a RankIterator that returns a static set of results.
// This is largely only useful for testing.
type StaticRankIterator struct {
	ctx    Context
	nodes  []*RankedNode
	offset int
	seen   int
}

// NewStaticRankIterator returns a new static rank iterator over the given nodes
func NewStaticRankIterator(ctx Context, nodes []*RankedNode) *StaticRankIterator {
	iter := &StaticRankIterator{
		ctx:   ctx,
		nodes: nodes,
	}
	return iter
}

func (iter *StaticRankIterator) Next() *RankedNode {
	// Check if exhausted
	n := len(iter.nodes)
	if iter.offset == n || iter.seen == n {
		if iter.seen != n {
			iter.offset = 0
		} else {
			return nil
		}
	}

	// Return the next offset
	offset := iter.offset
	iter.offset += 1
	iter.seen += 1
	return iter.nodes[offset]
}

func (iter *StaticRankIterator) Reset() {
	iter.seen = 0
}

// BinPackIterator is a RankIterator that scores potential options
// based on a bin-packing algorithm.
type BinPackIterator struct {
	ctx                    Context
	source                 RankIterator
	evict                  bool
	priority               int
	jobId                  structs.NamespacedID
	taskGroup              *structs.TaskGroup
	memoryOversubscription bool
	scoreFit               func(*structs.Node, *structs.ComparableResources) float64

	// allocAffinity knows the neighbours that must not be preempted. It is nil
	// without a stack.
	allocAffinity *allocAffinityTracker

	// update is the allocation that is updated in place (SelectOptions.Update).
	update *structs.Allocation
}

// updateInPlace returns the resources of the updated allocation: what the group asks
// for, with the ports, cores and devices that the allocation has. It returns nil when
// that is more than it has, by the rule of the plan applier.
func (iter *BinPackIterator) updateInPlace() *structs.AllocatedResources {
	if iter.update == nil || iter.update.AllocatedResources == nil {
		return nil
	}
	before := iter.update.AllocatedResources
	after := &structs.AllocatedResources{
		Tasks:          make(map[string]*structs.AllocatedTaskResources, len(iter.taskGroup.Tasks)),
		TaskLifecycles: make(map[string]*structs.TaskLifecycleConfig, len(iter.taskGroup.Tasks)),
		Shared: structs.AllocatedSharedResources{
			DiskMB:   int64(iter.taskGroup.EphemeralDisk.SizeMB),
			Networks: before.Shared.Networks,
			Ports:    before.Shared.Ports,
		},
	}
	for _, task := range iter.taskGroup.Tasks {
		has := before.Tasks[task.Name]
		if has == nil {
			return nil
		}
		resources := iter.askOf(task)
		resources.Networks, resources.Devices = has.Networks, has.Devices
		if task.Resources.Cores > 0 {
			resources.Cpu = has.Cpu
		}
		after.Tasks[task.Name] = resources
		after.TaskLifecycles[task.Name] = task.Lifecycle
	}
	updated := &structs.Allocation{ID: iter.update.ID, AllocatedResources: after}
	if !structs.AllocsUseNoMore([]*structs.Allocation{iter.update}, []*structs.Allocation{updated}) {
		return nil
	}
	return after
}

// askOf returns the CPU and the memory that a task asks for.
func (iter *BinPackIterator) askOf(task *structs.Task) *structs.AllocatedTaskResources {
	resources := &structs.AllocatedTaskResources{
		Cpu: structs.AllocatedCpuResources{
			CpuShares: int64(task.Resources.CPU),
		},
		Memory: structs.AllocatedMemoryResources{
			MemoryMB: int64(task.Resources.MemoryMB),
		},
	}
	if iter.memoryOversubscription {
		resources.Memory.MemoryMaxMB = int64(task.Resources.MemoryMaxMB)
	}
	return resources
}

// score adds the score of the node with the resources in use on it.
func (iter *BinPackIterator) score(option *RankedNode, util *structs.ComparableResources) {
	normalizedFit := iter.scoreFit(option.Node, util) / binPackingMaxFitScore
	option.Scores = append(option.Scores, normalizedFit)
	iter.ctx.Metrics().ScoreNode(option.Node, "binpack", normalizedFit)
}

// deviceAllocatorAfterPreemption returns a device allocator of node for a
// task group that preempted allocations to get devices (Norca). It counts the
// devices of the allocations left in proposed and the devices offered to the
// group so far, so a later request of the group gets none of them again.
func deviceAllocatorAfterPreemption(ctx Context, node *structs.Node, proposed []*structs.Allocation,
	offered []*structs.AllocatedDeviceResource) *deviceAllocator {
	devAllocator := newDeviceAllocator(ctx, node)
	devAllocator.AddAllocs(proposed)
	for _, device := range offered {
		devAllocator.AddReserved(device)
	}
	return devAllocator
}

// NewBinPackIterator returns a BinPackIterator which tries to fit tasks
// potentially evicting other tasks based on a given priority.
func NewBinPackIterator(ctx Context, source RankIterator, evict bool, priority int) *BinPackIterator {
	return &BinPackIterator{
		ctx:      ctx,
		source:   source,
		evict:    evict,
		priority: priority,

		// These are default values that may be overwritten by
		// SetSchedulerConfiguration.
		memoryOversubscription: false,
		scoreFit:               structs.ScoreFitBinPack,
	}
}

func (iter *BinPackIterator) SetJob(job *structs.Job) {
	iter.priority = job.Priority
	iter.jobId = job.NamespacedID()
}

func (iter *BinPackIterator) SetTaskGroup(taskGroup *structs.TaskGroup) {
	iter.taskGroup = taskGroup
}

func (iter *BinPackIterator) SetSchedulerConfiguration(schedConfig *structs.SchedulerConfiguration) {
	// Set scoring function.
	algorithm := schedConfig.EffectiveSchedulerAlgorithm()
	scoreFn := structs.ScoreFitBinPack
	if algorithm == structs.SchedulerAlgorithmSpread {
		scoreFn = structs.ScoreFitSpread
	}
	iter.scoreFit = scoreFn

	// Set memory oversubscription.
	iter.memoryOversubscription = schedConfig != nil && schedConfig.MemoryOversubscriptionEnabled
}

func (iter *BinPackIterator) Next() *RankedNode {
OUTER:
	for {
		// Get the next potential option
		option := iter.source.Next()
		if option == nil {
			return nil
		}

		// Get the allocations that already exist on the node + those allocs
		// that have been placed as part of this same evaluation
		proposed, err := option.ProposedAllocs(iter.ctx)
		if err != nil {
			iter.ctx.Logger().Named("binpack").Error("failed retrieving proposed allocations", "error", err)
			continue
		}

		// What is updated in place and uses no more than before fits where it
		// runs, also on a node that has less by now
		if resources := iter.updateInPlace(); resources != nil {
			for _, task := range iter.taskGroup.Tasks {
				option.SetTaskResources(task, resources.Tasks[task.Name])
			}
			_, _, util, _ := structs.AllocsFit(option.Node,
				append(proposed, &structs.Allocation{AllocatedResources: resources}), nil, false)
			iter.score(option, util)
			return option
		}

		// Index the existing network usage.
		// This should never collide: what runs does not count, and the ones of
		// this plan got free ports. If it does collide though, it means we found
		// a bug! So collect as much information as possible.
		netIdx := structs.NewNetworkIndex()
		if err := netIdx.SetNode(option.Node); err != nil {
			iter.ctx.SendEvent(&PortCollisionEvent{
				Reason:   err.Error(),
				NetIndex: netIdx.Copy(),
				Node:     option.Node,
			})
			iter.ctx.Metrics().ExhaustedNode(option.Node, "network: invalid node")
			continue
		}
		if collide, reason := netIdx.AddAllocs(proposed); collide {
			event := &PortCollisionEvent{
				Reason:      reason,
				NetIndex:    netIdx.Copy(),
				Node:        option.Node,
				Allocations: make([]*structs.Allocation, len(proposed)),
			}
			for i, alloc := range proposed {
				event.Allocations[i] = alloc.Copy()
			}
			iter.ctx.SendEvent(event)
			iter.ctx.Metrics().ExhaustedNode(option.Node, "network: port collision")
			continue
		}

		// The devices for the requests of the group, in the order of the tasks.
		// They are assigned together, at the first task that asks for some.
		var deviceOffers []deviceOffer

		// Track the affinities of the devices
		totalDeviceAffinityWeight := 0.0
		sumMatchingAffinities := 0.0

		// Assign the resources for each task
		total := &structs.AllocatedResources{
			Tasks: make(map[string]*structs.AllocatedTaskResources,
				len(iter.taskGroup.Tasks)),
			TaskLifecycles: make(map[string]*structs.TaskLifecycleConfig,
				len(iter.taskGroup.Tasks)),
			Shared: structs.AllocatedSharedResources{
				DiskMB: int64(iter.taskGroup.EphemeralDisk.SizeMB),
			},
		}

		var allocsToPreempt []*structs.Allocation

		// Initialize preemptor with node
		preemptor := NewPreemptor(iter.priority, iter.ctx, &iter.jobId)
		preemptor.SetNode(option.Node)
		if iter.allocAffinity != nil {
			preemptor.neighbours = func(victims []*structs.Allocation) []*structs.Allocation {
				return iter.allocAffinity.neededNeighbours(option.Node, victims)
			}
		}

		// Check if we need task group network resource
		if len(iter.taskGroup.Networks) > 0 {
			ask := iter.taskGroup.Networks[0].Copy()
			for i, port := range ask.DynamicPorts {
				if port.HostNetwork != "" {
					if hostNetworkValue, hostNetworkOk := resolveTarget(port.HostNetwork, option.Node); hostNetworkOk {
						ask.DynamicPorts[i].HostNetwork = hostNetworkValue
					} else {
						iter.ctx.Logger().Named("binpack").Error("invalid template for host network in port", "host_network", port.HostNetwork, "port", port.Label)
						iter.ctx.Metrics().ExhaustedNode(option.Node, "network: no value for host network "+port.HostNetwork)
						netIdx.Release()
						continue OUTER
					}
				}
			}
			for i, port := range ask.ReservedPorts {
				if port.HostNetwork != "" {
					if hostNetworkValue, hostNetworkOk := resolveTarget(port.HostNetwork, option.Node); hostNetworkOk {
						ask.ReservedPorts[i].HostNetwork = hostNetworkValue
					} else {
						iter.ctx.Logger().Named("binpack").Error("invalid template for host network in port", "host_network", port.HostNetwork, "port", port.Label)
						iter.ctx.Metrics().ExhaustedNode(option.Node, "network: no value for host network "+port.HostNetwork)
						netIdx.Release()
						continue OUTER
					}
				}
			}
			offer, err := netIdx.AssignPorts(ask)
			if err != nil {
				// If eviction is not enabled, mark this node as exhausted and continue
				if !iter.evict {
					iter.ctx.Metrics().ExhaustedNode(option.Node,
						fmt.Sprintf("network: %s", err))
					netIdx.Release()
					continue OUTER
				}

				// Look for preemptible allocations to satisfy the network resource for this task
				refused := err
				netPreemptions := preemptor.choose(proposed, func() []*structs.Allocation {
					return preemptor.PreemptForPorts(ask, netIdx)
				})
				if netPreemptions == nil {
					iter.ctx.Logger().Named("binpack").Debug("preemption not possible ", "network_resource", ask)
					iter.ctx.Metrics().ExhaustedNode(option.Node, fmt.Sprintf("network: %s", refused))
					netIdx.Release()
					continue OUTER
				}
				allocsToPreempt = append(allocsToPreempt, netPreemptions...)

				// First subtract out preempted allocations
				proposed = structs.RemoveAllocs(proposed, netPreemptions)

				// Reset the network index and try the offer again
				netIdx.Release()
				netIdx = structs.NewNetworkIndex()
				netIdx.SetNode(option.Node)
				netIdx.AddAllocs(proposed)

				offer, err = netIdx.AssignPorts(ask)
				if err != nil {
					iter.ctx.Logger().Named("binpack").Debug("unexpected error, unable to create network offer after considering preemption", "error", err)
					iter.ctx.Metrics().ExhaustedNode(option.Node, fmt.Sprintf("network: %s", refused))
					netIdx.Release()
					continue OUTER
				}
			}

			// Reserve this to prevent another task from colliding
			netIdx.AddReservedPorts(offer)

			// Update the network ask to the offer
			nwRes := structs.AllocatedPortsToNetworkResouce(ask, offer, option.Node.NodeResources)
			total.Shared.Networks = []*structs.NetworkResource{nwRes}
			total.Shared.Ports = offer
			option.AllocResources = &structs.AllocatedSharedResources{
				Networks: []*structs.NetworkResource{nwRes},
				DiskMB:   int64(iter.taskGroup.EphemeralDisk.SizeMB),
				Ports:    offer,
			}

		}

		for _, task := range iter.taskGroup.Tasks {
			// Allocate the resources
			taskResources := iter.askOf(task)

			// Check if we need a network resource
			if len(task.Resources.Networks) > 0 {
				ask := task.Resources.Networks[0].Copy()
				offer, err := netIdx.AssignTaskNetwork(ask)
				if offer == nil {
					// If eviction is not enabled, mark this node as exhausted and continue
					if !iter.evict {
						iter.ctx.Metrics().ExhaustedNode(option.Node,
							fmt.Sprintf("network: %s", err))
						netIdx.Release()
						continue OUTER
					}

					// Look for preemptible allocations to satisfy the network resource for this task
					refused := err
					netPreemptions := preemptor.choose(proposed, func() []*structs.Allocation {
						return preemptor.PreemptForNetwork(ask, netIdx)
					})
					if netPreemptions == nil {
						iter.ctx.Logger().Named("binpack").Debug("preemption not possible ", "network_resource", ask)
						iter.ctx.Metrics().ExhaustedNode(option.Node, fmt.Sprintf("network: %s", refused))
						netIdx.Release()
						continue OUTER
					}
					allocsToPreempt = append(allocsToPreempt, netPreemptions...)

					// First subtract out preempted allocations
					proposed = structs.RemoveAllocs(proposed, netPreemptions)

					// Reset the network index and try the offer again
					netIdx.Release()
					netIdx = structs.NewNetworkIndex()
					netIdx.SetNode(option.Node)
					netIdx.AddAllocs(proposed)

					offer, err = netIdx.AssignTaskNetwork(ask)
					if offer == nil {
						iter.ctx.Logger().Named("binpack").Debug("unexpected error, unable to create network offer after considering preemption", "error", err)
						iter.ctx.Metrics().ExhaustedNode(option.Node, fmt.Sprintf("network: %s", refused))
						netIdx.Release()
						continue OUTER
					}
				}
				// Reserve this to prevent another task from colliding
				netIdx.AddReserved(offer)

				// Update the network ask to the offer
				taskResources.Networks = []*structs.NetworkResource{offer}
			}

			// Check if we need to assign devices
			if len(task.Resources.Devices) > 0 && deviceOffers == nil {
				offers, victims, err := iter.groupDevices(option.Node, preemptor, proposed)
				if err != nil {
					iter.ctx.Metrics().ExhaustedNode(option.Node, fmt.Sprintf("devices: %s", err))
					netIdx.Release()
					continue OUTER
				}
				deviceOffers = offers
				allocsToPreempt = append(allocsToPreempt, victims...)
				proposed = structs.RemoveAllocs(proposed, victims)
			}
			for _, req := range task.Resources.Devices {
				// Store the resources: one per device model used
				offer := deviceOffers[0]
				deviceOffers = deviceOffers[1:]
				taskResources.Devices = append(taskResources.Devices, offer.devices...)

				// Add the scores
				if len(req.Affinities) != 0 {
					for _, a := range req.Affinities {
						totalDeviceAffinityWeight += math.Abs(float64(a.Weight))
					}
					sumMatchingAffinities += offer.matchedWeights
				}
			}

			// Check if we need to allocate any reserved cores
			if task.Resources.Cores > 0 {
				// The cores of the node that the host does not keep
				reservable := cpuset.New(option.Node.NodeResources.Cpu.ReservableCpuCores...)
				if reserved := option.Node.ReservedResources; reserved != nil {
					reservable = reservable.Difference(cpuset.New(reserved.Cpu.ReservedCpuCores...))
				}
				// Those that neither an allocation nor another task of the group has
				freeCores := func() cpuset.CPUSet {
					allocated := cpuset.New()
					for _, alloc := range proposed {
						allocated = allocated.Union(cpuset.New(alloc.ComparableResources().Flattened.Cpu.ReservedCores...))
					}
					for _, tr := range total.Tasks {
						allocated = allocated.Union(cpuset.New(tr.Cpu.ReservedCores...))
					}
					return reservable.Difference(allocated)
				}
				availableCPUSet := freeCores()
				if free := availableCPUSet.Size(); free < task.Resources.Cores && iter.evict {
					victims := preemptor.choose(proposed, func() []*structs.Allocation {
						return preemptor.PreemptForCores(task.Resources.Cores, free, reservable)
					})
					allocsToPreempt = append(allocsToPreempt, victims...)
					proposed = structs.RemoveAllocs(proposed, victims)
					availableCPUSet = freeCores()
				}

				// If not enough cores are available mark the node as exhausted
				if availableCPUSet.Size() < task.Resources.Cores {
					iter.ctx.Metrics().ExhaustedNode(option.Node, "cores")
					netIdx.Release()
					continue OUTER
				}

				// Without the MHz of a core the task would count nothing,
				// on the node and in the quota of its namespace.
				sharesPerCore := option.Node.NodeResources.Cpu.SharesPerCore()
				if sharesPerCore == 0 {
					iter.ctx.Metrics().ExhaustedNode(option.Node, "cores")
					netIdx.Release()
					continue OUTER
				}

				// Set the task's reserved cores
				taskResources.Cpu.ReservedCores = availableCPUSet.ToSlice()[0:task.Resources.Cores]
				// Total CPU usage on the node is still tracked by CPUShares. Even though the task will have the entire
				// core reserved, we still track overall usage by cpu shares.
				taskResources.Cpu.CpuShares = sharesPerCore * int64(task.Resources.Cores)
			}

			// Store the task resource
			option.SetTaskResources(task, taskResources)

			// Accumulate the total resource requirement
			total.Tasks[task.Name] = taskResources
			total.TaskLifecycles[task.Name] = task.Lifecycle
		}

		// Store current set of running allocs before adding resources for the task group
		current := proposed

		// Add the resources we are trying to fit
		proposed = append(proposed, &structs.Allocation{AllocatedResources: total})

		// Check if these allocations fit, if they do not, simply skip this node
		fit, dim, util, _ := structs.AllocsFit(option.Node, proposed, netIdx, false)
		netIdx.Release()
		if !fit {
			// Skip the node if evictions are not enabled
			if !iter.evict {
				iter.ctx.Metrics().ExhaustedNode(option.Node, dim)
				continue
			}

			// If eviction is enabled and the node doesn't fit the alloc, check if
			// any allocs can be preempted

			preemptedAllocs := preemptor.choose(current, func() []*structs.Allocation {
				return preemptor.PreemptForTaskGroup(total)
			})
			allocsToPreempt = append(allocsToPreempt, preemptedAllocs...)

			// If we were unable to find preempted allocs to meet these requirements
			// mark as exhausted and continue
			if len(preemptedAllocs) == 0 {
				iter.ctx.Metrics().ExhaustedNode(option.Node, dim)
				continue
			}
		}
		if len(allocsToPreempt) > 0 {
			option.PreemptedAllocs = allocsToPreempt

			// The score is for the node without them
			_, _, util, _ = structs.AllocsFit(option.Node, structs.RemoveAllocs(proposed, allocsToPreempt), nil, false)

			// What one step chose can be enough for an earlier one too
			if preemptor.steps > 1 {
				if fewer := iter.withFewerVictims(option, preemptor.nodeRemainingResources, util); fewer != nil {
					return fewer
				}
			}
		}

		// Score the fit normally otherwise
		iter.score(option, util)

		// Score the device affinity
		if totalDeviceAffinityWeight != 0 {
			sumMatchingAffinities /= totalDeviceAffinityWeight
			option.Scores = append(option.Scores, sumMatchingAffinities)
			iter.ctx.Metrics().ScoreNode(option.Node, "devices", sumMatchingAffinities)
		}

		return option
	}
}

// withFewerVictims returns the option with the victims without which the group does not
// fit, or nil when it needs them all. Ports, bandwidth, devices and the rest are looked
// for one after the other, and each step knows only the victims of those before it. The
// group gets its ports and devices again for each victim that could stay. available is
// what the node has to give, and used what is in use after the preemption, with the
// group.
func (iter *BinPackIterator) withFewerVictims(option *RankedNode, available, used *structs.ComparableResources) *RankedNode {
	without := func(ctx Context, victims []*structs.Allocation) *RankedNode {
		again := *iter
		again.ctx, again.evict = ctx, false
		again.source = NewStaticRankIterator(ctx, []*RankedNode{{
			Node: option.Node, Proposed: structs.RemoveAllocs(option.Proposed, victims),
		}})
		return again.Next()
	}

	trial := &trialContext{Context: iter.ctx, metrics: new(structs.AllocMetric)}
	goes, spare := option.PreemptedAllocs, newSpareResources(available, used)
	victims := withoutUnneeded(goes, func(alloc *structs.Allocation) bool {
		// Most of them are ruled out by their size
		resources := alloc.ComparableResources()
		if !spare.has(resources) {
			return false
		}
		fewer := structs.RemoveAllocs(goes, []*structs.Allocation{alloc})
		if without(trial, fewer) == nil {
			return false
		}
		goes = fewer
		return spare.take(resources)
	})
	if len(victims) == len(option.PreemptedAllocs) {
		return nil
	}

	fewer := without(iter.ctx, victims)
	if fewer == nil {
		return nil
	}
	fewer.Scores = append(slices.Clip(option.Scores), fewer.Scores...)
	fewer.Proposed, fewer.PreemptedAllocs = option.Proposed, victims
	return fewer
}

// trialContext is the context of a placement that is only tried: its metrics are not
// those of the evaluation, and nobody gets its events.
type trialContext struct {
	Context
	metrics *structs.AllocMetric
}

func (c *trialContext) Metrics() *structs.AllocMetric { return c.metrics }

func (c *trialContext) SendEvent(any) {}

func (iter *BinPackIterator) Reset() {
	iter.source.Reset()
}

// JobAntiAffinityIterator is used to apply an anti-affinity to allocating
// along side other allocations from this job. This is used to help distribute
// load across the cluster.
type JobAntiAffinityIterator struct {
	ctx          Context
	source       RankIterator
	namespace    string
	jobID        string
	taskGroup    string
	desiredCount int
}

// NewJobAntiAffinityIterator is used to create a JobAntiAffinityIterator that
// applies the given penalty for co-placement with allocs from this job.
func NewJobAntiAffinityIterator(ctx Context, source RankIterator, jobID string) *JobAntiAffinityIterator {
	iter := &JobAntiAffinityIterator{
		ctx:    ctx,
		source: source,
		jobID:  jobID,
	}
	return iter
}

func (iter *JobAntiAffinityIterator) SetJob(job *structs.Job) {
	iter.namespace = job.Namespace
	iter.jobID = job.ID
}

func (iter *JobAntiAffinityIterator) SetTaskGroup(tg *structs.TaskGroup) {
	iter.taskGroup = tg.Name
	// (Norca) A canary is placed beside a count of 0 too
	iter.desiredCount = max(tg.Count, 1)
}

func (iter *JobAntiAffinityIterator) Next() *RankedNode {
	for {
		option := iter.source.Next()
		if option == nil {
			return nil
		}

		// Get the proposed allocations
		proposed, err := option.ProposedAllocs(iter.ctx)
		if err != nil {
			iter.ctx.Logger().Named("job_anti_affinity").Error("failed retrieving proposed allocations", "error", err)
			continue
		}

		// Determine the number of collisions
		collisions := 0
		for _, alloc := range proposed {
			if alloc.Namespace == iter.namespace && alloc.JobID == iter.jobID && alloc.TaskGroup == iter.taskGroup {
				collisions += 1
			}
		}

		// Calculate the penalty based on number of collisions
		// TODO(preetha): Figure out if batch jobs need a different scoring penalty where collisions matter less
		if collisions > 0 {
			scorePenalty := -1 * float64(collisions+1) / float64(iter.desiredCount)
			option.Penalty += scorePenalty
			iter.ctx.Metrics().ScoreNode(option.Node, "job-anti-affinity", scorePenalty)
		} else {
			iter.ctx.Metrics().ScoreNode(option.Node, "job-anti-affinity", 0)
		}
		return option
	}
}

func (iter *JobAntiAffinityIterator) Reset() {
	iter.source.Reset()
}

// NodeReschedulingPenaltyIterator is used to apply a penalty to
// a node that had a previous failed allocation for the same job.
// This is used when attempting to reschedule a failed alloc
type NodeReschedulingPenaltyIterator struct {
	ctx          Context
	source       RankIterator
	penaltyNodes map[string]struct{}
}

// NewNodeReschedulingPenaltyIterator is used to create a NodeReschedulingPenaltyIterator that
// applies the given scoring penalty for placement onto nodes in penaltyNodes
func NewNodeReschedulingPenaltyIterator(ctx Context, source RankIterator) *NodeReschedulingPenaltyIterator {
	iter := &NodeReschedulingPenaltyIterator{
		ctx:    ctx,
		source: source,
	}
	return iter
}

func (iter *NodeReschedulingPenaltyIterator) SetPenaltyNodes(penaltyNodes map[string]struct{}) {
	iter.penaltyNodes = penaltyNodes
}

func (iter *NodeReschedulingPenaltyIterator) Next() *RankedNode {
	option := iter.source.Next()
	if option == nil {
		return nil
	}

	_, ok := iter.penaltyNodes[option.Node.ID]
	if ok {
		option.Penalty--
		iter.ctx.Metrics().ScoreNode(option.Node, "node-reschedule-penalty", -1)
	} else {
		iter.ctx.Metrics().ScoreNode(option.Node, "node-reschedule-penalty", 0)
	}

	return option
}

func (iter *NodeReschedulingPenaltyIterator) Reset() {
	iter.penaltyNodes = make(map[string]struct{})
	iter.source.Reset()
}

// NodeAffinityIterator is used to resolve any affinity rules in the job or task group,
// and apply a weighted score to nodes if they match.
type NodeAffinityIterator struct {
	ctx           Context
	source        RankIterator
	jobAffinities []*structs.Affinity
	affinities    []*structs.Affinity
}

// NewNodeAffinityIterator is used to create a NodeAffinityIterator that
// applies a weighted score according to whether nodes match any
// affinities in the job or task group.
func NewNodeAffinityIterator(ctx Context, source RankIterator) *NodeAffinityIterator {
	return &NodeAffinityIterator{
		ctx:    ctx,
		source: source,
	}
}

func (iter *NodeAffinityIterator) SetJob(job *structs.Job) {
	iter.jobAffinities = job.Affinities
}

func (iter *NodeAffinityIterator) SetTaskGroup(tg *structs.TaskGroup) {
	// Merge job affinities
	if iter.jobAffinities != nil {
		iter.affinities = append(iter.affinities, iter.jobAffinities...)
	}

	// Merge task group affinities and task affinities
	if tg.Affinities != nil {
		iter.affinities = append(iter.affinities, tg.Affinities...)
	}
	for _, task := range tg.Tasks {
		if task.Affinities != nil {
			iter.affinities = append(iter.affinities, task.Affinities...)
		}
	}
}

func (iter *NodeAffinityIterator) Reset() {
	iter.source.Reset()
	// This method is called between each task group, so only reset the merged list
	iter.affinities = nil
}

func (iter *NodeAffinityIterator) hasAffinities() bool {
	return len(iter.affinities) > 0
}

func (iter *NodeAffinityIterator) Next() *RankedNode {
	option := iter.source.Next()
	if option == nil {
		return nil
	}
	if !iter.hasAffinities() {
		iter.ctx.Metrics().ScoreNode(option.Node, "node-affinity", 0)
		return option
	}
	// TODO(preetha): we should calculate normalized weights once and reuse it here
	sumWeight := 0.0
	for _, affinity := range iter.affinities {
		sumWeight += math.Abs(float64(affinity.Weight))
	}

	totalAffinityScore := 0.0
	for _, affinity := range iter.affinities {
		if matchesAffinity(iter.ctx, affinity, option.Node) {
			totalAffinityScore += float64(affinity.Weight)
		}
	}
	// A node that matches no affinity scores 0 and the score counts: the
	// final score is the mean of the node's scores, so leaving it out would
	// rank the node above one that matches an affinity of a low weight.
	normScore := totalAffinityScore / sumWeight
	option.Scores = append(option.Scores, normScore)
	iter.ctx.Metrics().ScoreNode(option.Node, "node-affinity", normScore)
	return option
}

func matchesAffinity(ctx Context, affinity *structs.Affinity, option *structs.Node) bool {
	//TODO(preetha): Add a step here that filters based on computed node class for potential speedup
	// Resolve the targets
	lVal, lOk := resolveTarget(affinity.LTarget, option)
	rVal, rOk := resolveTarget(affinity.RTarget, option)

	// Check if satisfied
	return checkAffinity(ctx, affinity.Operand, lVal, rVal, lOk, rOk)
}

// ScoreNormalizationIterator is used to combine the scores and the penalties of
// various prior iterators into one final score, see normalizedScore.
type ScoreNormalizationIterator struct {
	ctx    Context
	source RankIterator
}

// NewScoreNormalizationIterator is used to create a ScoreNormalizationIterator that
// combines scores from various iterators into a final score.
func NewScoreNormalizationIterator(ctx Context, source RankIterator) *ScoreNormalizationIterator {
	return &ScoreNormalizationIterator{
		ctx:    ctx,
		source: source}
}

func (iter *ScoreNormalizationIterator) Reset() {
	iter.source.Reset()
}

func (iter *ScoreNormalizationIterator) Next() *RankedNode {
	option := iter.source.Next()
	if option == nil || len(option.Scores) == 0 && option.Penalty == 0 {
		return option
	}
	option.FinalScore = normalizedScore(option.Scores, option.Penalty)
	//TODO(preetha): Turn map in allocmetrics into a heap of topK scores
	iter.ctx.Metrics().ScoreNode(option.Node, "normalized-score", option.FinalScore)
	return option
}

// normalizedScore returns the score by which the nodes are compared. With m the mean of
// the n preferences and p the sum of the penalties it is
//
//	m                       without a penalty
//	m - (|m| + |p|)/(n + 1) with one
//
// For m >= 0 the second line is (n*m + p)/(n + 1): the penalty is one more score of
// the mean. For m < 0 that mean would be above m when p is, and the penalty would
// make the node better: with the preferences 0 and -1 and a penalty of -0.1 the
// mean of the three is -0.37, but m is -0.5. So the distance by which m > 0 falls is
// taken for m < 0 too.
//
// The penalties are one sum, and not a score each: in a mean, a small second penalty
// would make up for a part of a large first one.
//
// So a penalty always lowers the score, a larger one lowers it more, and of two
// nodes with the same penalty the one with the better preferences stays better. m is
// in the range of the preferences, [-1, 1] if they are, and the result is
// from -1 - (1 + |p|)/(n + 1) to 1.
func normalizedScore(preferences []float64, penalty float64) float64 {
	n := float64(len(preferences))
	mean := 0.0
	if n > 0 {
		for _, score := range preferences {
			mean += score
		}
		mean /= n
	}
	if penalty == 0 {
		return mean
	}
	return mean - (math.Abs(mean)+math.Abs(penalty))/(n+1)
}

// PreemptionScoringIterator is used to score nodes according to the
// combination of preemptible allocations in them
type PreemptionScoringIterator struct {
	ctx    Context
	source RankIterator
}

// NewPreemptionScoringIterator is used to create a score based on net
// aggregate priority of preempted allocations.
func NewPreemptionScoringIterator(ctx Context, source RankIterator) RankIterator {
	return &PreemptionScoringIterator{
		ctx:    ctx,
		source: source,
	}
}

func (iter *PreemptionScoringIterator) Reset() {
	iter.source.Reset()
}

func (iter *PreemptionScoringIterator) Next() *RankedNode {
	option := iter.source.Next()
	if option == nil || option.PreemptedAllocs == nil {
		return option
	}

	netPriority := netPriority(option.PreemptedAllocs)
	// preemption score is inversely proportional to netPriority
	preemptionScore := preemptionScore(netPriority)
	option.Scores = append(option.Scores, preemptionScore)
	iter.ctx.Metrics().ScoreNode(option.Node, "preemption", preemptionScore)

	return option
}

// netPriority is a scoring heuristic that represents a combination of two factors.
// First factor is the max priority in the set of allocations, with
// an additional factor that takes into account the individual priorities of allocations
func netPriority(allocs []*structs.Allocation) float64 {
	sumPriority := 0
	max := 0.0
	for _, alloc := range allocs {
		if float64(alloc.Job.Priority) > max {
			max = float64(alloc.Job.Priority)
		}
		sumPriority += alloc.Job.Priority
	}
	// We use the maximum priority across all allocations
	// with an additional penalty that increases proportional to the
	// ratio of the sum by max
	// This ensures that we penalize nodes that have a low max but a high
	// number of preemptible allocations
	ret := max + (float64(sumPriority) / max)
	return ret
}

// preemptionScore is calculated using a logistic function of the net priority of the
// allocations to preempt. Lower values of it get a score closer to 1.
// The score is modelled to be between 0 and 1 because its combined with other
// scoring factors like bin packing.
//
// The scale is that of the priorities of jobs, 1 to 100, so that a difference of them
// counts: 0.87 for one allocation of the priority 10, 0.49 for 50, 0.18 for 80. With
// many allocations it can be above 100, and the score is near 0.
func preemptionScore(netPriority float64) float64 {
	// rate is the decay parameter of the logistic function used in scoring preemption options
	const rate = 0.048

	// origin controls the inflection point of the logistic function used in scoring preemption options:
	// a net priority of 50 gets a score of 0.5
	const origin = 50.0

	// This function manifests as an s curve that asympotically moves towards zero for large values of netPriority
	return 1.0 / (1 + math.Exp(rate*(netPriority-origin)))
}
