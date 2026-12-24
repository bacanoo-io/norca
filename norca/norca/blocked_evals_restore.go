// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package norca

import (
	"fmt"
	"slices"
	"sync"

	"github.com/bacanoo-io/norca/norca/norca/state"
	"github.com/bacanoo-io/norca/norca/norca/structs"
)

// missedWaits finds what happened to the things that restored evaluations wait for
// while no tracker was on. A tracker does not know what happened before it was on, so
// without this a wake-up around a change of the leader is lost. An evaluation that is
// older than the last change is tried once more when it blocks.
//
// The state does not always tell what changed: a volume that changed may have no free
// claim, and a new configuration may allow what the one before allowed. Nor does it tell
// what the tracker before this one tried since the evaluation was written. Such an
// evaluation is tried for nothing, once.
type missedWaits struct {
	state   *state.StateStore
	tracker *BlockedEvals

	// classes has a node of each class with nodes that can take work. All nodes of a
	// class have the same datacenter and node pool.
	classes map[string]*structs.Node

	// updated has the jobs with allocations that were updated in place, and lowered the
	// index of the last update by which running allocations got a lower priority, by that
	// priority. It is made of updated when the first evaluation asks.
	updated map[missedVersion]uint64
	lowered map[int]uint64

	// namespaces has the changes of the allocations of the namespaces that an
	// evaluation waits for. They are collected when the first one asks.
	namespaces map[string]*missedAllocs
}

// missedAllocs is what the allocations of a namespace tell about the changes that wake
// evaluations with a colocate or a separate rule.
type missedAllocs struct {
	// placed is the index of the last plan that placed or updated one that runs.
	placed uint64

	// updated is the index of the last update in place. The allocation does not have
	// the meta any more that a rule selected it by.
	updated uint64

	// ended has the allocations that ended, those of one group of a version of a job
	// together.
	ended map[missedGroup]*missedEnd
}

// missedVersion is a version of a job, with its priority.
type missedVersion struct {
	namespace, jobID string
	version          uint64
	priority         int
}

type missedGroup struct {
	jobID, group   string
	jobModifyIndex uint64
}

type missedEnd struct {
	index uint64   // of the last change of one of them
	pairs []string // of their meta, for AllocAffinitySelectorMatches
}

func newMissedWaits(state *state.StateStore, tracker *BlockedEvals) *missedWaits {
	return &missedWaits{state: state, tracker: tracker, classes: make(map[string]*structs.Node),
		updated: make(map[missedVersion]uint64), namespaces: make(map[string]*missedAllocs)}
}

// noteUnblocks tells the tracker when the nodes that can take work last changed, when an
// allocation last ended on them, and when the use or the limits of the quotas last
// changed. It has to be called before the first evaluation blocks.
func (m *missedWaits) noteUnblocks() error {
	nodes, err := m.state.Nodes(nil)
	if err != nil {
		return fmt.Errorf("looking up the nodes failed: %w", err)
	}
	changed := make(map[string]uint64)
	ready := make(map[string]string) // to the class
	for raw := nodes.Next(); raw != nil; raw = nodes.Next() {
		// One that cannot take work changes once more before it can.
		if node := raw.(*structs.Node); node.Ready() {
			ready[node.ID] = node.ComputedClass
			m.classes[node.ComputedClass] = node
			changed[node.ComputedClass] = max(changed[node.ComputedClass], node.ModifyIndex)
		}
	}

	allocs, err := m.state.Allocs(nil, state.SortDefault)
	if err != nil {
		return fmt.Errorf("looking up the allocations failed: %w", err)
	}
	freed := make(map[string]uint64)
	for raw := allocs.Next(); raw != nil; raw = allocs.Next() {
		alloc := raw.(*structs.Allocation)
		if !alloc.ClientTerminalStatus() {
			if job := alloc.Job; job != nil && alloc.CreateIndex < job.JobModifyIndex && !alloc.TerminalStatus() {
				key := missedVersion{alloc.Namespace, alloc.JobID, job.Version, job.Priority}
				m.updated[key] = max(m.updated[key], alloc.AllocModifyIndex)
			}
			continue
		}
		if class, ok := ready[alloc.NodeID]; ok {
			freed[class] = max(freed[class], alloc.ModifyIndex)
		}
	}

	usages, err := m.state.QuotaUsages(nil, state.SortDefault)
	if err != nil {
		return fmt.Errorf("looking up the use of the quotas failed: %w", err)
	}
	quotas := make(map[string]uint64)
	for raw := usages.Next(); raw != nil; raw = usages.Next() {
		usage := raw.(*structs.QuotaUsage)
		quotas[usage.Name] = usage.ModifyIndex
	}
	m.tracker.noteUnblocks(changed, freed, quotas)
	return nil
}

