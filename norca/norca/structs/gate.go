// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package structs

import (
	"fmt"
	"slices"
)

// The approval gate (Norca): a job with gate { approval = true } holds every
// deployment of a submitted version in pending until an operator approves it
// (Deployment.Run) or rejects it (Deployment.Fail).

const (
	// DeploymentStatusDescriptionWaitingForApproval is the description of a
	// gated deployment that waits for approval.
	DeploymentStatusDescriptionWaitingForApproval = "Deployment is waiting for approval"

	// DeploymentStatusDescriptionRejected is the description of a gated
	// deployment that an operator rejected.
	DeploymentStatusDescriptionRejected = "Deployment rejected"

	// DeploymentGateApproved and DeploymentGateRejected are the decisions of
	// a gate; an empty decision is a gate that waits.
	DeploymentGateApproved = "approved"
	DeploymentGateRejected = "rejected"
)

// JobGate is the gate block of a job.
type JobGate struct {
	// Approval holds every deployment of a submitted version of the job in
	// pending until an operator approves or rejects it.
	Approval bool
}

// Copy returns a copy of the gate.
func (g *JobGate) Copy() *JobGate {
	if g == nil {
		return nil
	}
	c := *g
	return &c
}

// HasApprovalGate reports whether the job spec asks for the approval gate.
func (j *Job) HasApprovalGate() bool {
	return j != nil && j.Gate != nil && j.Gate.Approval
}

// validateGate checks that a job with the approval gate creates
// deployments: only the task groups of a service job with an update
// strategy do, so a gate on any other job would hold nothing, and a group
// without one would change without waiting. A gate without approval is no
// gate (review finding M10).
func (j *Job) validateGate() error {
	if !j.HasApprovalGate() {
		return nil
	}
	if j.Type != JobTypeService {
		return fmt.Errorf("gate: a %s job creates no deployments to hold; the gate is for service jobs", j.Type)
	}
	if tg := j.groupWithoutUpdate(); tg != "" {
		return fmt.Errorf("gate: task group %q has no update strategy with max_parallel above 0, so its changes would not wait for approval", tg)
	}
	return nil
}

// groupWithoutUpdate returns the name of a task group without an update
// strategy, empty when every group has one.
func (j *Job) groupWithoutUpdate() string {
	for _, tg := range j.TaskGroups {
		if tg != nil && tg.Update.IsEmpty() {
			return tg.Name
		}
	}
	return ""
}

// CheckGatedVersion checks that a version marked gated (Job.Gated) can wait
// for approval: every task group needs an update strategy, so that the
// version creates a deployment to hold. It matters for a version without
// the gate block whose previous version has it (review finding I3).
func (j *Job) CheckGatedVersion() error {
	if !j.Gated {
		return nil
	}
	if tg := j.groupWithoutUpdate(); tg != "" {
		return fmt.Errorf("this version of job %q waits for approval, as the job or its current version has gate { approval = true }; "+
			"every task group needs an update strategy with max_parallel above 0 so that its deployment waits, and task group %q has none", j.ID, tg)
	}
	return nil
}

// DeploymentGate is the approval gate of a deployment, set when the
// deployment was created for a gated version of its job.
type DeploymentGate struct {
	// WaitingSince is when the gated deployment was created (UnixNano).
	WaitingSince int64

	// Decision is empty while the gate waits, then DeploymentGateApproved
	// or DeploymentGateRejected.
	Decision string

	// DecidedBy is who decided: the accessor ID of the ACL token, or
	// "alloc:<allocation ID>" for a workload identity; empty with ACLs
	// disabled.
	DecidedBy string

	// DecidedAt is when the gate was decided (UnixNano).
	DecidedAt int64
}

// Copy returns a copy of the gate.
func (g *DeploymentGate) Copy() *DeploymentGate {
	if g == nil {
		return nil
	}
	c := *g
	return &c
}

