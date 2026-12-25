// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package simtest

import (
	"slices"

	"github.com/bacanoo-io/norca/norca/norca/structs"
	"github.com/bacanoo-io/norca/norca/scheduler/simtest/check"
)

// Finding is an open finding: a defect that is known, written down, and not
// fixed yet. A violation that it explains is counted and not reported, so that
// the rules stay as strict as they are.
type Finding struct {
	// ID is that of the review.
	ID string

	// What says in one line what is wrong.
	What string

	// Kinds are the violations the defect causes.
	Kinds []string

	// Applies says whether the defect is at work in this very case. It looks
	// at the case and not only at the kind: whatever it accepts can hide
	// another defect.
	Applies func(*Sim, check.Violation) bool
}

func (f Finding) explains(s *Sim, v check.Violation) bool {
	if v.Rule == check.RuleCount && v.Check != "looping" && s.blamed[check.JobKey{Namespace: v.Namespace, ID: v.Job}] == f.ID {
		return true
	}
	for _, k := range f.Kinds {
		if (k == v.Kind() || k == v.Rule) && f.Applies(s, v) {
			return true
		}
	}
	return false
}

// OpenFindings returns the known findings that are not fixed. Each has a
// scenario in testdata that shows it. The commit that fixes one takes out its
// entry here, and turns its scenario into a regression test: see the test of
// the open findings in the server package.
func OpenFindings() []Finding {
	return []Finding{
		{
			// An update in place looks for room beside the allocation before, which still stops on
			// the node. Nothing is asked for then, so nobody tries again when it has ended.
			ID:    "BJ-008",
			What:  "work that must not start twice keeps the older version, when the new one comes while the allocation before stops",
			Kinds: []string{"P9/outdated", "P9/restless"},
			Applies: func(s *Sim, v check.Violation) bool {
				job := s.Job(v.Job)
				if job == nil {
					return false
				}
				if v.Check == "restless" {
					return onlyUpdatesOld(s, job)
				}
				return s.Cluster().GoOnOld(job, v.Group)
			},
		},
	}
}

// onlyUpdatesOld returns whether the last plan changes nothing but the version of allocations
// that run in an older one, in groups that say that interrupted work is not done again.
func onlyUpdatesOld(s *Sim, job *structs.Job) bool {
	plan := s.Turn.Plan
	if len(plan.NodeUpdate) > 0 || len(plan.NodePreemptions) > 0 || plan.Deployment != nil || len(plan.DeploymentUpdates) > 0 {
		return false
	}
	c := s.Cluster()
	old := make(map[string]bool)
	for _, a := range c.Allocs {
		old[a.ID] = check.Live(a) && a.Job.Version != job.Version && c.GoOnOld(job, a.TaskGroup)
	}
	for _, placed := range plan.NodeAllocation {
		if slices.ContainsFunc(placed, func(a *structs.Allocation) bool { return !old[a.ID] }) {
			return false
		}
	}
	return true
}

func perNode(job *structs.Job) bool {
	return job.Type == structs.JobTypeSystem || job.Type == structs.JobTypeSysBatch
}
