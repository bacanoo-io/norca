// Copyright (c) HashiCorp, Inc.
// Modifications Copyright (c) 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package scheduler

import (
	"maps"
	"regexp"
	"slices"

	"github.com/bacanoo-io/norca/norca/norca/structs"
	log "github.com/hashicorp/go-hclog"
	memdb "github.com/hashicorp/go-memdb"
)

// Context is used to track contextual information used for placement
type Context interface {
	// State is used to inspect the current global state
	State() State

	// Plan returns the current plan
	Plan() *structs.Plan

	// Logger provides a way to log
	Logger() log.Logger

	// Metrics returns the current metrics
	Metrics() *structs.AllocMetric

	// Reset is invoked after making a placement
	Reset()

	// ProposedAllocs returns the proposed allocations for a node which are
	// the existing allocations, removing evictions, and adding any planned
	// placements.
	ProposedAllocs(nodeID string) ([]*structs.Allocation, error)

	// RegexpCache is a cache of regular expressions. One that is not used,
	// because it does not compile or is too large, is in it as nil.
	RegexpCache() map[string]*regexp.Regexp

	// VersionConstraintCache is a cache of version constraints
	VersionConstraintCache() map[string]VerConstraints

	// SemverConstraintCache is a cache of semver constraints
	SemverConstraintCache() map[string]VerConstraints

	// Eligibility returns a tracker for node eligibility in the context of the
	// eval.
	Eligibility() *EvalEligibility

	// SendEvent provides best-effort delivery of scheduling and placement
	// events.
	SendEvent(event interface{})
}

// EvalCache is used to cache certain things during an evaluation
type EvalCache struct {
	reCache      map[string]*regexp.Regexp
	versionCache map[string]VerConstraints
	semverCache  map[string]VerConstraints
}

func (e *EvalCache) RegexpCache() map[string]*regexp.Regexp {
	if e.reCache == nil {
		e.reCache = make(map[string]*regexp.Regexp)
	}
	return e.reCache
}

func (e *EvalCache) VersionConstraintCache() map[string]VerConstraints {
	if e.versionCache == nil {
		e.versionCache = make(map[string]VerConstraints)
	}
	return e.versionCache
}

func (e *EvalCache) SemverConstraintCache() map[string]VerConstraints {
	if e.semverCache == nil {
		e.semverCache = make(map[string]VerConstraints)
	}
	return e.semverCache
}

// PortCollisionEvent is an event that can happen during scheduling when
// an unexpected port collision is detected.
type PortCollisionEvent struct {
	Reason      string
	Node        *structs.Node
	Allocations []*structs.Allocation

	// TODO: this is a large struct, but may be required to debug unexpected
	// port collisions. Re-evaluate its need in the future if the bug is fixed
	// or not caused by this field.
	NetIndex *structs.NetworkIndex
}

func (ev *PortCollisionEvent) Copy() *PortCollisionEvent {
	if ev == nil {
		return nil
	}
	c := new(PortCollisionEvent)
	*c = *ev
	c.Node = ev.Node.Copy()
	if len(ev.Allocations) > 0 {
		for i, a := range ev.Allocations {
			c.Allocations[i] = a.Copy()
		}

	}
	c.NetIndex = ev.NetIndex.Copy()
	return c
}

func (ev *PortCollisionEvent) Sanitize() *PortCollisionEvent {
	if ev == nil {
		return nil
	}
	clean := ev.Copy()

	clean.Node = ev.Node.Sanitize()
	clean.Node.Meta = make(map[string]string)

	for i, alloc := range ev.Allocations {
		clean.Allocations[i] = alloc.CopySkipJob()
		clean.Allocations[i].Job = nil
	}

	return clean
}

// EvalContext is a Context used during an Evaluation
type EvalContext struct {
	EvalCache
	eventsCh    chan<- interface{}
	state       State
	plan        *structs.Plan
	logger      log.Logger
	metrics     *structs.AllocMetric
	eligibility *EvalEligibility
}

// NewEvalContext constructs a new EvalContext
func NewEvalContext(eventsCh chan<- interface{}, s State, p *structs.Plan, log log.Logger) *EvalContext {
	ctx := &EvalContext{
		eventsCh: eventsCh,
		state:    s,
		plan:     p,
		logger:   log,
		metrics:  new(structs.AllocMetric),
	}
	return ctx
}

func (e *EvalContext) State() State {
	return e.state
}

func (e *EvalContext) Plan() *structs.Plan {
	return e.plan
}

func (e *EvalContext) Logger() log.Logger {
	return e.logger
}

func (e *EvalContext) Metrics() *structs.AllocMetric {
	return e.metrics
}

func (e *EvalContext) SetState(s State) {
	e.state = s
}

func (e *EvalContext) Reset() {
	e.metrics = new(structs.AllocMetric)
}

