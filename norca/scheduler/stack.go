// Copyright (c) HashiCorp, Inc.
// Modifications Copyright (c) 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package scheduler

import (
	"math"
	"slices"
	"time"

	"github.com/bacanoo-io/norca/norca/norca/structs"
)

const (
	// skipScoreThreshold is a threshold used in the limit iterator to skip nodes
	// that have a score lower than this. -1 is the lowest possible score for a
	// node with penalties (based on job anti affinity and node rescheduling penalties
	skipScoreThreshold = 0.0

	// maxSkip limits the number of nodes that can be skipped in the limit iterator
	maxSkip = 3
)

// Stack is a chained collection of iterators. The stack is used to
// make placement decisions. Different schedulers may customize the
// stack they use to vary the way placements are made.
type Stack interface {
	// SetNodes is used to set the base set of potential nodes
	SetNodes([]*structs.Node)

	// SetTaskGroup is used to set the job for selection
	SetJob(job *structs.Job)

	// Select is used to select a node for the task group
	Select(tg *structs.TaskGroup, options *SelectOptions) *RankedNode
}

type SelectOptions struct {
	PenaltyNodeIDs map[string]struct{}
	PreferredNodes []*structs.Node
	Preempt        bool
	AllocName      string

	// Update is the allocation that is updated in place on the node of the
	// stack. As long as it uses no more than before, it is not asked whether
	// the node has room for it: it runs there. The constraints are checked, but
	// for those that metOnVMs returns.
	Update *structs.Allocation

	// NodeFilter, when set, is a hard filter on the nodes of the stack and
	// on PreferredNodes: only a node it admits is selected. The nodes it
	// excludes are reported under NodeFilterName when no node is found. The
	// GenericStack honours it; the SystemStack ignores it, as system
	// allocations are never moved (Norca, placement hint of the rebalancer).
	NodeFilter     func(*structs.Node) bool
	NodeFilterName string

	// Nodes, when set, are the only nodes to look at, in place of those of
	// the stack. No metric tells about the other ones. Only the GenericStack
	// honours it (Norca).
	Nodes []*structs.Node
}

// holdsDevices returns whether the devices of the group are those that the updated
// allocation has: other requests are no update in place.
func (o *SelectOptions) holdsDevices() bool {
	return o != nil && o.Update != nil && o.Update.AllocatedResources != nil
}

// inPlace returns whether an allocation is updated in place: it runs on its node
// already, and no task starts there for it.
func (o *SelectOptions) inPlace() bool {
	return o != nil && o.Update != nil
}

// metOnVMs returns the constraints on what the driver of VMs says of the node that the
// updated allocation met already: its own version of the job had them, for the job, the
// group or a task. They are not checked again, as the node does not say it at all times,
// see onVMAttribute. One that is new or changed since that version is checked.
func (o *SelectOptions) metOnVMs() []*structs.Constraint {
	if !o.inPlace() {
		return nil
	}
	tg := o.Update.Job.LookupTaskGroup(o.Update.TaskGroup)
	if tg == nil { // or the job is not known
		return nil
	}
	had := slices.Concat(o.Update.Job.Constraints, taskGroupConstraints(tg).constraints)
	return slices.DeleteFunc(had, func(c *structs.Constraint) bool { return !onVMAttribute(c) })
}

// GenericStack is the Stack used for the Generic scheduler. It is
// designed to make better placement decisions at the cost of performance.
type GenericStack struct {
	batch  bool
	ctx    Context
	source *StaticIterator

	// scoreLimit is how many nodes are scored for a group without preferences
	scoreLimit int

	wrappedChecks        *FeasibilityWrapper
	quota                FeasibleIterator
	jobVersion           *uint64
	jobConstraint        *ConstraintChecker
	taskGroupDriverKinds *DriverKindChecker
	taskGroupDrivers     *DriverChecker
	taskGroupConstraint  *ConstraintChecker
	taskGroupDeviceKinds *DeviceKindChecker
	taskGroupDevices     *DeviceChecker
	taskGroupHostVolumes *HostVolumeChecker
	taskGroupCSIVolumes  *CSIVolumeChecker
	taskGroupNetwork     *NetworkChecker
	taskGroupNode        *NodeChecker
	taskGroupNetPolicy   *NetworkPolicyChecker

	distinctHostsConstraint    *DistinctHostsIterator
	distinctPropertyConstraint *DistinctPropertyIterator
	allocAffinityTracker       *allocAffinityTracker
	allocAffinityConstraint    *AllocAffinityFeasibilityIterator
	allocAffinity              *AllocAffinityRankIterator
	binPack                    *BinPackIterator
	jobAntiAff                 *JobAntiAffinityIterator
	nodeReschedulingPenalty    *NodeReschedulingPenaltyIterator
	limit                      *LimitIterator
	maxScore                   *MaxScoreIterator
	nodeAffinity               *NodeAffinityIterator
	spread                     *SpreadIterator
	scoreNorm                  *ScoreNormalizationIterator
}

