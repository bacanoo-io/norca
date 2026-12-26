// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package rebalancer

import (
	"cmp"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"
	"time"

	"github.com/bacanoo-io/norca/norca/helper"
	"github.com/bacanoo-io/norca/norca/norca/structs"
	"github.com/bacanoo-io/norca/norca/scheduler"
	"github.com/hashicorp/go-hclog"
)

// PlanAllocMove checks whether one allocation can move, and chooses its target.
// The target is req.NodeID; the nodes of req.Datacenter when that is another
// datacenter; or the other nodes of its own datacenter. The caller checks that
// not both are set. Of several nodes the one with the highest score wins, then
// the lowest ID.
//
// The target returned is what the write has to check again
// (StateStore.EvictAlloc): the hint of the replacement and the job the plan saw.
// The hint is a node, but for a move to another datacenter, where the scheduler
// chooses the node. It is nil for a refusal, which is in the result: its kind,
// its text and, when req.Force would help, in Warnings all that it would have to
// accept and in Unchecked what the checks cannot know. An error is an unknown allocation
// (structs.IsErrUnknownAllocation) or node (ErrNodeNotFound), or a failed read.
//
// The operator named the allocation, so the settings of the rebalancer, the
// opt-in of the group and the protection of a node do not apply. The disruption
// budget is checked by the write.
//
// PlanAllocMove reads s, which must not change meanwhile, and nothing else.
func PlanAllocMove(logger hclog.Logger, s StateReader, req *structs.AllocMoveRequest) (*structs.AllocMoveResult, *structs.AllocMoveTarget, error) {
	m := &allocMove{b: newViewBuilder(s, nil, time.Time{}), req: req}
	if err := m.read(); err != nil {
		return nil, nil, err
	}
	refusal, err := m.plan(logger)
	if err != nil {
		return nil, nil, err
	}
	if refusal.Refused() {
		m.res.RefusalKind, m.res.Refusal = string(refusal.Kind), refusal.Reason
		return m.res, nil, nil
	}
	return m.res, &structs.AllocMoveTarget{
		NodeID:         m.res.HintNodeID,
		Datacenter:     m.res.HintDatacenter,
		JobCreateIndex: m.job.CreateIndex,
		JobModifyIndex: m.job.JobModifyIndex,
		JobVersion:     m.job.Version,
	}, nil
}

// allocMove is the work of one PlanAllocMove.
type allocMove struct {
	b   *viewBuilder
	req *structs.AllocMoveRequest

	// alloc is the allocation, and node the node it runs on, nil when that is
	// gone.
	alloc *structs.Allocation
	node  *structs.Node

	// asked is the node of the request, nil without one.
	asked *structs.Node

	// job is the current version of the job, nil when it is gone.
	job *structs.Job

	res *structs.AllocMoveResult
}

// read reads the allocation, its job and the nodes, and starts the result.
func (m *allocMove) read() error {
	var err error
	if m.alloc, err = m.allocByID(m.req.AllocID); err != nil {
		return err
	}
	if m.node, err = m.b.s.NodeByID(nil, m.alloc.NodeID); err != nil {
		return fmt.Errorf("rebalancer: reading node %s: %w", m.alloc.NodeID, err)
	}
	if m.job, err = m.b.job(m.alloc.Namespace, m.alloc.JobID); err != nil {
		return err
	}

	m.res = &structs.AllocMoveResult{
		AllocID: m.alloc.ID, Namespace: m.alloc.Namespace, JobID: m.alloc.JobID, Group: m.alloc.TaskGroup,
		NodeID: m.alloc.NodeID, NodeName: m.alloc.NodeName,
		TargetDatacenter: m.req.Datacenter,
		DryRun:           m.req.DryRun,
	}
	if m.node != nil {
		m.res.NodeName, m.res.Datacenter = m.node.Name, m.node.Datacenter
	}
	if m.req.NodeID != "" {
		if m.asked, err = m.nodeByID(m.req.NodeID); err != nil {
			return err
		}
		m.setTarget(m.asked)
	}
	return nil
}

