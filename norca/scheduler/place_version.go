// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package scheduler

import (
	"fmt"
	"slices"

	"github.com/bacanoo-io/norca/norca/norca/structs"
)

// Which version of the job a place gets. There is one rule for every kind of place: a new
// one, one that was never filled, and that of an allocation that was lost, failed, was
// drained, preempted or disconnected.
//
//   - Nothing holds the current version in the group: the place gets it. So does a canary,
//     always.
//   - The current version has canaries that are not promoted, whatever became of its
//     deployment, or its rollout failed: the place gets the version that serves the group. That
//     is the newest one that did not wait for anything and did not fail: its canaries were
//     promoted, or it had none, its gate was approved, and its deployment did not fail
//     (structs.Deployment.Rollout). The deployments tell it, and the allocations for a version
//     that has no deployment: it has no update block, or its deployment is collected. When these
//     are gone too, the mark of a stable version does. A version that failed is only placed
//     while a later one waits, or when its canaries failed, and no other one is known to have
//     served.
//     A place that none had waits for the promotion. When the current version has failed, it is
//     filled up to the count of the version that serves (computeReplacements).
//   - The current version waits for its approval: nothing changes until then. The place gets
//     the version of the allocation that it replaces, or the one that runs when that was
//     rolled out to the end, or the one that serves when the rollout of its own had failed. A
//     place that replaces nothing is not filled at all (reconcile_gate.go).
//
// The allocations that run are left as they are.

// versionHold says what holds the current version of the job in a group.
type versionHold int

const (
	holdNone      versionHold = iota
	holdPromotion             // its canaries are not promoted
	holdFailure               // its rollout failed, and an older one served
	holdApproval              // its gate waits
)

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

	// serving has the answers of newestServing, and countsOnly those of onlyCountsChanged by
	// version.
	serving    map[string]servingVersion
	countsOnly map[uint64]bool

	// The rest is nil before the first answer: the deployments and the versions of the job, and
	// the version of each group that the allocations tell (structs.PlacedVersions).
	deployments []*structs.Deployment
	versions    []*structs.Job
	placed      map[string]*structs.Job
}

// servingVersion is an answer of newestServing. failed says that no version served, and that it
// is the newest one whose rollout failed.
type servingVersion struct {
	placedVersion
	failed bool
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
	case holdPromotion, holdFailure:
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
		return serving.placedVersion, nil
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
	serving, err := v.newestServing(group)
	if err != nil {
		return nil, err
	}
	if serving.job != nil && !serving.failed && structs.VersionRollout(own, v.deployments, own.Version, group) == structs.RolloutFailed {
		return serving.job, nil
	}
	return storedVersion(v.state, own)
}

// servingGroup returns the group in the version that serves it, nil when that is the current one
// or when none is known.
func (v *placeVersions) servingGroup(group string) (*structs.TaskGroup, error) {
	serving, err := v.newestServing(group)
	if err != nil || serving.job == nil || serving.job.Version == v.job.Version {
		return nil, err
	}
	return serving.job.LookupTaskGroup(group), nil
}

// servedBefore returns whether another version served the group before the current one, whose
// rollout failed. One that differs in the counts only is as good as the current one.
func (v *placeVersions) servedBefore(group string) (bool, error) {
	serving, err := v.newestServing(group)
	if err != nil || serving.job == nil || serving.failed || serving.job.Version == v.job.Version {
		return false, err
	}
	return !v.onlyCountsChanged(serving.job) && !v.isProven(), nil
}

// isProven returns whether the current version served by a deployment that is collected: it is
// marked stable. A version that a revert made has the mark of the one that it brings back.
func (v *placeVersions) isProven() bool {
	return v.job.Stable && !slices.ContainsFunc(v.versions, func(older *structs.Job) bool {
		return older.Stable && older.CreateIndex == v.job.CreateIndex && v.onlyCountsChanged(older)
	})
}

// newestServing returns the version that serves the group while the current one is held. That is
// the current one itself when it served by a deployment before this one. It has no job when none
// is known.
func (v *placeVersions) newestServing(group string) (serving servingVersion, err error) {
	if known, ok := v.serving[group]; ok {
		return known, nil
	}
	if err := v.load(); err != nil {
		return serving, err
	}
	d, err := v.state.ServingDeployment(nil, v.job.Namespace, v.job.ID, v.job.CreateIndex, group)
	if err != nil {
		return serving, err
	}

	// The newest of those that served, by what tells it. One that is not stored any more may
	// have an allocation that carries it.
	stable := structs.StableVersion(v.job, v.versions, v.deployments, group)
	byDeployment := d != nil && d.Serves(group)
	if byDeployment {
		serving = servingVersion{placedVersion: placedVersion{job: v.version(d.JobVersion), deploymentID: d.ID}}
	}
	for _, job := range []*structs.Job{v.placed[group], stable} {
		if job != nil && (serving.job == nil || job.Version > serving.job.Version) {
			serving = servingVersion{placedVersion: placedVersion{job: job}}
			if byDeployment && d.JobVersion == job.Version {
				serving.deploymentID = d.ID
			}
		}
	}
	switch {
	case serving.job == nil:
		if d != nil && !byDeployment {
			serving = servingVersion{placedVersion: placedVersion{job: v.version(d.JobVersion), deploymentID: d.ID}, failed: true}
		}
	case serving.job.Version == v.job.Version:
		serving.job = v.job
	default:
		if stored := v.version(serving.job.Version); stored != nil {
			serving.job = stored
		}
	}
	if v.serving == nil {
		v.serving = make(map[string]servingVersion)
	}
	v.serving[group] = serving
	return serving, nil
}

// load reads what is asked for all groups.
func (v *placeVersions) load() error {
	if v.placed != nil {
		return nil
	}
	ns, id := v.job.Namespace, v.job.ID
	allocs, err := v.state.AllocsByJob(nil, ns, id, false)
	if err != nil {
		return fmt.Errorf("failed to look up the allocations of job %q: %w", id, err)
	}
	if v.deployments, err = v.state.DeploymentsByJobID(nil, ns, id, false); err != nil {
		return fmt.Errorf("failed to look up the deployments of job %q: %w", id, err)
	}
	if v.versions, err = v.state.JobVersionsByID(nil, ns, id); err != nil {
		return fmt.Errorf("failed to look up the versions of job %q: %w", id, err)
	}
	v.placed = structs.PlacedVersions(v.job, v.deployments, allocs)
	return nil
}

// version returns a version of the job as it is stored, nil when it is not stored any more.
func (v *placeVersions) version(version uint64) *structs.Job {
	for _, job := range v.versions {
		if job.Version == version && job.CreateIndex == v.job.CreateIndex {
			return job
		}
	}
	return nil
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