func (s *GenericStack) SetNodes(baseNodes []*structs.Node) {
	// Shuffle base nodes
	idx, _ := s.ctx.State().LatestIndex()
	shuffleNodes(s.ctx.Plan(), idx, baseNodes)

	// Update the set of base nodes
	s.source.SetNodes(baseNodes)

	// Apply a limit function. This is to avoid scanning *every* possible node.
	// For batch jobs we only need to evaluate 2 options and depend on the
	// power of two choices. For services jobs we need to visit "enough".
	// Using a log of the total number of nodes is a good restriction, with
	// at least 2 as the floor
	s.scoreLimit = 2
	if n := len(baseNodes); !s.batch && n > 0 {
		logLimit := int(math.Ceil(math.Log2(float64(n))))
		if logLimit > s.scoreLimit {
			s.scoreLimit = logLimit
		}
	}
	s.limit.SetLimit(s.scoreLimit)
}

func (s *GenericStack) SetJob(job *structs.Job) {
	if s.jobVersion != nil && *s.jobVersion == job.Version {
		return
	}

	jobVer := job.Version
	s.jobVersion = &jobVer

	s.jobConstraint.SetConstraints(job.Constraints)
	s.distinctHostsConstraint.SetJob(job)
	s.distinctPropertyConstraint.SetJob(job)
	s.allocAffinityTracker.SetJob(job)
	s.binPack.SetJob(job)
	s.jobAntiAff.SetJob(job)
	s.nodeAffinity.SetJob(job)
	s.spread.SetJob(job)
	s.ctx.Eligibility().SetJob(job)
	s.taskGroupNetPolicy.SetJob(job)
	s.taskGroupCSIVolumes.SetNamespace(job.Namespace)
	s.taskGroupCSIVolumes.SetJobID(job.ID)

	if contextual, ok := s.quota.(ContextualIterator); ok {
		contextual.SetJob(job)
	}
}

// SetSchedulerConfiguration applies the given scheduler configuration to
// process nodes. Scheduler configuration values may change per job depending
// on the node pool being used.
func (s *GenericStack) SetSchedulerConfiguration(schedConfig *structs.SchedulerConfiguration) {
	s.binPack.SetSchedulerConfiguration(schedConfig)
}

