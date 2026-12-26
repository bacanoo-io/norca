// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package simtest

import (
	"strings"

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
			ID:    "PV-1",
			What:  "a promoted canary and the older allocation beside it have one index as long as the group is short of nodes",
			Kinds: []string{"P9/names"}, Applies: besidePromotedCanary,
		},
	}
}

// besidePromotedCanary returns whether one of the live allocations with the name was a canary, or
// came after one in its place.
func besidePromotedCanary(s *Sim, v check.Violation) bool {
	c := s.Cluster()
	allocs, canaries := make(map[string]*structs.Allocation, len(c.Allocs)), map[string]bool{}
	for _, a := range c.Allocs {
		allocs[a.ID] = a
	}
	for _, d := range c.Deployments {
		for _, state := range d.TaskGroups {
			for _, id := range state.PlacedCanaries {
				canaries[id] = true
			}
		}
	}
	for _, a := range c.LiveOf(v.Namespace, v.Job, v.Group) {
		if !strings.HasPrefix(v.Detail, a.Name+" ") {
			continue
		}
		for ; a != nil; a = allocs[a.PreviousAllocation] {
			if canaries[a.ID] {
				return true
			}
		}
	}
	return false
}

func perNode(job *structs.Job) bool {
	return job.Type == structs.JobTypeSystem || job.Type == structs.JobTypeSysBatch
}