func (e *EvalContext) ProposedAllocs(nodeID string) ([]*structs.Allocation, error) {
	// Get the existing allocations that are non-terminal
	ws := memdb.NewWatchSet()
	proposed, err := e.state.AllocsByNode(ws, nodeID)
	if err != nil {
		return nil, err
	}

	// Determine the proposed allocation by first removing allocations
	// that are planned evictions and adding the new allocations.
	if update := e.plan.NodeUpdate[nodeID]; len(update) > 0 {
		proposed = structs.RemoveAllocs(proposed, update)
	}

	// Remove any allocs that are being preempted
	nodePreemptedAllocs := e.plan.NodePreemptions[nodeID]
	if len(nodePreemptedAllocs) > 0 {
		proposed = structs.RemoveAllocs(proposed, nodePreemptedAllocs)
	}

	// We create an index of the existing allocations so that if an inplace
	// update occurs, we do not double count and we override the old allocation.
	proposedIDs := make(map[string]*structs.Allocation, len(proposed))
	for _, alloc := range proposed {
		if alloc.ClientTerminalStatus() {
			continue
		}

		proposedIDs[alloc.ID] = alloc
	}
	for _, alloc := range e.plan.NodeAllocation[nodeID] {
		// (Norca) The plan updates also allocations that do not run any more: a
		// failed one gets the evaluation for its rescheduling.
		if alloc.ClientTerminalStatus() {
			delete(proposedIDs, alloc.ID)
			continue
		}
		proposedIDs[alloc.ID] = alloc
	}

	// Materialize the proposed slice
	proposed = make([]*structs.Allocation, 0, len(proposedIDs))
	for _, alloc := range proposedIDs {
		proposed = append(proposed, alloc)
	}

	return proposed, nil
}

func (e *EvalContext) Eligibility() *EvalEligibility {
	if e.eligibility == nil {
		e.eligibility = NewEvalEligibility()
	}

	return e.eligibility
}

func (e *EvalContext) SendEvent(event interface{}) {
	if e == nil || e.eventsCh == nil {
		return
	}

	select {
	case e.eventsCh <- event:
	default:
	}
}

type ComputedClassFeasibility byte

const (
	// EvalComputedClassUnknown is the initial state until the eligibility has
	// been explicitly marked to eligible/ineligible or escaped.
	EvalComputedClassUnknown ComputedClassFeasibility = iota

	// EvalComputedClassIneligible is used to mark the computed class as
	// ineligible for the evaluation.
	EvalComputedClassIneligible

	// EvalComputedClassIneligible is used to mark the computed class as
	// eligible for the evaluation.
	EvalComputedClassEligible

	// EvalComputedClassEscaped signals that computed class can not determine
	// eligibility because a constraint exists that is not captured by computed
	// node classes.
	EvalComputedClassEscaped
)

// EvalEligibility tracks eligibility of nodes by computed node class over the
// course of an evaluation.
type EvalEligibility struct {
	// classAnswers are those of the version of the job that is set.
	*classAnswers

	// versions are the answers for each version of the job that was set: a
	// replacement of an earlier version is placed by the constraints of that one.
	versions map[jobVersion]*classAnswers

	// failed are the versions of which a placement found no node.
	failed map[jobVersion]*classAnswers

	// quotaReached marks that the quota limit has been reached for the given
	// quota
	quotaReached string

	// nodesLeftOut marks that a placement was not tried on all nodes, for a
	// reason that has nothing to do with their class.
	nodesLeftOut bool
}

// jobVersion names a version of a job, also when the job was registered again.
type jobVersion struct {
	id                   structs.NamespacedID
	createIndex, version uint64
}

// classAnswers is what is known of the computed node classes for one version of a job.
type classAnswers struct {
	// jobEscaped marks whether constraints have escaped at the job level.
	jobEscaped bool

	// tgEscapedConstraints is a map of task groups to whether constraints have
	// escaped.
	tgEscapedConstraints map[string]bool

	// job tracks the eligibility at the job level per computed node class.
	job map[string]ComputedClassFeasibility

	// taskGroups tracks the eligibility at the task group level per computed
	// node class.
	taskGroups map[string]map[string]ComputedClassFeasibility

	// nodeShort tells by task group and computed node class whether all the
	// nodes seen of the class lacked something of their own that the group needs:
	// a healthy driver, a network or enough healthy devices. When the constraints
	// have escaped, no answer is that of a class, so it has all that the nodes
	// lacked, whether by their class or not.
	nodeShort map[string]map[string]bool

	// policyRefusals has why the nodes of a class cannot enforce a required network
	// policy that selects the task group. Of all that makes a class ineligible only
	// this can end without a change of the nodes.
	policyRefusals map[classOfGroup]string
}

// classOfGroup is a computed node class for a task group.
type classOfGroup struct{ group, class string }

