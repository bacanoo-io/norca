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

// OpenFindings returns the findings of stage SR0 that are not fixed. Each has a
// scenario in testdata that shows it. The commit that fixes one takes out its
// entry here, and turns its scenario into a regression test: see the test of
// the open findings in the server package.
func OpenFindings() []Finding {
	return []Finding{
		{
			ID:    "N-A12",
			What:  "after a scale down a disconnected allocation without a replacement keeps the place of one that is lost, and a higher index stays",
			Kinds: []string{"P9/index"},
			Applies: func(s *Sim, v check.Violation) bool {
				job := s.Job(v.Job)
				if job == nil {
					return false
				}
				count := job.LookupTaskGroup(v.Group).Count
				return slices.ContainsFunc(s.Cluster().Allocs, func(a *structs.Allocation) bool {
					return a.JobID == job.ID && a.Namespace == job.Namespace && a.TaskGroup == v.Group &&
						a.ClientStatus == structs.AllocClientStatusLost && a.NextAllocation == "" && int(a.Index()) < count
				})
			},
		},
	}
}

func perNode(job *structs.Job) bool {
	return job.Type == structs.JobTypeSystem || job.Type == structs.JobTypeSysBatch
}