func (s *GenericStack) Select(tg *structs.TaskGroup, options *SelectOptions) *RankedNode {

	// The node filter narrows the nodes and the preferred nodes before
	// anything else, so that no path of the select reaches a node it
	// excludes. The source nodes are restored afterwards (Norca).
	if options != nil && options.Nodes != nil {
		return s.selectAmong(tg, options)
	}
	if options != nil && options.NodeFilter != nil {
		return s.selectFiltered(tg, options)
	}

	// This block handles trying to select from preferred nodes if options specify them
	// It also sets back the set of nodes to the original nodes
	if options != nil && len(options.PreferredNodes) > 0 {
		optionsNew := *options
		optionsNew.PreferredNodes = nil
		if option, _ := s.selectFrom(options.PreferredNodes, tg, &optionsNew); option != nil {
			return option
		}
		return s.Select(tg, &optionsNew)
	}

	// Reset the max selector and context
	s.maxScore.Reset()
	s.ctx.Reset()
	start := time.Now()

	// Get the task groups constraints.
	tgConstr := taskGroupConstraints(tg)

	// Update the parameters of iterators
	s.taskGroupDriverKinds.SetDrivers(tgConstr.drivers)
	s.taskGroupDrivers.SetDrivers(tgConstr.drivers)
	s.taskGroupConstraint.SetConstraints(tgConstr.constraints)
	s.taskGroupDeviceKinds.SetTaskGroup(tg)
	s.taskGroupDevices.SetTaskGroup(tg)
	s.taskGroupDeviceKinds.held = options.holdsDevices()
	s.taskGroupDevices.held = options.holdsDevices()
	s.taskGroupNode.group = tg.Name
	s.taskGroupNode.inPlace, s.wrappedChecks.inPlace = options.inPlace(), options.inPlace()
	met := options.metOnVMs()
	s.jobConstraint.met, s.taskGroupConstraint.met = met, met
	s.wrappedChecks.jobHeld = s.jobConstraint.leavesOut()
	s.wrappedChecks.held = options.holdsDevices() && s.taskGroupDevices.requiresDevices || s.taskGroupConstraint.leavesOut()
	s.taskGroupHostVolumes.SetVolumes(options.AllocName, tg.Volumes)
	s.taskGroupCSIVolumes.SetVolumes(options.AllocName, tg.Volumes)
	s.taskGroupCSIVolumes.update = options.Update
	if len(tg.Networks) > 0 {
		s.taskGroupNetwork.SetNetwork(tg.Networks[0])
	} else {
		// clean room bugfix: a group without a network kept the network
		// mode and ports of the previous group placed with this stack.
		s.taskGroupNetwork.SetNetwork(nil)
	}
	s.distinctHostsConstraint.SetTaskGroup(tg)
	s.distinctPropertyConstraint.SetTaskGroup(tg)
	s.taskGroupNetPolicy.SetTaskGroup(tg)
	s.wrappedChecks.SetTaskGroup(tg.Name)
	s.binPack.SetTaskGroup(tg)
	s.binPack.update = nil
	if options != nil {
		s.binPack.evict = options.Preempt
		s.binPack.update = options.Update
	}
	s.jobAntiAff.SetTaskGroup(tg)
	if options != nil {
		s.nodeReschedulingPenalty.SetPenaltyNodes(options.PenaltyNodeIDs)
	}
	s.nodeAffinity.SetTaskGroup(tg)
	s.spread.SetTaskGroup(tg)
	s.allocAffinityTracker.SetTaskGroup(tg)
	s.allocAffinityConstraint.SetTaskGroup(tg)

	s.limit.SetLimit(s.scoreLimit)
	if s.nodeAffinity.hasAffinities() || s.spread.hasSpreads() || s.allocAffinityTracker.hasPreferred() {
		// scoring spread across all nodes has quadratic behavior, so
		// we need to consider a subset of nodes to keep evaluaton times
		// reasonable but enough to ensure spread is correct. this
		// value was empirically determined.
		s.limit.SetLimit(tg.Count)
		if tg.Count < 100 {
			s.limit.SetLimit(100)
		}
	}

	if contextual, ok := s.quota.(ContextualIterator); ok {
		contextual.SetTaskGroup(tg)
	}

	// Find the node with the max score
	option := s.maxScore.Next()

	// Store the compute time
	s.ctx.Metrics().AllocationTime = time.Since(start)
	return option
}

// selectFrom selects among other nodes than those of the stack, and returns also how
// many of them, from the first one, were looked at (Norca).
//
// Each select of the stack goes on with its nodes where the last one stopped, so that
// many placements in a row do not all choose from the same few. That place is kept.
func (s *GenericStack) selectFrom(nodes []*structs.Node, tg *structs.TaskGroup, options *SelectOptions) (*RankedNode, int) {
	own, offset := s.source.nodes, s.source.offset
	s.source.SetNodes(nodes)
	option := s.Select(tg, options)
	looked := s.source.offset
	s.source.SetNodes(own)
	s.source.offset = offset
	return option, looked
}

// selectAmong selects among options.Nodes only, with a copy of options without
// them (Norca). It costs nothing for the other nodes of the stack.
func (s *GenericStack) selectAmong(tg *structs.TaskGroup, options *SelectOptions) *RankedNode {
	optionsNew := *options
	optionsNew.Nodes = nil
	optionsNew.PreferredNodes, _ = splitNodes(options.PreferredNodes, func(node *structs.Node) bool {
		return slices.ContainsFunc(options.Nodes, func(other *structs.Node) bool { return other.ID == node.ID })
	})

	option, _ := s.selectFrom(options.Nodes, tg, &optionsNew)
	return option
}

