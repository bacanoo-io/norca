// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package structs

import (
	"errors"
	"fmt"
	"strings"
	"time"
)

const (
	// RebalanceScopeDatacenter narrows the replacements of a group to the
	// datacenter of the drained node.
	RebalanceScopeDatacenter = "datacenter"

	// RebalanceScopeRegion lets the replacements go anywhere in the region.
	RebalanceScopeRegion = "region"
)

// RebalancerAccessorID is the identity the rebalancer acts as.
const RebalancerAccessorID = "rebalancer"

// SelfDrainAccessorPrefix starts the accessor of a node's own drain
// (SelfDrainAccessor).
const SelfDrainAccessorPrefix = "node:"

// SelfDrainAccessor returns the accessor that marks the drain of the node
// nodeID as its own (drain_on_shutdown): "node:<node ID>". Node.UpdateDrain
// sets it when the request carries the secret of the drained node, with
// ACLs on and off; no caller can set it, and any other update of the drain
// replaces it.
func SelfDrainAccessor(nodeID string) string {
	return SelfDrainAccessorPrefix + nodeID
}

// LastDrainIsSelf returns whether the last drain of n is the node's own
// drain: its accessor is the mark of n (SelfDrainAccessor), not the mark of
// another node and not the bare node ID.
func (n *Node) LastDrainIsSelf() bool {
	return n.LastDrain != nil && n.LastDrain.AccessorID == SelfDrainAccessor(n.ID)
}

// LastDrainBlockedWork returns the blocked work (rebalancer.BlockedWork.Key) that
// the rebalancer drained n for last, "" for none, and when that drain started. It
// is that of the last drain, or, when that is the node's own, of the counted drain
// before it.
func (n *Node) LastDrainBlockedWork() (string, time.Time) {
	switch {
	case n.RebalanceOwnsLastDrain():
		return n.LastDrain.Meta[DrainMetaRebalanceBlockedWork], n.LastDrain.StartedAt
	case n.LastDrainIsSelf():
		return n.LastDrain.CountedBlockedWork, n.LastDrain.CountedStartedAt
	}
	return "", time.Time{}
}

// SelfDrainMarkApplies returns whether a drain update by n itself (with its
// secret) gets the mark of its own drain: only while n does not drain, or
// drains under its own mark. An update of the node on a drain of the
// rebalancer or of an operator carries what it carried before the mark (the
// bare node ID with ACLs on), so that drain keeps counting for the
// cooldown. Node.UpdateDrain checks it on its snapshot, and the state store
// again at the apply.
func (n *Node) SelfDrainMarkApplies() bool {
	return n.DrainStrategy == nil || n.LastDrainIsSelf()
}

// ErrRebalanceDrainChanged refuses a start or a cancel of a drain by the
// rebalancer, or its restore of the eligibility, when the node changed since
// the rebalancer read it: a start applies only to an eligible, unprotected
// node that is not draining, a cancel only to a node that still drains under
// the rebalancer's drain, and a restore only as CheckRebalanceRestore allows.
var ErrRebalanceDrainChanged = errors.New("the drain of the node changed since the rebalancer read it")

// IsErrRebalanceDrainChanged returns whether err is, or carries the text
// of, ErrRebalanceDrainChanged; an error that crossed an RPC keeps only its
// text.
func IsErrRebalanceDrainChanged(err error) bool {
	return err != nil && (errors.Is(err, ErrRebalanceDrainChanged) ||
		strings.Contains(err.Error(), ErrRebalanceDrainChanged.Error()))
}

// CheckRebalanceDrainUpdate returns ErrRebalanceDrainChanged unless a drain
// update by the rebalancer applies to n as it is: a start (start true) only
// when n is eligible, not protected and not draining, as the pass plans
// only such nodes; a cancel only while n drains under the rebalancer's
// drain.
func (n *Node) CheckRebalanceDrainUpdate(start bool) error {
	if start {
		if n.DrainStrategy != nil || n.SchedulingEligibility != NodeSchedulingEligible ||
			n.Meta[NodeMetaRebalanceProtect] == "true" {
			return ErrRebalanceDrainChanged
		}
		return nil
	}
	if n.DrainStrategy == nil || n.LastDrain == nil || n.LastDrain.AccessorID != RebalancerAccessorID {
		return ErrRebalanceDrainChanged
	}
	return nil
}