// allocByID returns the allocation, or the error of an unknown one: also for a
// prefix of an ID, whose lookup would fail.
func (m *allocMove) allocByID(id string) (*structs.Allocation, error) {
	if !helper.IsUUID(id) {
		return nil, structs.NewErrUnknownAllocation(id)
	}
	a, err := m.b.s.AllocByID(nil, id)
	if err != nil {
		return nil, fmt.Errorf("rebalancer: reading allocation %s: %w", id, err)
	}
	if a == nil {
		return nil, structs.NewErrUnknownAllocation(id)
	}
	return a, nil
}

// nodeByID returns the node, or an error wrapping ErrNodeNotFound: also for a
// prefix of an ID, whose lookup would fail.
func (m *allocMove) nodeByID(id string) (*structs.Node, error) {
	if !helper.IsUUID(id) {
		return nil, &nodeNotFoundError{id: id}
	}
	n, err := m.b.s.NodeByID(nil, id)
	if err != nil {
		return nil, fmt.Errorf("rebalancer: reading node %s: %w", id, err)
	}
	if n == nil {
		return nil, &nodeNotFoundError{id: id}
	}
	return n, nil
}

// setTarget sets the target of the result.
func (m *allocMove) setTarget(n *structs.Node) {
	m.res.TargetNodeID, m.res.TargetNodeName, m.res.TargetDatacenter = n.ID, n.Name, n.Datacenter
}

// jobName is the job of the allocation in a text.
func (m *allocMove) jobName() string { return m.alloc.Namespace + "/" + m.alloc.JobID }

// plan runs the checks in their order, chooses the target and fills the result.
// The first refusal wins, but for those Force accepts: they come last, and the
// warnings have all of them.
func (m *allocMove) plan(logger hclog.Logger) (Refusal, error) {
	if refusal := m.unmovable(); refusal.Refused() {
		return refusal, nil
	}

	// The move writes its own hint over one that an earlier mark left, so the
	// checks must not see that one.
	alloc := *m.alloc
	alloc.DesiredTransition = structs.DesiredTransition{}
	check, placeErr := scheduler.NewPlacementSim(logger, m.b.s).Allocation(&alloc)
	if refusal, err := m.unplaceable(placeErr); refusal.Refused() || err != nil {
		return refusal, err
	}

	target, placement, refusal, err := m.choose(check)
	if refusal.Refused() || err != nil {
		return refusal, err
	}
	m.setTarget(target)
	if m.toDatacenter() {
		m.res.HintDatacenter = target.Datacenter
	} else {
		m.res.HintNodeID = target.ID
	}
	current, err := check.Current()
	if err != nil {
		return Refusal{}, fmt.Errorf("rebalancer: scoring allocation %s on its node: %w", m.alloc.ID, err)
	}
	if current.Feasible {
		m.res.Scored = true
		m.res.ScoreBefore, m.res.ScoreAfter = current.Preference(), placement.Preference()
	}

	forceable := m.forceable()
	for _, r := range forceable {
		m.res.Warnings = append(m.res.Warnings, r.Reason)
	}
	if m.res.Unchecked, err = m.uncheckedTopologies(); err != nil {
		return Refusal{}, err
	}
	if len(forceable) > 0 && !m.req.Force {
		return forceable[0], nil
	}
	m.res.Forced = len(forceable) > 0
	return Refusal{}, nil
}

// unmovable returns the refusal of an allocation that does not run, that moves
// already, that may run without the servers knowing it, or whose job runs on
// every node.
func (m *allocMove) unmovable() Refusal {
	const secondCopy = "a second copy of it could run"
	a := m.alloc
	switch {
	case a.TerminalStatus():
		return AllocNotRunning(a)
	case a.DesiredTransition.ShouldMigrate():
		return AllocAlreadyMoving(a)
	case a.ClientStatus == structs.AllocClientStatusUnknown:
		return Refusal{KindClientUnknown, "the client status of the allocation is unknown: " + secondCopy}
	case m.node == nil:
		return Refusal{KindClientUnknown, fmt.Sprintf("node %s of the allocation is gone: %s", a.NodeID, secondCopy)}
	case m.node.Status == structs.NodeStatusDown || m.node.Status == structs.NodeStatusDisconnected:
		return Refusal{KindClientUnknown, fmt.Sprintf("node %s of the allocation is %s: %s", a.NodeID, m.node.Status, secondCopy)}
	case a.Job != nil && (a.Job.Type == structs.JobTypeSystem || a.Job.Type == structs.JobTypeSysBatch):
		return Refusal{KindJobType, fmt.Sprintf("job %s is a %s job, which runs on every node that fits it", m.jobName(), a.Job.Type)}
	}
	return Refusal{}
}