// selectFiltered selects among the nodes and the preferred nodes that
// options.NodeFilter admits, with a copy of options without the filter. When
// no node is found, every node the filter excluded is reported under
// options.NodeFilterName; the nested select resets the metrics, so this is
// done after it (Norca).
func (s *GenericStack) selectFiltered(tg *structs.TaskGroup, options *SelectOptions) *RankedNode {
	// The admitted nodes in the order in which their turn comes
	nodes, offset := s.source.nodes, s.source.offset
	admitted, excluded := splitNodes(slices.Concat(nodes[offset:], nodes[:offset]), options.NodeFilter)
	if len(excluded) > 0 {
		s.ctx.Eligibility().SetNodesLeftOut()
	}
	preferred, _ := splitNodes(options.PreferredNodes, options.NodeFilter)

	optionsNew := *options
	optionsNew.NodeFilter = nil
	optionsNew.NodeFilterName = ""
	optionsNew.PreferredNodes = preferred

	option, looked := s.selectFrom(admitted, tg, &optionsNew)
	if looked > 0 {
		// The next select, filtered or not, goes on after the last one
		s.source.offset = slices.Index(nodes, admitted[looked-1]) + 1
	}

	if option == nil {
		metrics := s.ctx.Metrics()
		for _, node := range excluded {
			metrics.EvaluateNode()
			metrics.FilterNode(node, options.NodeFilterName)
		}
	}
	return option
}

// splitNodes returns the nodes that admit returns true for and the others,
// in their order. The given slice is not changed.
func splitNodes(nodes []*structs.Node, admit func(*structs.Node) bool) (admitted, excluded []*structs.Node) {
	for _, node := range nodes {
		if admit(node) {
			admitted = append(admitted, node)
		} else {
			excluded = append(excluded, node)
		}
	}
	return admitted, excluded
}

// SystemStack is the Stack used for the System scheduler. It is designed to
// attempt to make placements on all nodes.
type SystemStack struct {
	ctx    Context
	source *StaticIterator

	wrappedChecks        *FeasibilityWrapper
	quota                FeasibleIterator
	jobConstraint        *ConstraintChecker
	taskGroupDriverKinds *DriverKindChecker
	taskGroupDrivers     *DriverChecker
	taskGroupConstraint  *ConstraintChecker
	taskGroupDeviceKinds *DeviceKindChecker
	taskGroupDevices     *DeviceChecker
	taskGroupHostVolumes *HostVolumeChecker
	taskGroupCSIVolumes  *CSIVolumeChecker
	taskGroupNetwork     *NetworkChecker
	taskGroupNode        *NodeChecker
	taskGroupNetPolicy   *NetworkPolicyChecker

	distinctPropertyConstraint *DistinctPropertyIterator
	binPack                    *BinPackIterator
	scoreNorm                  *ScoreNormalizationIterator
}