// concerns returns whether a change of a node class or of the quota of the evaluation, by
// its name, can make room for it. The tracker asks it with its lock held, so that a change is
// either in the state already or wakes the evaluation once it is tracked.
func (m *missedWaits) concerns(eval *structs.Evaluation) func(id string) bool {
	versions := sync.OnceValues(func() ([]*structs.Job, error) {
		return m.state.JobVersionsByID(nil, eval.Namespace, eval.JobID)
	})
	return func(id string) bool {
		if id == eval.QuotaLimitReached {
			return m.quotaHasRoom(eval)
		}
		node := m.classes[id]
		if _, known := eval.ClassEligibility[id]; known || node == nil {
			return true
		}
		// The evaluation did not see the class: it is new, or out of reach.
		jobs, err := versions()
		return err != nil || len(jobs) == 0 || slices.ContainsFunc(jobs, func(job *structs.Job) bool {
			return node.IsInPool(job.NodePool) && node.IsInAnyDC(job.Datacenters)
		})
	}
}

// quotaHasRoom returns whether the quota that stopped the evaluation has room for one of
// its task groups now, or whether that is not known.
func (m *missedWaits) quotaHasRoom(eval *structs.Evaluation) bool {
	spec, err := m.state.QuotaForNamespace(nil, eval.Namespace)
	if err != nil || spec == nil || spec.Name != eval.QuotaLimitReached {
		return true
	}
	region := m.state.Config().Region
	limit := spec.LimitForRegion(region)
	usage, err := m.state.QuotaUsageByName(nil, spec.Name)
	if err != nil || limit == nil {
		return true
	}
	var used structs.QuotaResources
	if entry := usage.RegionUsage(region); entry != nil {
		used = entry.UsageResources()
	}

	// An allocation that takes the place of another one needs less than its size.
	allocs, err := m.state.AllocsByJob(nil, eval.Namespace, eval.JobID, true)
	if err != nil || slices.ContainsFunc(allocs, func(a *structs.Allocation) bool { return !a.TerminalStatus() }) {
		return true
	}
	versions, err := m.state.JobVersionsByID(nil, eval.Namespace, eval.JobID)
	if err != nil || len(versions) == 0 {
		return true
	}
	known := false
	for group, metric := range eval.FailedTGAllocs {
		if metric == nil || len(metric.QuotaExhausted) == 0 {
			continue
		}
		known = true
		for _, job := range versions {
			// At least that much: reserved cores and memory_max may come on top.
			size := structs.TaskGroupQuotaResources(job.LookupTaskGroup(group), 0).WithMemoryOversubscription(false)
			if len(limit.CheckAdditional(used, size)) == 0 {
				return true
			}
		}
	}
	return !known
}