func newClassAnswers() *classAnswers {
	return &classAnswers{
		tgEscapedConstraints: make(map[string]bool),
		job:                  make(map[string]ComputedClassFeasibility),
		taskGroups:           make(map[string]map[string]ComputedClassFeasibility),
		nodeShort:            make(map[string]map[string]bool),
		policyRefusals:       make(map[classOfGroup]string),
	}
}

// NewEvalEligibility returns an eligibility tracker for the context of an evaluation.
func NewEvalEligibility() *EvalEligibility {
	return &EvalEligibility{
		classAnswers: newClassAnswers(),
		versions:     make(map[jobVersion]*classAnswers),
		failed:       make(map[jobVersion]*classAnswers),
	}
}

// SetJob takes the job being evaluated and calculates the escaped constraints
// at the job and task group level. What is known of the node classes is that of
// this version of the job.
func (e *EvalEligibility) SetJob(job *structs.Job) {
	_, e.classAnswers = e.answersFor(job)
}

// SetFailed records that a placement of this version of the job found no node, or
// was not tried after such a one. The blocked evaluation waits for these versions.
func (e *EvalEligibility) SetFailed(job *structs.Job) {
	version, answers := e.answersFor(job)
	e.failed[version] = answers
}

// answersFor returns what is known of the node classes for the version of the job.
func (e *EvalEligibility) answersFor(job *structs.Job) (jobVersion, *classAnswers) {
	version := jobVersion{id: job.NamespacedID(), createIndex: job.CreateIndex, version: job.Version}
	if answers := e.versions[version]; answers != nil {
		return version, answers
	}
	answers := newClassAnswers()
	e.versions[version] = answers

	// Determine whether the job has escaped constraints.
	answers.jobEscaped = len(structs.EscapedConstraints(job.Constraints)) != 0

	// Determine the escaped constraints per task group.
	for _, tg := range job.TaskGroups {
		// The slice belongs to the stored job: append must not write into it
		constraints := slices.Clip(tg.Constraints)
		for _, task := range tg.Tasks {
			constraints = append(constraints, task.Constraints...)
		}

		answers.tgEscapedConstraints[tg.Name] = len(structs.EscapedConstraints(constraints)) != 0
	}
	return version, answers
}

// waiting returns the answers for the versions that the blocked evaluation is for:
// those with a failed placement, or all when none failed.
func (e *EvalEligibility) waiting() []*classAnswers {
	switch {
	case len(e.failed) > 0:
		return slices.Collect(maps.Values(e.failed))
	case len(e.versions) > 0:
		return slices.Collect(maps.Values(e.versions))
	}
	return []*classAnswers{e.classAnswers}
}

// HasEscaped returns whether any of the constraints of the versions that wait
// have escaped computed node classes.
func (e *EvalEligibility) HasEscaped() bool {
	return slices.ContainsFunc(e.waiting(), (*classAnswers).hasEscaped)
}

func (a *classAnswers) hasEscaped() bool {
	if a.jobEscaped {
		return true
	}

	for _, escaped := range a.tgEscapedConstraints {
		if escaped {
			return true
		}
	}

	return false
}

// GetClasses returns the tracked classes to their eligibility, across the job
// and task groups. A class is eligible when it is so for one of the versions that
// wait, and ineligible when it is so for all of them.
func (e *EvalEligibility) GetClasses() map[string]bool {
	elig := make(map[string]bool)
	ineligible := make(map[string]int)
	waiting := e.waiting()
	for _, answers := range waiting {
		for class, eligible := range answers.classes() {
			if eligible {
				elig[class] = true
			} else {
				ineligible[class]++
			}
		}
	}
	for class, versions := range ineligible {
		if versions == len(waiting) {
			elig[class] = false
		}
	}
	return elig
}

// classes returns the tracked classes to their eligibility, across the job and the
// task groups of one version.
func (a *classAnswers) classes() map[string]bool {
	elig := make(map[string]bool)

	// Go through the task groups.
	for _, classes := range a.taskGroups {
		for class, feas := range classes {
			switch feas {
			case EvalComputedClassEligible:
				elig[class] = true
			case EvalComputedClassIneligible:
				// Only mark as ineligible if it hasn't been marked before. This
				// prevents one task group marking a class as ineligible when it
				// is eligible on another task group.
				if _, ok := elig[class]; !ok {
					elig[class] = false
				}
			}
		}
	}

	// Go through the job.
	for class, feas := range a.job {
		switch feas {
		case EvalComputedClassEligible:
			// Only mark as eligible if it hasn't been marked before. This
			// prevents the job marking a class as eligible when it is ineligible
			// to all the task groups.
			if _, ok := elig[class]; !ok {
				elig[class] = true
			}
		case EvalComputedClassIneligible:
			elig[class] = false
		}
	}

	return elig
}

