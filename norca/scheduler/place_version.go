// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package scheduler

import (
	"fmt"

	"github.com/bacanoo-io/norca/norca/norca/structs"
)

// Which version of the job a place gets. There is one rule for every kind of place: a new
// one, one that was never filled, and that of an allocation that was lost, failed, was
// drained, preempted or disconnected.
//
//   - Nothing holds the current version in the group: the place gets it. So does a canary,
//     always.
//   - The current version has canaries that are not promoted, whatever became of its
//     deployment: the place gets the version that serves the group. That is the newest one
//     that did not wait for anything: its canaries were promoted, or it had none, and its gate
//     was approved. The deployments tell it, and the allocations for a version that has no
//     deployment: it has no update block, or its deployment is collected. A place that none
//     had waits for the promotion. When the canaries failed, it is filled up to the count of
//     the version that serves (servingCount, computeReplacements).
//   - The current version waits for its approval: nothing changes until then. The place gets
//     the version of the allocation that it replaces, or the one that runs when that was
//     rolled out to the end. A place that replaces nothing is not filled at all
//     (reconcile_gate.go).

// versionHold says what holds the current version of the job in a group.
type versionHold int

const (
	holdNone versionHold = iota
	holdPromotion
	holdApproval
)

// holdOf returns what the reconciler found for the place.
func holdOf(p placementResult) versionHold {
	switch {
	case p.KeepPreviousVersion():
		return holdApproval
	case p.DowngradeNonCanary():
		return holdPromotion
	}
	return holdNone
}

// placedVersion is the version of a place, and the deployment that the allocation is part
// of, "" for none.
type placedVersion struct {
	job          *structs.Job
	deploymentID string
}

// placeVersions tells the version of each place of a job. It is for one snapshot of the
// state.
type placeVersions struct {
	state State

	// job is the current version, and deployment its deployment when that is active.
	job        *structs.Job
	deployment *structs.Deployment

	// beforeGate is the version that runs while the current one waits for its approval.
	beforeGate *structs.Job

	// serving has the answers of newestServing, countsOnly those of onlyCountsChanged by
	// version, and placed is nil before the first one.
	serving    map[string]placedVersion
	countsOnly map[uint64]bool
	placed     map[string]*structs.Job
}

// of returns the version for a place of the group. replaced is the allocation that had the
// place, nil when there is none.
func (v *placeVersions) of(group string, hold versionHold, replaced *structs.Allocation) (placedVersion, error) {
	switch hold {
	case holdApproval:
		if replaced == nil {
			return placedVersion{}, fmt.Errorf("a new place of group %q of job %q is not filled before the approval", group, v.job.ID)
		}
		job, err := v.versionAtGate(group, replaced.Job)
		return placedVersion{job: job}, err
	case holdPromotion:
		serving, err := v.newestServing(group)
		// When only the counts differ, the next evaluation would raise the place to the
		// current version, and none comes when the deployment has failed.
		if err != nil || serving.job == nil || v.onlyCountsChanged(serving.job) {
			return v.current(), err
		}
		// A version can have two deployments: a promoted one, and one that a scale up began
		// and that runs. The running one waits for what is not of its version yet.
		if d := v.deployment; d != nil && isVersion(serving.job, d.JobCreateIndex, d.JobVersion) &&
			(replaced == nil || !isVersion(replaced.Job, d.JobCreateIndex, d.JobVersion)) {
			serving.deploymentID = d.ID
		}
		return serving, nil
	}
	return v.current(), nil
}

func (v *placeVersions) current() placedVersion {
	if v.deployment == nil {
		return placedVersion{job: v.job}
	}
	return placedVersion{job: v.job, deploymentID: v.deployment.ID}
}

func isVersion(job *structs.Job, createIndex, version uint64) bool {
	return job.CreateIndex == createIndex && job.Version == version
}

// versionAtGate returns the version for the place of an allocation that has the version own.
func (v *placeVersions) versionAtGate(group string, own *structs.Job) (*structs.Job, error) {
	if runs := v.beforeGate; runs != nil && runs.Stable && runs.CreateIndex == own.CreateIndex &&
		runs.Version > own.Version && runs.LookupTaskGroup(group) != nil {
		return runs, nil
	}
	return storedVersion(v.state, own)
}

// servingCount returns the count of the group in the version that serves it, 0 when none is
// known.
func (v *placeVersions) servingCount(group string) (int, error) {
	serving, err := v.newestServing(group)
	if err != nil || serving.job == nil {
		return 0, err
	}
	if tg := serving.job.LookupTaskGroup(group); tg != nil {
		return tg.Count, nil
	}
	return 0, nil
}

// newestServing returns the version that serves the group while the canaries of the current
// one are not promoted. It has no job when no other one is known to have run.
func (v *placeVersions) newestServing(group string) (serving placedVersion, err error) {
	if known, ok := v.serving[group]; ok {
		return known, nil
	}
	ns, id := v.job.Namespace, v.job.ID
	d, err := v.state.ServingDeployment(nil, ns, id, v.job.CreateIndex, group)
	if err != nil {
		return serving, err
	}
	if d != nil {
		if serving.job, err = v.state.JobByIDAndVersion(nil, ns, id, d.JobVersion); err != nil {
			return serving, fmt.Errorf("failed to look up version %d of job %q: %w", d.JobVersion, id, err)
		}
		serving.deploymentID = d.ID
	}

	if v.placed == nil {
		allocs, err := v.state.AllocsByJob(nil, ns, id, false)
		if err != nil {
			return serving, fmt.Errorf("failed to look up the allocations of job %q: %w", id, err)
		}
		deployments, err := v.state.DeploymentsByJobID(nil, ns, id, false)
		if err != nil {
			return serving, fmt.Errorf("failed to look up the deployments of job %q: %w", id, err)
		}
		v.placed = structs.PlacedVersions(v.job, deployments, allocs)
	}
	if placed := v.placed[group]; placed != nil && (serving.job == nil || placed.Version > serving.job.Version) {
		if d == nil || d.JobVersion != placed.Version {
			serving.deploymentID = ""
		}
		if serving.job, err = storedVersion(v.state, placed); err != nil {
			return serving, err
		}
	}

	if serving.job == nil {
		serving = placedVersion{}
	}
	if v.serving == nil {
		v.serving = make(map[string]placedVersion)
	}
	v.serving[group] = serving
	return serving, nil
}

// onlyCountsChanged returns whether an older version differs from the current one in the
// counts only. That compares the whole job, and many groups have the same version.
func (v *placeVersions) onlyCountsChanged(older *structs.Job) bool {
	if older.Version == v.job.Version {
		return false
	}
	same, ok := v.countsOnly[older.Version]
	if !ok {
		same = older.OnlyCountsChanged(v.job)
		if v.countsOnly == nil {
			v.countsOnly = make(map[uint64]bool)
		}
		v.countsOnly[older.Version] = same
	}
	return same
}

// storedVersion returns the version of an allocation, whose job is given, as the state has
// it, which is with the counts of a later scaling. When the state does not have it any more
// it is the job itself: the allocation carries its version.
func storedVersion(state State, job *structs.Job) (*structs.Job, error) {
	stored, err := state.JobByIDAndVersion(nil, job.Namespace, job.ID, job.Version)
	if err != nil {
		return nil, fmt.Errorf("failed to look up version %d of job %q: %w", job.Version, job.ID, err)
	}
	if stored == nil || stored.CreateIndex != job.CreateIndex {
		return job, nil
	}
	return stored, nil
}