// note tells the tracker what else happened that the evaluation waits for. It has to be
// called before the evaluation blocks.
func (m *missedWaits) note(eval *structs.Evaluation) error {
	if quota := eval.QuotaLimitReached; quota != "" {
		ns, err := m.state.NamespaceByName(nil, eval.Namespace)
		if err != nil {
			return fmt.Errorf("looking up the namespace %q failed: %w", eval.Namespace, err)
		}
		if ns != nil && ns.Quota != quota {
			// It does not wait for the quota any more, which may be gone.
			m.tracker.noteUnblocks(nil, nil, map[string]uint64{quota: ns.ModifyIndex})
		}
	}
	for _, wait := range blockedWaits(eval) {
		index, err := m.lastChange(wait, eval)
		if err != nil {
			return fmt.Errorf("looking up the last change of the %s %q failed: %w", wait.kind, wait.name, err)
		}
		if index > eval.SnapshotIndex {
			m.tracker.noteWait(wait, index)
		}
	}
	return nil
}

// lastChange returns an index after the snapshot of the evaluation at which the thing
// happened, or a lower one when it did not happen since.
func (m *missedWaits) lastChange(wait blockedWait, eval *structs.Evaluation) (uint64, error) {
	switch wait.kind {
	case blockedWaitVolume:
		vol, err := m.state.CSIVolumeByID(nil, wait.scope, wait.name)
		if err != nil || vol == nil {
			return 0, err
		}
		return m.volumeChanged(vol)

	case blockedWaitVolumes:
		iter, err := m.state.CSIVolumesByIDPrefix(nil, wait.scope, wait.name+"[")
		if err != nil {
			return 0, err
		}
		var last uint64
		for raw := iter.Next(); raw != nil; raw = iter.Next() {
			vol := raw.(*structs.CSIVolume)
			if source, ok := perAllocSource(vol.ID); ok && source == wait.name {
				index, err := m.volumeChanged(vol)
				if err != nil {
					return 0, err
				}
				last = max(last, index)
			}
		}
		return last, nil

	case blockedWaitPreemption:
		index, config, err := m.state.SchedulerConfig()
		if err != nil || config == nil || !preemptionEnabled(config, wait.name) {
			return 0, err
		}
		lowered, err := m.loweredPriorities()
		if err != nil {
			return 0, err
		}
		for priority, at := range lowered {
			if eval.Priority-priority >= preemptionDelta {
				index = max(index, at)
			}
		}
		return index, nil

	case blockedWaitMemoryMax:
		return m.oversubscriptionEnded()

	case blockedWaitPolicy:
		// The state has no trace of a policy that is deleted but the index of its table.
		policies, err := m.state.Index(state.TableNetworkPolicies)
		if err != nil {
			return 0, err
		}
		admin, err := m.state.Index(state.TableAdminNetworkPolicies)
		return max(policies, admin), err

	case blockedWaitColocate:
		allocs, err := m.allocs(wait.scope)
		if err != nil {
			return 0, err
		}
		return allocs.placed, nil

	case blockedWaitSeparate:
		allocs, err := m.allocs(wait.scope)
		if err != nil {
			return 0, err
		}
		return allocs.updated, nil

	case blockedWaitSeparateRule:
		allocs, err := m.allocs(wait.scope)
		if err != nil {
			return 0, err
		}
		for _, end := range allocs.ended {
			if end.index > eval.SnapshotIndex && structs.AllocAffinitySelectorMatches(wait.name, end.pairs) {
				return end.index, nil
			}
		}
	}
	return 0, nil
}

// easierToPreempt returns whether the allocations of the group can be preempted by more jobs
// in the version after than in the one before.
func easierToPreempt(before, after *structs.Job, group string) bool {
	return before != nil && after != nil && (after.Priority < before.Priority ||
		!before.LookupTaskGroup(group).IsPreemptible() && after.LookupTaskGroup(group).IsPreemptible())
}