// AllocNotRunning is the refusal of the move of an allocation that is terminal.
func AllocNotRunning(a *structs.Allocation) Refusal {
	return Refusal{KindNotRunning, fmt.Sprintf("the allocation does not run: its client status is %s and its desired status is %s",
		a.ClientStatus, a.DesiredStatus)}
}

// AllocAlreadyMoving is the refusal of the move of an allocation that is marked
// to migrate. The mark stays when its evaluation is lost, and only a stop writes
// a new one, so the text names it.
func AllocAlreadyMoving(a *structs.Allocation) Refusal {
	return Refusal{KindAlreadyMoving, fmt.Sprintf(
		`the allocation is being moved already; if it does not stop, "norca alloc stop %s" starts its evaluation again`, a.ID)}
}

// unplaceable returns the refusal of an allocation whose replacement the
// scheduler would not place, or not with the current version of the job yet.
// placeErr is the error of the checks of the scheduler, which is returned when it
// is a failure.
func (m *allocMove) unplaceable(placeErr error) (Refusal, error) {
	notCurrent := errors.Is(placeErr, scheduler.ErrNotCurrentVersion)
	switch {
	case errors.Is(placeErr, scheduler.ErrNoPlacement):
		return Refusal{KindNoPlacement, fmt.Sprintf(
			"job %s places no replacement of the allocation: the job is stopped or gone, or group %s is gone or has a count of 0",
			m.jobName(), m.alloc.TaskGroup)}, nil
	case placeErr != nil && !notCurrent:
		return Refusal{}, fmt.Errorf("rebalancer: simulating the move of allocation %s: %w", m.alloc.ID, placeErr)
	}

	d, err := m.b.deployment(m.alloc.Namespace, m.alloc.JobID)
	if err != nil {
		return Refusal{}, err
	}
	switch {
	case d != nil && d.Active():
		return Refusal{KindDeployment, fmt.Sprintf("deployment %s of job %s is %s", d.ID, m.jobName(), d.Status)}, nil
	case notCurrent:
		return Refusal{KindDeployment, fmt.Sprintf(
			"job %s does not place its version %d yet: it has canaries that are not promoted, waits for approval, or its rollout failed",
			m.jobName(), m.job.Version)}, nil
	}

	id, err := m.b.blockedGroup(m.alloc.Namespace, m.alloc.JobID, m.alloc.TaskGroup)
	if err != nil {
		return Refusal{}, err
	}
	if id != "" {
		return Refusal{KindBlockedGroup, fmt.Sprintf(
			"evaluation %s is blocked for group %s of job %s: the scheduler would stop the allocation and not try its replacement",
			id, m.alloc.TaskGroup, m.jobName())}, nil
	}
	return Refusal{}, nil
}

// blockedGroups returns the groups of the job that a blocked evaluation could not
// place when it was created, with the ID of the newest such evaluation. They may
// have all their allocations since: an evaluation that places some of its groups
// and is blocked for the others keeps the groups it had at first
// (viewBuilder.blockedGroup).
func blockedGroups(s StateReader, namespace, jobID string) (map[string]string, error) {
	evals, err := s.EvalsByJob(nil, namespace, jobID)
	if err != nil {
		return nil, fmt.Errorf("rebalancer: reading the evaluations of job %s/%s: %w", namespace, jobID, err)
	}
	newest := map[string]*structs.Evaluation{}
	for _, e := range evals {
		if e.Status != structs.EvalStatusBlocked {
			continue
		}
		for group := range e.FailedTGAllocs {
			if last := newest[group]; last == nil ||
				cmp.Or(cmp.Compare(e.CreateIndex, last.CreateIndex), strings.Compare(e.ID, last.ID)) > 0 {
				newest[group] = e
			}
		}
	}
	groups := make(map[string]string, len(newest))
	for group, e := range newest {
		groups[group] = e.ID
	}
	return groups, nil
}