// NewSystemStack constructs a stack used for selecting system and sysbatch
// job placements.
//
// sysbatch is used to determine which scheduler config option is used to
// control the use of preemption.
func NewSystemStack(sysbatch bool, ctx Context) *SystemStack {
	// Create a new stack
	s := &SystemStack{ctx: ctx}

	// Create the source iterator. We visit nodes in a linear order because we
	// have to evaluate on all nodes.
	s.source = NewStaticIterator(ctx, nil)

	// Attach the job constraints. The job is filled in later.
	s.jobConstraint = NewConstraintChecker(ctx, nil)

	// Filter on task group drivers first as they are faster
	s.taskGroupDriverKinds = NewDriverKindChecker(ctx, nil)
	s.taskGroupDrivers = NewDriverChecker(ctx, nil)

	// Filter on task group constraints second
	s.taskGroupConstraint = NewConstraintChecker(ctx, nil)

	// Filter on task group host volumes
	s.taskGroupHostVolumes = NewHostVolumeChecker(ctx)

	// Filter on available, healthy CSI plugins
	s.taskGroupCSIVolumes = NewCSIVolumeChecker(ctx)

	// Filter on task group devices
	s.taskGroupDeviceKinds = NewDeviceKindChecker(ctx)
	s.taskGroupDevices = NewDeviceChecker(ctx)

	// Filter on available client networks
	s.taskGroupNetwork = NewNetworkChecker(ctx)

	// The checks of what a node has for itself, not with its class
	s.taskGroupNode = NewNodeChecker(ctx, s.taskGroupDrivers, s.taskGroupNetwork, s.taskGroupDevices)

	// Filter on nodes that can enforce the required network policies
	s.taskGroupNetPolicy = NewNetworkPolicyChecker(ctx)

	// Create the feasibility wrapper which wraps all feasibility checks in
	// which feasibility checking can be skipped if the computed node class has
	// previously been marked as eligible or ineligible. Generally this will be
	// checks that only needs to examine the single node to determine feasibility.
	jobs := []FeasibilityChecker{s.jobConstraint}
	tgs := []FeasibilityChecker{
		s.taskGroupDriverKinds,
		s.taskGroupConstraint,
		s.taskGroupDeviceKinds,
		s.taskGroupNetPolicy,
	}
	avail := []FeasibilityChecker{
		s.taskGroupNode,
		s.taskGroupHostVolumes,
		s.taskGroupCSIVolumes,
	}
	s.wrappedChecks = NewFeasibilityWrapper(ctx, s.source, jobs, tgs, avail)

	// Filter on distinct property constraints.
	s.distinctPropertyConstraint = NewDistinctPropertyIterator(ctx, s.wrappedChecks)

	// Create the quota iterator to determine if placements would result in
	// the quota attached to the namespace of the job to go over.
	// Note: the quota iterator must be the last feasibility iterator before
	// we upgrade to ranking, or our quota usage will include ineligible
	// nodes!
	quota := NewQuotaIterator(ctx, s.distinctPropertyConstraint).(*QuotaIterator)
	quota.eachNode = true
	s.quota = quota

	// Upgrade from feasible to rank iterator
	rankSource := NewFeasibleRankIterator(ctx, s.quota)

	// Apply the bin packing, this depends on the resources needed
	// by a particular task group. Enable eviction as system jobs are high
	// priority.
	//
	// The scheduler configuration is read directly from state but only
	// values that can't be specified per node pool should be used. Other
	// values must be merged by calling schedConfig.WithNodePool() and set in
	// the stack by calling SetSchedulerConfiguration().
	_, schedConfig, _ := s.ctx.State().SchedulerConfig()
	enablePreemption := true
	if schedConfig != nil {
		if sysbatch {
			enablePreemption = schedConfig.PreemptionConfig.SysBatchSchedulerEnabled
		} else {
			enablePreemption = schedConfig.PreemptionConfig.SystemSchedulerEnabled
		}
	}

	// Create binpack iterator
	s.binPack = NewBinPackIterator(ctx, rankSource, enablePreemption, 0)

	// Apply score normalization
	s.scoreNorm = NewScoreNormalizationIterator(ctx, s.binPack)
	return s
}

func (s *SystemStack) SetNodes(baseNodes []*structs.Node) {
	// Update the set of base nodes
	s.source.SetNodes(baseNodes)
}

func (s *SystemStack) SetJob(job *structs.Job) {
	s.jobConstraint.SetConstraints(job.Constraints)
	s.distinctPropertyConstraint.SetJob(job)
	s.binPack.SetJob(job)
	s.ctx.Eligibility().SetJob(job)
	s.taskGroupNetPolicy.SetJob(job)
	s.taskGroupCSIVolumes.SetNamespace(job.Namespace)
	s.taskGroupCSIVolumes.SetJobID(job.ID)

	if contextual, ok := s.quota.(ContextualIterator); ok {
		contextual.SetJob(job)
	}
}

// SetSchedulerConfiguration applies the given scheduler configuration to
// process nodes. Scheduler configuration values may change per job depending
// on the node pool being used.
func (s *SystemStack) SetSchedulerConfiguration(schedConfig *structs.SchedulerConfiguration) {
	s.binPack.SetSchedulerConfiguration(schedConfig)
}