// The messages of the node events of a drain that the rebalancer reads to
// know whether the node events still reach back to the start of its drain.
const (
	// NodeDrainEventDrainSet is the message of the node event of the start
	// of a drain.
	NodeDrainEventDrainSet = "Node drain strategy set"

	// NodeDrainEventComplete is the message of the node event of a drain
	// that is finished.
	NodeDrainEventComplete = "Node drain complete"
)

// NodeDrainEventWaiting is the message of the node event of a drain that keeps
// the CSI plugins of the node until its volumes are released.
const NodeDrainEventWaiting = "Node drain waits for volumes to be released"

// The reasons of RebalanceRestoreBlock.
const (
	RebalanceRestoreReasonOperator     = "not restored: the eligibility of the node changed since its rebalance drain started"
	RebalanceRestoreReasonNoCompletion = "not restored: the node events no longer cover its rebalance drain from its start to its completion"
)

// RebalanceOwnsLastDrain returns whether the last drain of n is the
// rebalancer's: it carries the rebalancer's accessor and its meta mark.
func (n *Node) RebalanceOwnsLastDrain() bool {
	return n.LastDrain != nil && n.LastDrain.AccessorID == RebalancerAccessorID &&
		n.LastDrain.Meta[DrainMetaRebalance] == "true"
}

// RebalanceRestorePending returns whether n waits for the rebalancer to make
// it eligible again: it does not drain, it is ineligible, and its last drain
// is the rebalancer's and completed.
func (n *Node) RebalanceRestorePending() bool {
	return n.DrainStrategy == nil && n.SchedulingEligibility == NodeSchedulingIneligible &&
		n.RebalanceOwnsLastDrain() && n.LastDrain.Status == DrainStatusComplete
}

// RebalanceRestoreBlock returns why the node of a completed rebalance drain
// is not made eligible, "" when it is: the node events since the drain
// started must hold its start, its completion and no change of eligibility.
// The node keeps only its last events and drops the oldest first, so while
// the start of the drain is kept, every later event is kept too: an
// operator's change of eligibility during the drain cannot be dropped while
// the completion stays. LastDrain.StartedAt is truncated to the second, so a
// change in the second the drain started blocks the restore too.
func (n *Node) RebalanceRestoreBlock() string {
	started := n.LastDrain.StartedAt
	set, completed := false, false
	for _, e := range n.Events {
		if e == nil || e.Timestamp.Before(started) {
			continue
		}
		switch {
		case e.Subsystem == NodeEventSubsystemCluster &&
			(e.Message == NodeEligibilityEventEligible || e.Message == NodeEligibilityEventIneligible):
			return RebalanceRestoreReasonOperator
		case e.Subsystem == NodeEventSubsystemDrain && e.Message == NodeDrainEventDrainSet:
			set = true
		case e.Subsystem == NodeEventSubsystemDrain && e.Message == NodeDrainEventComplete:
			completed = true
		}
	}
	if !set || !completed {
		return RebalanceRestoreReasonNoCompletion
	}
	return ""
}

// CheckRebalanceRestore returns ErrRebalanceDrainChanged unless the
// rebalancer may make n eligible again after its drain: n waits for it
// (RebalanceRestorePending) and RebalanceRestoreBlock gives no reason. It
// reads only n, so Node.UpdateEligibility checks it on the leader's snapshot
// and the state store again at the apply, with the node as it is then.
func (n *Node) CheckRebalanceRestore() error {
	if !n.RebalanceRestorePending() {
		return ErrRebalanceDrainChanged
	}
	if reason := n.RebalanceRestoreBlock(); reason != "" {
		return fmt.Errorf("%s: %w", reason, ErrRebalanceDrainChanged)
	}
	return nil
}

// IsReservedAccessorID returns whether id is the accessor of a built-in
// identity of the servers: the rebalancer, the built-in autoscaler, the
// leader and the anonymous token. No node may register with such an ID, so
// that no node takes the name of a built-in identity. A node that drains
// itself marks the drain node:<ID> (SelfDrainAccessor), not with its bare
// ID.
func IsReservedAccessorID(id string) bool {
	switch id {
	case RebalancerAccessorID, AutoscalerAccessorID, LeaderACLToken.AccessorID, AnonymousACLToken.AccessorID:
		return true
	}
	return false
}

// NodeMetaRebalanceProtect is the node meta key that keeps the rebalancer
// from draining a node ("true").
const NodeMetaRebalanceProtect = "norca.rebalance.protect"