// toDatacenter returns whether the request sends the allocation to another
// datacenter, whose node the scheduler chooses.
func (m *allocMove) toDatacenter() bool {
	return m.req.Datacenter != "" && m.req.Datacenter != m.node.Datacenter
}

// choose returns the node the allocation moves to with its placement, or why
// there is none.
func (m *allocMove) choose(check *scheduler.PlacementCheck) (*structs.Node, scheduler.Placement, Refusal, error) {
	none := func(kind SkipKind, format string, args ...any) (*structs.Node, scheduler.Placement, Refusal, error) {
		return nil, scheduler.Placement{}, Refusal{kind, fmt.Sprintf(format, args...)}, nil
	}
	if m.asked != nil {
		if m.asked.ID == m.node.ID {
			return none(KindSameNode, "the allocation runs on node %s already", m.node.Name)
		}
		p := check.On(m.asked)
		if !p.Feasible {
			return none(KindNoFit, "the allocation does not fit node %s: %s", m.asked.Name, p.Reason)
		}
		return m.asked, p, Refusal{}, nil
	}

	nodes, err := m.b.readNodes()
	if err != nil {
		return nil, scheduler.Placement{}, Refusal{}, err
	}
	datacenter := cmp.Or(m.req.Datacenter, m.node.Datacenter)
	reasons := map[string]int{}
	var best *structs.Node
	var bestPlacement scheduler.Placement
	for _, n := range nodes {
		if n.Datacenter != datacenter || n.ID == m.node.ID {
			continue
		}
		p := check.On(n)
		switch {
		case !p.Feasible:
			reasons[p.Reason]++
		case best == nil || p.Score > bestPlacement.Score+scoreEpsilon:
			best, bestPlacement = n, p
		}
	}
	if best == nil {
		which := "no other node"
		if m.toDatacenter() {
			which = "no node"
		}
		return none(KindNoFit, "the allocation fits %s of datacenter %s: %s", which, datacenter, noFitDetail(reasons))
	}
	return best, bestPlacement, Refusal{}, nil
}

// forceable returns the refusals that Force accepts: what the move would lose or
// change although it is possible.
func (m *allocMove) forceable() []Refusal {
	running := m.alloc.Job
	if running == nil {
		// Not reached: the state stores an allocation with its job.
		running = m.job
	}
	var out []Refusal
	registeredAgain := running.CreateIndex != m.job.CreateIndex
	if registeredAgain || running.Version != m.job.Version {
		earlier := ""
		if registeredAgain {
			earlier = "an earlier registration of "
		}
		out = append(out, Refusal{KindVersionChange, fmt.Sprintf(
			"the allocation runs version %d of %sjob %s, and its replacement would run version %d",
			running.Version, earlier, m.jobName(), m.job.Version)})
	}
	if pins := running.LookupTaskGroup(m.alloc.TaskGroup).RebalancePins(); len(pins) > 0 {
		out = append(out, Refusal{KindDataLoss, fmt.Sprintf(
			"the data of the allocation stays on node %s: the group has %s", m.node.Name, strings.Join(pins, " and "))})
	}
	if running.Type == structs.JobTypeBatch {
		what := ": the replacement starts over"
		if m.alloc.HasWorkOf(m.job) && m.job.LookupTaskGroup(m.alloc.TaskGroup).ReschedulePolicy.HoldsInterrupted() {
			what = " that does not do interrupted work again: the move ends the work, and nothing takes its place"
		}
		out = append(out, Refusal{KindBatchRestart, fmt.Sprintf("job %s is a batch job%s", m.jobName(), what)})
	}
	return out
}

// uncheckedTopologies returns a text for every CSI volume of the replacement whose
// topology the scheduler does not know.
func (m *allocMove) uncheckedTopologies() ([]string, error) {
	var out []string
	volumes := m.job.LookupTaskGroup(m.alloc.TaskGroup).Volumes
	for _, name := range slices.Sorted(maps.Keys(volumes)) {
		vol, err := m.b.csiVolume(m.alloc, volumes[name])
		if err != nil {
			return nil, err
		}
		if vol != nil && requestedTopologyOnly(vol) {
			out = append(out, fmt.Sprintf("CSI volume %s has requested topologies only: "+
				"the checks cannot tell whether the target can reach it", vol.ID))
		}
	}
	return out, nil
}