func (s *SystemStack) Select(tg *structs.TaskGroup, options *SelectOptions) *RankedNode {
	// Reset the binpack selector and context
	s.scoreNorm.Reset()
	s.ctx.Reset()
	start := time.Now()

	// Get the task groups constraints.
	tgConstr := taskGroupConstraints(tg)

	// Update the parameters of iterators
	s.taskGroupDriverKinds.SetDrivers(tgConstr.drivers)
	s.taskGroupDrivers.SetDrivers(tgConstr.drivers)
	s.taskGroupConstraint.SetConstraints(tgConstr.constraints)
	s.taskGroupDeviceKinds.SetTaskGroup(tg)
	s.taskGroupDevices.SetTaskGroup(tg)
	s.taskGroupDeviceKinds.held = options.holdsDevices()
	s.taskGroupDevices.held = options.holdsDevices()
	s.taskGroupNode.group = tg.Name
	s.taskGroupNode.inPlace, s.wrappedChecks.inPlace = options.inPlace(), options.inPlace()
	met := options.metOnVMs()
	s.jobConstraint.met, s.taskGroupConstraint.met = met, met
	s.wrappedChecks.jobHeld = s.jobConstraint.leavesOut()
	s.wrappedChecks.held = options.holdsDevices() && s.taskGroupDevices.requiresDevices || s.taskGroupConstraint.leavesOut()
	s.taskGroupHostVolumes.SetVolumes(options.AllocName, tg.Volumes)
	s.taskGroupCSIVolumes.SetVolumes(options.AllocName, tg.Volumes)
	s.taskGroupCSIVolumes.update = options.Update
	if len(tg.Networks) > 0 {
		s.taskGroupNetwork.SetNetwork(tg.Networks[0])
	} else {
		// clean room bugfix: a group without a network kept the network
		// mode and ports of the previous group placed with this stack.
		s.taskGroupNetwork.SetNetwork(nil)
	}
	s.taskGroupNetPolicy.SetTaskGroup(tg)
	s.wrappedChecks.SetTaskGroup(tg.Name)
	s.distinctPropertyConstraint.SetTaskGroup(tg)
	s.binPack.SetTaskGroup(tg)
	s.binPack.update = nil
	if options != nil {
		s.binPack.update = options.Update
	}

	if contextual, ok := s.quota.(ContextualIterator); ok {
		contextual.SetTaskGroup(tg)
	}

	// Get the next option that satisfies the constraints.
	option := s.scoreNorm.Next()

	// Store the compute time
	s.ctx.Metrics().AllocationTime = time.Since(start)
	return option
}