// WaitsForApproval reports whether the deployment is a gated one that waits
// for approval: pending, with a gate.
func (d *Deployment) WaitsForApproval() bool {
	return d != nil && d.Status == DeploymentStatusPending && d.Gate != nil
}

// VersionBeforeGate returns the version of the job that runs while job, the current
// one, waits for its approval, as it is stored: with the counts that a scaling set
// since, and marked as stopped when the user stopped it. It is the newest older version
// that was not held at the gate itself, nil when no such version is stored any more. The
// versions that ran before it come with it. versions, deployments and allocs are those
// of the job, the versions with the newest first.
func VersionBeforeGate(job *Job, versions []*Job, deployments []*Deployment, allocs []*Allocation) (previous *Job, before []*Job) {
	// A gated version ran when it was approved, when it has an allocation (its
	// deployment may be gone), or when it had nothing to hold: it has no
	// deployment, and all its counts are 0.
	ran := make(map[uint64]bool)
	for _, v := range versions {
		ran[v.Version] = !slices.ContainsFunc(v.TaskGroups, func(tg *TaskGroup) bool { return tg.Count > 0 })
	}
	for _, d := range deployments {
		if d.JobCreateIndex == job.CreateIndex && d.Gate != nil {
			ran[d.JobVersion] = d.Gate.Decision == DeploymentGateApproved
		}
	}
	for _, alloc := range allocs {
		if alloc.Job != nil && alloc.Job.CreateIndex == job.CreateIndex {
			ran[alloc.Job.Version] = true
		}
	}
	for _, v := range versions {
		switch {
		case v.CreateIndex != job.CreateIndex || v.Version >= job.Version || v.Gated && !ran[v.Version] && !v.Stop:
		case previous == nil:
			previous = v
		default:
			before = append(before, v)
		}
	}
	return previous, before
}

// HeldAtGate returns whether the job, a current version, waits for its approval: its
// deployment does, or the first evaluation of the version, which creates that, did not
// run yet.
func (j *Job) HeldAtGate(deployments []*Deployment, allocs []*Allocation) bool {
	if !j.Gated || j.Stopped() {
		return false
	}
	var own *Deployment
	for _, d := range deployments {
		if d.JobCreateIndex == j.CreateIndex && d.JobVersion == j.Version && (own == nil || d.CreateIndex > own.CreateIndex) {
			own = d
		}
	}
	if own != nil {
		return own.WaitsForApproval()
	}
	// The deployment of a version that ran may be gone
	return !slices.ContainsFunc(allocs, func(a *Allocation) bool {
		return a.Job != nil && a.Job.CreateIndex == j.CreateIndex && a.Job.Version == j.Version
	})
}

// GroupRollout is what became of the version of a deployment in a task group. A later one
// goes before an earlier one when a version had several deployments.
type GroupRollout int

const (
	// RolloutNone: the deployment has nothing to do with the group.
	RolloutNone GroupRollout = iota

	// RolloutWaits: the version is not for all places of the group. Nobody promoted its
	// canaries or approved it, also when the deployment has ended since.
	RolloutWaits

	// RolloutFailed: the version was for all places, and the deployment failed.
	RolloutFailed

	// RolloutServes: the version is for all places. Its canaries are promoted, or it has none,
	// and the deployment did not fail.
	RolloutServes
)

// Rollout returns what became of the version of the deployment in the group. It is the one
// place that says which version serves a group: the newest one of RolloutServes. The places get
// that one while the current version waits, or has failed.
func (d *Deployment) Rollout(group string) GroupRollout {
	state := d.TaskGroups[group]
	switch {
	case state == nil && d.Gate == nil:
		return RolloutNone
	case state == nil, d.Gate != nil && d.Gate.Decision != DeploymentGateApproved, state.DesiredCanaries > 0 && !state.Promoted:
		return RolloutWaits
	case d.Status == DeploymentStatusFailed:
		return RolloutFailed
	}
	return RolloutServes
}