// The keys of the meta of a drain the rebalancer starts.
const (
	DrainMetaRebalance              = "norca.rebalance"
	DrainMetaRebalanceReason        = "norca.rebalance.reason"
	DrainMetaRebalanceFragmentation = "norca.rebalance.fragmentation"
	DrainMetaRebalanceScope         = "norca.rebalance.scope"
	DrainMetaRebalanceCancelReason  = "norca.rebalance.cancel_reason"

	// DrainMetaRebalanceRequestedBy is the identity that asked for a manual
	// move; a drain of the loop has none.
	DrainMetaRebalanceRequestedBy = "norca.rebalance.requested_by"

	// DrainMetaRebalanceBlockedWork is the blocked work the drain was started
	// for: "<namespace>/<job>/<group>@<version>" (RebalancerPlan.BlockedWork).
	// The rebalancer reads it to start no second drain for the same work.
	DrainMetaRebalanceBlockedWork = "norca.rebalance.blocked_work"
)

// RebalanceRequesterAnonymous is the value of DrainMetaRebalanceRequestedBy
// for a request without an identity (ACLs off).
const RebalanceRequesterAnonymous = "anonymous"

// AllowsRebalance returns whether the group opted in to the rebalancer.
func (tg *TaskGroup) AllowsRebalance() bool {
	return tg != nil && tg.Migrate != nil && tg.Migrate.Rebalance
}

// RebalanceNarrowed returns whether the group narrows the scope of the
// rebalancer to the datacenter.
func (tg *TaskGroup) RebalanceNarrowed() bool {
	return tg != nil && tg.Migrate != nil && tg.Migrate.RebalanceScope == RebalanceScopeDatacenter
}

// AllowsRebalance returns whether j is a service job and its group allows
// rebalancing. It is false for a nil job or a missing group.
func (j *Job) AllowsRebalance(group string) bool {
	if j == nil || j.Type != JobTypeService {
		return false
	}

	return j.LookupTaskGroup(group).AllowsRebalance()
}

// RebalanceNarrowed returns whether the group of j narrows the scope. It is
// false for a nil job or a missing group.
func (j *Job) RebalanceNarrowed(group string) bool {
	if j == nil {
		return false
	}

	return j.LookupTaskGroup(group).RebalanceNarrowed()
}

// AllowsRebalance returns whether the version of the job the allocation runs
// allows rebalancing.
func (a *Allocation) AllowsRebalance() bool {
	return a.Job.AllowsRebalance(a.TaskGroup)
}

// RebalanceNarrowed returns whether the version the allocation runs or the
// current version of the job narrows the scope. current may be nil.
func (a *Allocation) RebalanceNarrowed(current *Job) bool {
	return a.Job.RebalanceNarrowed(a.TaskGroup) || current.RebalanceNarrowed(a.TaskGroup)
}

// RebalanceHintApplies is the one definition of the placement hint rule: the
// hint applies when the scope of the rebalancer is the datacenter, or when
// the job narrows it.
func RebalanceHintApplies(scope string, narrowed bool) bool {
	return scope == RebalanceScopeDatacenter || narrowed
}

// RebalanceDrainScope returns the scope of the drain of n when the drain
// belongs to the rebalancer, and "" otherwise: for a nil node, a node that
// is not draining, an operator drain, and a drain with ACLs off that the
// rebalancer did not start.
func (n *Node) RebalanceDrainScope() string {
	if n == nil || n.DrainStrategy == nil || n.LastDrain == nil ||
		n.LastDrain.AccessorID != RebalancerAccessorID {
		return ""
	}

	return n.LastDrain.Meta[DrainMetaRebalanceScope]
}

// MigrateHint returns the datacenter and the node of the placement hint, ""
// for a nil pointer.
func (d *DesiredTransition) MigrateHint() (datacenter, node string) {
	if d == nil {
		return "", ""
	}

	if d.MigrateDatacenter != nil {
		datacenter = *d.MigrateDatacenter
	}

	if d.MigrateNode != nil {
		node = *d.MigrateNode
	}

	return datacenter, node
}

// RebalancePins returns what keeps the rebalancer from moving the group, in
// this order: "host volumes" and "a sticky ephemeral disk that does not
// migrate". Both hold data that stays on the node. A sticky disk that
// migrates is no pin.
func (tg *TaskGroup) RebalancePins() []string {
	if tg == nil {
		return nil
	}

	var pins []string

	for _, v := range tg.Volumes {
		if v != nil && v.Type == VolumeTypeHost {
			pins = append(pins, "host volumes")
			break
		}
	}

	if d := tg.EphemeralDisk; d != nil && d.Sticky && !d.Migrate {
		pins = append(pins, "a sticky ephemeral disk that does not migrate")
	}

	return pins
}
