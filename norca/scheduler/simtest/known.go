// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package simtest

import (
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
			ID:    "N-A2",
			What:  "an update that finds no node keeps its place in max_parallel, and the others that fit are not tried",
			Kinds: []string{"P9/outdated"},
			Applies: func(s *Sim, v check.Violation) bool {
				job := s.Job(v.Job)
				if job == nil || perNode(job) {
					return false
				}
				tg := job.LookupTaskGroup(v.Group)
				if tg.Update == nil || tg.Update.MaxParallel <= 0 {
					return false
				}
				live, old := s.Cluster().LiveOf(job.Namespace, job.ID, v.Group), 0
				for _, a := range live {
					if a.Job.Version != job.Version {
						old++
					}
				}
				return old+max(0, tg.Count-len(live)) > tg.Update.MaxParallel
			},
		},
		{
			ID:      "SR5-008",
			What:    "a scale down beside a migration or a lost node keeps an index above the count",
			Kinds:   []string{"P9/index"},
			Applies: func(*Sim, check.Violation) bool { return true },
		},
	}
}

func perNode(job *structs.Job) bool {
	return job.Type == structs.JobTypeSystem || job.Type == structs.JobTypeSysBatch
}