// loweredPriorities returns the index of the last update in place to a lower priority, or
// that ended the protection of a group (preemptible), by
// that priority. An update of a job whose priority was lowered in one of the versions that
// the state still has counts, whatever else the update changed.
func (m *missedWaits) loweredPriorities() (map[int]uint64, error) {
	if m.lowered != nil {
		return m.lowered, nil
	}
	lowered := make(map[int]uint64)
	for job, index := range m.updated {
		if index <= lowered[job.priority] {
			continue
		}
		versions, err := m.state.JobVersionsByID(nil, job.namespace, job.jobID)
		if err != nil {
			return nil, err
		}
		i := slices.IndexFunc(versions, func(j *structs.Job) bool { return j.Version == job.version })
		if slices.ContainsFunc(versions, func(before *structs.Job) bool {
			return before.Version < job.version && (before.Priority > job.priority ||
				i >= 0 && slices.ContainsFunc(before.TaskGroups, func(tg *structs.TaskGroup) bool {
					return easierToPreempt(before, versions[i], tg.Name)
				}))
		}) {
			lowered[job.priority] = index
		}
	}
	m.lowered = lowered
	return lowered, nil
}

// volumeChanged returns the index of the last change of the volume or of who is about to
// claim it, or of when its plugin got a healthy controller again, if it needs one.
func (m *missedWaits) volumeChanged(vol *structs.CSIVolume) (uint64, error) {
	last, err := volumeLastChange(m.state, vol)
	if err != nil {
		return 0, err
	}
	plug, err := m.state.CSIPluginByID(nil, vol.PluginID)
	if err != nil || plug == nil || !plug.ControllerRequired {
		return last, err
	}
	// With one that did not change since, the plugin took work all the time.
	var back uint64
	for nodeID, info := range plug.Controllers {
		if info == nil || !info.Healthy {
			continue
		}
		node, err := m.state.NodeByID(nil, nodeID)
		if err != nil {
			return 0, err
		}
		if node != nil && (back == 0 || node.ModifyIndex < back) {
			back = node.ModifyIndex
		}
	}
	return max(last, back), nil
}

// oversubscriptionEnded returns the index of the last change after which a node pool has
// no memory oversubscription.
func (m *missedWaits) oversubscriptionEnded() (uint64, error) {
	index, config, err := m.state.SchedulerConfig()
	if err != nil || config == nil {
		return 0, err
	}
	iter, err := m.state.NodePools(nil, state.SortDefault)
	if err != nil {
		return 0, err
	}
	var last uint64
	for raw := iter.Next(); raw != nil; raw = iter.Next() {
		if pool := raw.(*structs.NodePool); !structs.MemoryOversubscriptionEnabled(config, pool) {
			last = max(last, index, pool.ModifyIndex)
		}
	}
	return last, nil
}

// allocs returns the changes of the allocations of the namespace. It reads them once,
// however many evaluations wait.
func (m *missedWaits) allocs(namespace string) (*missedAllocs, error) {
	if out := m.namespaces[namespace]; out != nil {
		return out, nil
	}
	iter, err := m.state.AllocsByNamespace(nil, namespace)
	if err != nil {
		return nil, err
	}
	out := &missedAllocs{ended: make(map[missedGroup]*missedEnd)}
	for raw := iter.Next(); raw != nil; raw = iter.Next() {
		alloc := raw.(*structs.Allocation)
		var tg *structs.TaskGroup
		if alloc.Job != nil {
			tg = alloc.Job.LookupTaskGroup(alloc.TaskGroup)
		}
		switch {
		case !alloc.TerminalStatus():
			out.placed = max(out.placed, alloc.AllocModifyIndex)
			if alloc.Job != nil && alloc.CreateIndex < alloc.Job.JobModifyIndex {
				out.updated = max(out.updated, alloc.AllocModifyIndex)
			}
		case tg == nil:
			// Nobody knows which rules selected it: it counts for all of them.
			out.updated = max(out.updated, alloc.ModifyIndex)
		default:
			key := missedGroup{alloc.JobID, alloc.TaskGroup, alloc.Job.JobModifyIndex}
			end := out.ended[key]
			if end == nil {
				end = &missedEnd{pairs: structs.AllocAffinityPairs(alloc.Job.Meta, tg.Meta)}
				out.ended[key] = end
			}
			end.index = max(end.index, alloc.ModifyIndex)
		}
	}
	m.namespaces[namespace] = out
	return out, nil
}