// SetNodeSuffices records whether a node of the class has for itself what the task
// group needs, in use or not: healthy drivers, networks and healthy devices, and what
// escaped constraints ask for.
func (e *EvalEligibility) SetNodeSuffices(suffices bool, tg, class string) {
	classes, ok := e.nodeShort[tg]
	if !ok {
		classes = make(map[string]bool)
		e.nodeShort[tg] = classes
	}
	if short, seen := classes[class]; !seen || short {
		classes[class] = !suffices
	}
}

// SetNodesLeftOut records that a placement was tried on a part of the nodes only.
func (e *EvalEligibility) SetNodesLeftOut() {
	e.nodesLeftOut = true
}

// DeviceShortClasses returns the eligible classes of which no node seen had enough
// healthy devices, or a healthy driver or network that is needed, for any of the
// task groups the class is eligible for. When constraints have escaped, it returns the
// classes of which no node seen could take a task group, whatever the node lacked.
func (e *EvalEligibility) DeviceShortClasses() []string {
	if e.nodesLeftOut {
		return nil
	}
	waiting := e.waiting()
	classes := e.GetClasses()
	if e.HasEscaped() {
		// An evaluation that escaped is woken for a class that is ineligible too
		for class := range classes {
			classes[class] = true
		}
		for _, answers := range waiting {
			for _, seen := range answers.nodeShort {
				for class := range seen {
					classes[class] = true
				}
			}
		}
	}
	var short []string
	for class, eligible := range classes {
		if eligible && !slices.ContainsFunc(waiting, func(a *classAnswers) bool { return a.mayFit(class) }) {
			short = append(short, class)
		}
	}
	slices.Sort(short)
	return short
}

// mayFit returns whether a node of the class may take a task group of this version
// without a change of the node, also when that is not known.
func (a *classAnswers) mayFit(class string) bool {
	if a.job[class] == EvalComputedClassIneligible {
		return false
	}
	known := false
	for tg, classes := range a.taskGroups {
		status, seen := classes[class]
		if status == EvalComputedClassEligible && !a.nodeShort[tg][class] {
			return true
		}
		known = known || seen
	}
	for tg, classes := range a.nodeShort {
		short, seen := classes[class]
		if seen && !short && a.tgEscapedConstraints[tg] {
			return true
		}
		known = known || seen
	}
	return !known
}

// JobStatus returns the eligibility status of the job.
func (e *EvalEligibility) JobStatus(class string) ComputedClassFeasibility {
	if e.jobEscaped {
		return EvalComputedClassEscaped
	}

	if status, ok := e.job[class]; ok {
		return status
	}
	return EvalComputedClassUnknown
}

// SetJobEligibility sets the eligibility status of the job for the computed
// node class.
func (e *EvalEligibility) SetJobEligibility(eligible bool, class string) {
	if eligible {
		e.job[class] = EvalComputedClassEligible
	} else {
		e.job[class] = EvalComputedClassIneligible
	}
}

// TaskGroupStatus returns the eligibility status of the task group.
func (e *EvalEligibility) TaskGroupStatus(tg, class string) ComputedClassFeasibility {
	if escaped, ok := e.tgEscapedConstraints[tg]; ok {
		if escaped {
			return EvalComputedClassEscaped
		}
	}

	if classes, ok := e.taskGroups[tg]; ok {
		if status, ok := classes[class]; ok {
			return status
		}
	}
	return EvalComputedClassUnknown
}

// SetTaskGroupEligibility sets the eligibility status of the task group for the
// computed node class.
func (e *EvalEligibility) SetTaskGroupEligibility(eligible bool, tg, class string) {
	var eligibility ComputedClassFeasibility
	if eligible {
		eligibility = EvalComputedClassEligible
	} else {
		eligibility = EvalComputedClassIneligible
	}

	if classes, ok := e.taskGroups[tg]; ok {
		classes[class] = eligibility
	} else {
		e.taskGroups[tg] = map[string]ComputedClassFeasibility{class: eligibility}
	}
}

// SetPolicyRefusal records that the class is ineligible for the task group because of a
// network policy.
func (e *EvalEligibility) SetPolicyRefusal(reason, tg, class string) {
	e.policyRefusals[classOfGroup{tg, class}] = reason
}

// PolicyRefusal returns the reason of SetPolicyRefusal, or "" when the class is ineligible for
// something else.
func (e *EvalEligibility) PolicyRefusal(tg, class string) string {
	return e.policyRefusals[classOfGroup{tg, class}]
}

// SetQuotaLimitReached marks that the quota limit has been reached for the
// given quota
func (e *EvalEligibility) SetQuotaLimitReached(quota string) {
	e.quotaReached = quota
}

// QuotaLimitReached returns the quota name if the quota limit has been reached.
func (e *EvalEligibility) QuotaLimitReached() string {
	return e.quotaReached
}