// Serves returns whether the version of the deployment runs the group for good.
func (d *Deployment) Serves(group string) bool {
	return d.Rollout(group) == RolloutServes
}

// VersionRollout returns what became of a version of job in the group, by all of its
// deployments. It is RolloutNone for a version without one.
func VersionRollout(job *Job, deployments []*Deployment, version uint64, group string) GroupRollout {
	rollout := RolloutNone
	for _, d := range deployments {
		if d.JobCreateIndex == job.CreateIndex && d.JobVersion == version {
			rollout = max(rollout, d.Rollout(group))
		}
	}
	return rollout
}

// PlacedVersions returns, for each group, the newest version older than job that an allocation
// of the group has which is not a canary. A version that is known not to serve does not count:
// one whose canaries are not promoted, which has such an allocation when it was updated in place,
// one that was not approved, or one whose rollout failed. It tells the version that serves a
// group when no deployment does (Deployment.Serves): it has no update block, or its deployment
// is collected.
func PlacedVersions(job *Job, deployments []*Deployment, allocs []*Allocation) map[string]*Job {
	type key struct {
		version uint64
		group   string
	}
	known := make(map[key]bool)
	newest := make(map[string]*Job, len(job.TaskGroups))
	for _, a := range allocs {
		if a.Job == nil || a.Job.CreateIndex != job.CreateIndex || a.Job.Version >= job.Version || a.DeploymentStatus.IsCanary() ||
			newest[a.TaskGroup] != nil && newest[a.TaskGroup].Version >= a.Job.Version {
			continue
		}
		k := key{a.Job.Version, a.TaskGroup}
		served, ok := known[k]
		if !ok {
			rollout := VersionRollout(job, deployments, k.version, k.group)
			served = rollout == RolloutNone || rollout == RolloutServes
			known[k] = served
		}
		if served {
			newest[a.TaskGroup] = a.Job
		}
	}
	return newest
}

// StableVersion returns the newest version older than job that is marked stable and has the group,
// nil when there is none. A successful deployment makes the mark, so it tells the version that
// served when neither the deployment nor an allocation is left. What a deployment says goes before
// that: a version that a revert or a scaling made has the mark of the one before from its start.
// versions are those of the job with the newest first.
func StableVersion(job *Job, versions []*Job, deployments []*Deployment, group string) *Job {
	for _, v := range versions {
		if v.CreateIndex != job.CreateIndex || v.Version >= job.Version || !v.Stable || v.Stop || v.Gated || v.LookupTaskGroup(group) == nil {
			continue
		}
		if rollout := VersionRollout(job, deployments, v.Version, group); rollout == RolloutNone || rollout == RolloutServes {
			return v
		}
	}
	return nil
}

// RunsOlderGroups returns whether the counts of an older version can hold while job is
// the current one: it can wait for its approval, or for the promotion of its canaries, and
// its rollout can fail.
func (j *Job) RunsOlderGroups() bool {
	return j.Gated || slices.ContainsFunc(j.TaskGroups, func(tg *TaskGroup) bool { return !tg.Update.IsEmpty() })
}

// withServingGroups returns job, a current version that does not wait for its approval,
// with the groups that serve now. Before the promotion of its canaries, and after its rollout
// failed, no more allocations are placed than the version that serves has (Deployment.Rollout),
// except what a scale up added. So such a group is that of the version that serves, with the
// scale up, and with the places that the current version has filled beyond that.
func withServingGroups(job *Job, versions []*Job, deployments []*Deployment, allocs []*Allocation) *Job {
	var latest *Deployment
	for _, d := range deployments {
		if d.JobCreateIndex == job.CreateIndex && d.JobVersion == job.Version && (latest == nil || d.CreateIndex > latest.CreateIndex) {
			latest = d
		}
	}
	if latest == nil {
		return job
	}

	serving := job
	for i, tg := range job.TaskGroups {
		switch latest.Rollout(tg.Name) {
		case RolloutWaits:
		case RolloutFailed:
			// It served by a deployment before, which may be collected
			if job.Stable || VersionRollout(job, deployments, job.Version, tg.Name) == RolloutServes {
				continue
			}
		default:
			continue
		}
		old := servingGroupBefore(job, versions, deployments, allocs, tg.Name)
		if old == nil {
			continue
		}
		count := old.Count
		if state := latest.TaskGroups[tg.Name]; state != nil {
			count += state.ScaleAdded
		}
		if count = max(count, filledPlaces(job, allocs, tg.Name)); count >= tg.Count {
			continue
		}
		if serving == job {
			c := *job
			c.TaskGroups = slices.Clone(job.TaskGroups)
			serving = &c
		}
		group := *old
		group.Count = count
		serving.TaskGroups[i] = &group
	}
	return serving
}