// NewGenericStack constructs a stack used for selecting service placements
func NewGenericStack(batch bool, ctx Context) *GenericStack {
	// Create a new stack
	s := &GenericStack{
		batch: batch,
		ctx:   ctx,
	}

	// Create the source iterator. We randomize the order we visit nodes
	// to reduce collisions between schedulers and to do a basic load
	// balancing across eligible nodes.
	s.source = NewRandomIterator(ctx, nil)

	// Attach the job constraints. The job is filled in later.
	s.jobConstraint = NewConstraintChecker(ctx, nil)

	// Filter on task group drivers first as they are faster
	s.taskGroupDriverKinds = NewDriverKindChecker(ctx, nil)
	s.taskGroupDrivers = NewDriverChecker(ctx, nil)

	// Filter on task group constraints second
	s.taskGroupConstraint = NewConstraintChecker(ctx, nil)

	// Filter on task group devices
	s.taskGroupDeviceKinds = NewDeviceKindChecker(ctx)
	s.taskGroupDevices = NewDeviceChecker(ctx)

	// Filter on task group host volumes
	s.taskGroupHostVolumes = NewHostVolumeChecker(ctx)

	// Filter on available, healthy CSI plugins
	s.taskGroupCSIVolumes = NewCSIVolumeChecker(ctx)

	// Filter on available client networks
	s.taskGroupNetwork = NewNetworkChecker(ctx)

	// The checks of what a node has for itself, not with its class
	s.taskGroupNode = NewNodeChecker(ctx, s.taskGroupDrivers, s.taskGroupNetwork, s.taskGroupDevices)

	// Filter on nodes that can enforce the required network policies
	s.taskGroupNetPolicy = NewNetworkPolicyChecker(ctx)

	// Create the feasibility wrapper which wraps all feasibility checks in
	// which feasibility checking can be skipped if the computed node class has
	// previously been marked as eligible or ineligible. Generally this will be
	// checks that only needs to examine the single node to determine feasibility.
	jobs := []FeasibilityChecker{s.jobConstraint}
	tgs := []FeasibilityChecker{
		s.taskGroupDriverKinds,
		s.taskGroupConstraint,
		s.taskGroupDeviceKinds,
		s.taskGroupNetPolicy,
	}
	avail := []FeasibilityChecker{
		s.taskGroupNode,
		s.taskGroupHostVolumes,
		s.taskGroupCSIVolumes,
	}
	s.wrappedChecks = NewFeasibilityWrapper(ctx, s.source, jobs, tgs, avail)

	// Filter on distinct host constraints.
	s.distinctHostsConstraint = NewDistinctHostsIterator(ctx, s.wrappedChecks)

	// Filter on distinct property constraints.
	s.distinctPropertyConstraint = NewDistinctPropertyIterator(ctx, s.distinctHostsConstraint)

	// Filter on the required colocate and separate rules.
	s.allocAffinityTracker = newAllocAffinityTracker(ctx)
	s.allocAffinityConstraint = NewAllocAffinityFeasibilityIterator(ctx, s.distinctPropertyConstraint, s.allocAffinityTracker)

	// Create the quota iterator to determine if placements would result in
	// the quota attached to the namespace of the job to go over.
	// Note: the quota iterator must be the last feasibility iterator before
	// we upgrade to ranking, or our quota usage will include ineligible
	// nodes!
	s.quota = NewQuotaIterator(ctx, s.allocAffinityConstraint)

	// Upgrade from feasible to rank iterator
	rankSource := NewFeasibleRankIterator(ctx, s.quota)

	// Apply the bin packing, this depends on the resources needed
	// by a particular task group.
	s.binPack = NewBinPackIterator(ctx, rankSource, false, 0)
	s.binPack.allocAffinity = s.allocAffinityTracker

	// Apply the job anti-affinity iterator. This is to avoid placing
	// multiple allocations on the same node for this job.
	s.jobAntiAff = NewJobAntiAffinityIterator(ctx, s.binPack, "")

	// Apply node rescheduling penalty. This tries to avoid placing on a
	// node where the allocation failed previously
	s.nodeReschedulingPenalty = NewNodeReschedulingPenaltyIterator(ctx, s.jobAntiAff)

	// Apply scores based on affinity block
	s.nodeAffinity = NewNodeAffinityIterator(ctx, s.nodeReschedulingPenalty)

	// Apply scores based on the preferred colocate and separate rules
	s.allocAffinity = NewAllocAffinityRankIterator(ctx, s.nodeAffinity, s.allocAffinityTracker)

	// Apply scores based on spread block
	s.spread = NewSpreadIterator(ctx, s.allocAffinity)

	// Add the preemption options scoring iterator
	preemptionScorer := NewPreemptionScoringIterator(ctx, s.spread)

	// Normalizes scores by averaging them across various scorers
	s.scoreNorm = NewScoreNormalizationIterator(ctx, preemptionScorer)

	// Apply a limit function. This is to avoid scanning *every* possible node.
	s.limit = NewLimitIterator(ctx, s.scoreNorm, 2, skipScoreThreshold, maxSkip)

	// Select the node with the maximum score for placement
	s.maxScore = NewMaxScoreIterator(ctx, s.limit)
	return s
}

// taskGroupConstraints collects the constraints, drivers and resources required by each
// sub-task to aggregate the TaskGroup totals
func taskGroupConstraints(tg *structs.TaskGroup) tgConstrainTuple {
	c := tgConstrainTuple{
		constraints: make([]*structs.Constraint, 0, len(tg.Constraints)),
		drivers:     make(map[string]struct{}),
	}

	c.constraints = append(c.constraints, tg.Constraints...)
	for _, task := range tg.Tasks {
		c.drivers[task.Driver] = struct{}{}
		c.constraints = append(c.constraints, task.Constraints...)
	}

	return c
}

// tgConstrainTuple is used to store the total constraints of a task group.
type tgConstrainTuple struct {
	// Holds the combined constraints of the task group and all it's sub-tasks.
	constraints []*structs.Constraint

	// The set of required drivers within the task group.
	drivers map[string]struct{}
}
