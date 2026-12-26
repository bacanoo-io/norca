// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package check

import (
	"fmt"

	"github.com/bacanoo-io/norca/norca/norca/structs"
)

// Versions checks which version of the job the allocations have that a plan placed.
//
//   - A canary has the current version.
//   - While the canaries of the current version are not promoted, whatever became of its
//     deployment, and after its deployment failed, every other allocation has the version that
//     serves the group: the newest older one whose canaries were promoted, or that had none,
//     and whose deployment did not fail. Nobody gets a version that nobody promoted or that
//     failed, and nobody gets one that was replaced already. The current one is right too when
//     its tasks are the same. When every version failed, it is the newest of them.
//   - Else each has the current version.
//   - The current version does not come to an older allocation in place after it failed, unless
//     it changes the counts only.
//   - The deployment of an allocation is one of its version. One that is updated in place can
//     stay in that of an older version, and does not come into one.
func Versions(before, after *Cluster, job *structs.Job) []Violation {
	if job == nil || perNode(job) {
		return nil
	}
	known := make(map[string]*structs.Allocation, len(before.Allocs))
	for _, a := range before.Allocs {
		known[a.ID] = a
	}
	var out []Violation
	for _, a := range after.LiveOf(job.Namespace, job.ID, "") {
		old := known[a.ID]
		if a.Job.CreateIndex != job.CreateIndex {
			continue
		}
		add := func(check, format string, args ...any) {
			out = append(out, Violation{Rule: RuleVersion, Check: check, Namespace: a.Namespace, Job: a.JobID, Group: a.TaskGroup,
				Node: after.nodeName(a.NodeID), Alloc: a.Name, Detail: fmt.Sprintf(format, args...)})
		}
		if old != nil && old.Job.Version < a.Job.Version && a.Job.Version == job.Version && !old.Job.OnlyCountsChanged(job) {
			serves, found := after.serves(before, job, a.TaskGroup)
			if found && serves != job.Version && after.rollout(job, a.TaskGroup, job.Version) == rolloutFailed {
				add("failed", "version %d came to it in place after its rollout failed, while version %d serves", job.Version, serves)
			}
		}
		if old != nil && old.DeploymentID == a.DeploymentID {
			continue
		}
		if a.DeploymentID != "" {
			for _, d := range after.Deployments {
				if d.ID == a.DeploymentID && d.JobVersion != a.Job.Version {
					add("deployment", "it has version %d, and is part of a deployment of version %d", a.Job.Version, d.JobVersion)
				}
			}
		}
		if old != nil {
			continue
		}
		if a.DeploymentStatus != nil && a.DeploymentStatus.Canary {
			if a.Job.Version != job.Version {
				add("canary", "the canary has version %d, the current one is %d", a.Job.Version, job.Version)
			}
			continue
		}
		serves, found := after.serves(before, job, a.TaskGroup)
		switch {
		case !found || a.Job.Version == serves:
		case serves != job.Version && a.Job.Version == job.Version:
			if after.otherWork(job, a.TaskGroup, serves) {
				if after.rollout(job, a.TaskGroup, job.Version) == rolloutFailed {
					add("failed", "it has the current version %d, whose rollout failed, while version %d serves", a.Job.Version, serves)
				} else {
					add("unpromoted", "it has the current version %d, whose canaries nobody promoted, while version %d serves", a.Job.Version, serves)
				}
			}
		default:
			add("older", "it has version %d, while version %d serves", a.Job.Version, serves)
		}
	}
	return out
}

// What became of a version in a group, by its deployments.
type rollout int

const (
	rolloutUnknown rollout = iota // it has none
	rolloutWaits                  // nobody promoted its canaries
	rolloutFailed                 // it was for all places, and its deployment failed
	rolloutRuns
)

func (c *Cluster) rollout(job *structs.Job, group string, version uint64) rollout {
	is := rolloutUnknown
	for _, d := range c.Deployments {
		if d.Namespace != job.Namespace || d.JobID != job.ID || d.JobCreateIndex != job.CreateIndex || d.JobVersion != version {
			continue
		}
		state := d.TaskGroups[group]
		switch {
		case state == nil:
		case state.DesiredCanaries > 0 && !state.Promoted:
			is = max(is, rolloutWaits)
		case d.Status == structs.DeploymentStatusFailed:
			is = max(is, rolloutFailed)
		default:
			is = rolloutRuns
		}
	}
	return is
}

// serves returns the version that a new allocation of the group gets. It finds none when the
// current one waits and no other is known to have run. The allocations are those before the
// plan.
func (c *Cluster) serves(before *Cluster, job *structs.Job, group string) (version uint64, found bool) {
	current := c.rollout(job, group, job.Version)
	if current != rolloutWaits && current != rolloutFailed {
		return job.Version, true
	}
	var newestFailed uint64
	anyFailed := false
	take := func(v uint64) {
		switch is := c.rollout(job, group, v); {
		case v > job.Version || is == rolloutWaits:
		case is == rolloutFailed:
			newestFailed, anyFailed = max(newestFailed, v), true
		case v < job.Version && (!found || v > version):
			version, found = v, true
		}
	}
	for _, d := range c.Deployments {
		if d.Namespace == job.Namespace && d.JobID == job.ID && d.JobCreateIndex == job.CreateIndex && d.TaskGroups[group] != nil {
			take(d.JobVersion)
		}
	}
	for _, a := range before.Allocs {
		if a.Namespace == job.Namespace && a.JobID == job.ID && a.TaskGroup == group && a.Job.CreateIndex == job.CreateIndex &&
			(a.DeploymentStatus == nil || !a.DeploymentStatus.Canary) {
			take(a.Job.Version)
		}
	}
	if !found && anyFailed {
		return newestFailed, true
	}
	return version, found
}

// otherWork returns whether the tasks of the group changed since the version.
func (c *Cluster) otherWork(job *structs.Job, group string, since uint64) bool {
	for _, version := range c.NewWork[JobKey{job.Namespace, job.ID}][group] {
		if version > since && version <= job.Version {
			return true
		}
	}
	return false
}