// servingGroupBefore returns the group in the newest version before job that served it, nil when
// none is known or when that version was stopped.
func servingGroupBefore(job *Job, versions []*Job, deployments []*Deployment, allocs []*Allocation, group string) *TaskGroup {
	previous, before := VersionBeforeGate(job, versions, deployments, allocs)
	if previous == nil {
		return nil
	}
	for _, v := range append([]*Job{previous}, before...) {
		switch VersionRollout(job, deployments, v.Version, group) {
		case RolloutWaits, RolloutFailed:
			continue
		}
		if v.Stop {
			return nil
		}
		return v.LookupTaskGroup(group)
	}
	return nil
}

// filledPlaces returns how many places of the group have an allocation, without those that are
// known not to work with job, the current version. One that starts elsewhere has its place.
func filledPlaces(job *Job, allocs []*Allocation, group string) int {
	filled := 0
	for _, a := range allocs {
		if a.TaskGroup != group || a.Job == nil || a.Job.CreateIndex != job.CreateIndex || !a.TakesPlace() ||
			a.Job.Version == job.Version && a.DeploymentStatus.IsUnhealthy() {
			continue
		}
		filled++
	}
	return filled
}

// TakesPlace returns whether the allocation takes one of the places of its group (Norca). A
// canary is beside them until its promotion, and one whose client is disconnected has a
// replacement.
func (a *Allocation) TakesPlace() bool {
	return !a.TerminalStatus() && !a.DeploymentStatus.IsCanary() && a.ClientStatus != AllocClientStatusUnknown
}

// RunningVersion returns the version of the job whose groups and counts hold now: job,
// the current version, or the one before it while job waits for its approval. When that
// is not stored any more, it is the newest one that an allocation that is not stopped has.
// While canaries of job wait for their promotion, and after its rollout failed, it is job with
// the group of the version that serves, if that has a lower count. The parameters are those of
// VersionBeforeGate.
func RunningVersion(job *Job, versions []*Job, deployments []*Deployment, allocs []*Allocation) *Job {
	if !job.HeldAtGate(deployments, allocs) {
		return withServingGroups(job, versions, deployments, allocs)
	}
	if previous, _ := VersionBeforeGate(job, versions, deployments, allocs); previous != nil {
		return previous
	}

	var newest *Job
	older := func(a *Allocation) bool {
		return !a.ServerTerminalStatus() && a.Job != nil && a.Job.CreateIndex == job.CreateIndex && a.Job.Version < job.Version
	}
	for _, a := range allocs {
		if older(a) && (newest == nil || a.Job.Version > newest.Version) {
			newest = a.Job
		}
	}
	if newest == nil {
		return job
	}
	// Each allocation has the version as it was when it was placed, so with different
	// counts after a scaling: the largest one
	running := *newest
	running.TaskGroups = slices.Clone(newest.TaskGroups)
	for _, a := range allocs {
		if !older(a) || a.Job.Version != newest.Version {
			continue
		}
		for i, tg := range running.TaskGroups {
			if other := a.Job.LookupTaskGroup(tg.Name); other != nil && other.Count > tg.Count {
				running.TaskGroups[i] = other
			}
		}
	}
	return &running
}
