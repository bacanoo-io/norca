// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package simtest

import (
	"fmt"
	"maps"
	"slices"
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

// notesFollowup returns whether the plan updates an allocation that failed: it
// notes the evaluation that reschedules it.
func notesFollowup(p *structs.Plan) bool {
	return p != nil && slices.ContainsFunc(slices.Concat(slices.Collect(maps.Values(p.NodeAllocation))...),
		func(a *structs.Allocation) bool { return a.ClientTerminalStatus() })
}

// updatesUnknownOnDown returns whether the plan of the turn updates an unknown
// allocation on a node that is down.
func updatesUnknownOnDown(s *Sim) bool {
	for id, allocs := range s.Turn.Plan.NodeAllocation {
		node, err := s.State.NodeByID(nil, id)
		s.must(err)
		if node != nil && node.Status == structs.NodeStatusDown && slices.ContainsFunc(allocs, func(a *structs.Allocation) bool {
			return a.ClientStatus == structs.AllocClientStatusUnknown
		}) {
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
			ID:    "SR0-003",
			What:  "devices are matched to requests one after the other in map order, so a match that exists may be missed",
			Kinds: []string{check.RuleDeterministic, "P9/unplaced", "P9/outdated", "P9/restless", "P9/forgotten"},
			Applies: func(s *Sim, v check.Violation) bool {
				job := s.Job(v.Job)
				if job == nil {
					return false
				}
				for _, tg := range job.TaskGroups {
					requests := 0
					for _, t := range tg.Tasks {
						requests += len(t.Resources.Devices)
					}
					if v.Rule == check.RuleDeterministic && requests > 0 || requests > 1 && (tg.Name == v.Group || v.Check == "restless" && s.places(tg.Name)) {
						return true
					}
				}
				return false
			},
		},
		{
			ID:    "SR0-004",
			What:  "the victims of a preemption are chosen in map order",
			Kinds: []string{check.RuleDeterministic},
			Applies: func(s *Sim, v check.Violation) bool {
				return v.Check == "preemptions" || s.Turn.First != nil && len(s.Turn.First.NodePreemptions) > 0
			},
		},
		{
			ID:    "SR0-005",
			What:  "a system job gets a blocked evaluation only for the first node that has no room for a group",
			Kinds: []string{"P9/forgotten", "P9/unplaced", "P9/restless"},
			Applies: func(s *Sim, v check.Violation) bool {
				return strings.HasPrefix(s.whyUnwatched(v), "no room")
			},
		},
		{
			ID:    "SR0-007",
			What:  "the scheduler counts stopped allocations until the client reports, the plan applier does not",
			Kinds: []string{"P7/collision-event"},
			Applies: func(s *Sim, v check.Violation) bool {
				n := s.Node(v.Node)
				if n == nil {
					return false
				}
				// The scheduler may have moved on to a newer state than
				// the one it began with
				stopping := func(allocs []*structs.Allocation, err error) bool {
					s.must(err)
					return slices.ContainsFunc(allocs, func(a *structs.Allocation) bool {
						return a.ServerTerminalStatus() && !a.ClientTerminalStatus()
					})
				}
				return stopping(s.Turn.Snapshot.AllocsByNode(nil, n.ID)) || stopping(s.State.AllocsByNode(nil, n.ID))
			},
		},
		{
			ID:    "SR0-010",
			What:  "a stop in the plan makes distinct_property count too few allocations",
			Kinds: []string{"placement/distinct"},
			Applies: func(s *Sim, v check.Violation) bool {
				if !strings.HasPrefix(v.Detail, "distinct_property") || s.Turn.Plan == nil {
					return false
				}
				if len(s.Turn.Plan.NodeUpdate) > 0 {
					return true
				}
				// The stop of a failed one that finds no node leaves the plan again
				allocs, err := s.State.AllocsByJob(nil, v.Namespace, v.Job, true)
				s.must(err)
				return slices.ContainsFunc(allocs, func(a *structs.Allocation) bool {
					return a.ClientStatus == structs.AllocClientStatusFailed && !a.ServerTerminalStatus()
				})
			},
		},
		{
			ID:    "SR1-008",
			What:  "preemption does not see what the other allocations of the job itself use",
			Kinds: []string{"P8/plan"},
			Applies: func(s *Sim, v check.Violation) bool {
				for node := range s.Turn.Plan.NodePreemptions {
					own := len(s.Turn.Plan.NodeAllocation[node]) - 1
					allocs, _ := s.Turn.Before.AllocsByNodeTerminal(nil, node, false)
					for _, a := range allocs {
						if a.JobID == v.Job && a.Namespace == v.Namespace {
							own++
						}
					}
					if own > 0 {
						return true
					}
				}
				return false
			},
		},
		{
			ID:    "SR0-011",
			What:  "the plan applier checks required separate and colocate rules after all stops and in the order of the node IDs, not as they were placed",
			Kinds: []string{"P8/plan"},
			Applies: func(s *Sim, v check.Violation) bool {
				p := s.Turn.Plan
				return len(p.NodeAllocation)+len(p.NodeUpdate) > 1 && requiresNeighbour(p.Job, true)
			},
		},
		{
			ID:    "SR4-006",
			What:  "a system job with cores that a quota refuses gets no blocked evaluation",
			Kinds: []string{"P9/forgotten", "P9/unplaced", "P9/restless"},
			Applies: func(s *Sim, v check.Violation) bool {
				return strings.HasPrefix(s.whyUnwatched(v), "quota")
			},
		},
		{
			ID:    "SR0-012",
			What:  "a system job that a separate or colocate rule refuses gets no blocked evaluation",
			Kinds: []string{"P9/forgotten", "P9/unplaced", "P9/restless"},
			Applies: func(s *Sim, v check.Violation) bool {
				why := s.whyUnwatched(v)
				if strings.HasPrefix(why, "separate") || strings.HasPrefix(why, "colocate") {
					return true
				}
				// Another group of the job may have come to the node later
				// in the same plan
				job := s.Job(v.Job)
				return job != nil && perNode(job) && len(job.TaskGroups) > 1 && slices.ContainsFunc(job.TaskGroups, func(tg *structs.TaskGroup) bool {
					return len(tg.Colocate) > 0 && (tg.Name == v.Group || v.Check == "restless" && s.places(tg.Name))
				})
			},
		},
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
			ID:    "SR5-007",
			What:  "a scale down stops running allocations and keeps the places of failed ones",
			Kinds: []string{"P9/restless", "P9/over"},
			Applies: func(s *Sim, v check.Violation) bool {
				job := s.Job(v.Job)
				if job == nil || perNode(job) {
					return false
				}
				allocs, err := s.State.AllocsByJob(nil, v.Namespace, v.Job, true)
				s.must(err)
				return slices.ContainsFunc(job.TaskGroups, func(tg *structs.TaskGroup) bool {
					failed, live := 0, 0
					for _, a := range allocs {
						switch {
						case a.TaskGroup != tg.Name || a.ServerTerminalStatus():
						case a.ClientStatus == structs.AllocClientStatusFailed && a.NextAllocation == "":
							failed++
						case !a.TerminalStatus():
							live++
						}
					}
					return failed > 0 && failed+live > tg.Count
				})
			},
		},
		{
			ID:    "SR5-009",
			What:  "a rescheduling is placed although the group has its count",
			Kinds: []string{"P9/places", "P9/over", "P9/index", "P9/restless", "P4/score"},
			Applies: func(s *Sim, v check.Violation) bool {
				if v.Rule == "P4" {
					// The score is divided by the count, which is 0
					return strings.Contains(v.Detail, "job-anti-affinity=-Inf")
				}
				// The replacement stays, so this looks at all of them
				allocs, err := s.State.AllocsByJob(nil, v.Namespace, v.Job, true)
				s.must(err)
				return slices.ContainsFunc(allocs, func(a *structs.Allocation) bool {
					return (v.Group == "" || a.TaskGroup == v.Group) && a.RescheduleTracker != nil && len(a.RescheduleTracker.Events) > 0
				})
			},
		},
		{
			ID:    "N-A6",
			What:  "a failed allocation that waits to be rescheduled counts as a neighbour in the plan that notes its evaluation",
			Kinds: []string{"placement/neighbours", "placement/distinct"},
			Applies: func(s *Sim, v check.Violation) bool {
				return notesFollowup(s.Turn.Plan)
			},
		},
		{
			ID:    "N-A7",
			What:  "the plan applier refuses a plan that only updates a failed or an unknown allocation on a node that takes no new ones",
			Kinds: []string{"P8/plan", "P9/endless", "P9/names"},
			Applies: func(s *Sim, v check.Violation) bool {
				if v.Rule == check.RuleAccepted {
					return notesFollowup(s.Turn.Plan) || updatesUnknownOnDown(s)
				}
				// Each try makes more evaluations, and the rest of the plan is applied
				return s.refused[check.JobKey{Namespace: v.Namespace, ID: v.Job}] == "N-A7"
			},
		},
		{
			ID:      "SR5-008",
			What:    "a scale down beside a migration or a lost node keeps an index above the count",
			Kinds:   []string{"P9/index"},
			Applies: func(*Sim, check.Violation) bool { return true },
		},
		{
			ID:    "SR0-014",
			What:  "preemption may evict the neighbour that a required colocate rule needs",
			Kinds: []string{"P8/plan"},
			Applies: func(s *Sim, v check.Violation) bool {
				return len(s.Turn.Plan.NodePreemptions) > 0 && requiresNeighbour(s.Turn.Plan.Job, false)
			},
		},
		{
			ID:    "SR0-015",
			What:  "an update in place takes other cores, and several in one plan take the same ones",
			Kinds: []string{"P7/cores", "P9/unplaced", "P9/outdated"},
			Applies: func(s *Sim, v check.Violation) bool {
				if v.Node != "" {
					return s.movedCores[v.Node]
				}
				// Nothing more fits on a node with a core in two hands
				for node := range s.movedCores {
					if strings.Contains(v.Detail, node) {
						return true
					}
				}
				return false
			},
		},
		{
			ID:    "SR0-016",
			What:  "distinct_property, separate and colocate go by the current job, not by the job of the allocation",
			Kinds: []string{"placement/distinct", "placement/neighbours"},
			Applies: func(s *Sim, _ check.Violation) bool {
				c := s.Cluster()
				return slices.ContainsFunc(c.Allocs, func(a *structs.Allocation) bool {
					job := c.Job(a.Namespace, a.JobID)
					if !check.Live(a) {
						return false
					}
					if job == nil || job.CreateIndex != a.Job.CreateIndex {
						return true
					}
					now, then := job.LookupTaskGroup(a.TaskGroup), a.Job.LookupTaskGroup(a.TaskGroup)
					return now == nil || !maps.Equal(job.Meta, a.Job.Meta) || !maps.Equal(now.Meta, then.Meta)
				})
			},
		},
		{
			ID:    "SR0-018",
			What:  "nodes that differ in the number of their devices share a class, and the first of them decides for all",
			Kinds: []string{"P9/unplaced", "P9/outdated", "P9/forgotten", "P9/restless"},
			Applies: func(s *Sim, v check.Violation) bool {
				job := s.Job(v.Job)
				if job == nil {
					return false
				}
				asks := func(tg *structs.TaskGroup) bool {
					return (v.Group == "" || v.Group == tg.Name) && slices.ContainsFunc(tg.Tasks, func(t *structs.Task) bool { return len(t.Resources.Devices) > 0 })
				}
				if !slices.ContainsFunc(job.TaskGroups, asks) {
					return false
				}
				counts := map[string]string{}
				for _, n := range s.Cluster().Nodes {
					has := ""
					for _, d := range n.NodeResources.Devices {
						has += fmt.Sprintf("%s:%d ", d.Name, len(d.Instances))
					}
					if other, ok := counts[n.ComputedClass]; ok && other != has {
						return true
					}
					counts[n.ComputedClass] = has
				}
				return false
			},
		},
		{
			ID:    "SR0-019",
			What:  "the applier does not check separate and colocate again for the part of a plan that it takes",
			Kinds: []string{"placement/neighbours"},
			Applies: func(s *Sim, _ check.Violation) bool {
				return s.Turn.Partial
			},
		},
	}
}

func perNode(job *structs.Job) bool {
	return job.Type == structs.JobTypeSystem || job.Type == structs.JobTypeSysBatch
}

// requiresNeighbour says whether a group of the job has a required colocate
// rule, or also a required separate rule.
func requiresNeighbour(job *structs.Job, separate bool) bool {
	for _, tg := range job.TaskGroups {
		rules := tg.Colocate
		if separate {
			rules = slices.Concat(rules, tg.Separate)
		}
		for _, rule := range rules {
			if rule.Required {
				return true
			}
		}
	}
	return false
}

// turnJob returns the job of the last evaluation as the scheduler saw it.
func (s *Sim) turnJob() *structs.Job {
	job, err := s.Turn.Snapshot.JobByID(nil, s.Turn.Eval.Namespace, s.Turn.Eval.JobID)
	s.must(err)
	return job
}

// places says whether the last plan places an allocation of the group.
func (s *Sim) places(group string) bool {
	for _, allocs := range s.Turn.Plan.NodeAllocation {
		if slices.ContainsFunc(allocs, func(a *structs.Allocation) bool { return a.TaskGroup == group }) {
			return true
		}
	}
	return false
}

// whyUnwatched returns why the group is missing on the node, if no evaluation
// waits for the node, and "" otherwise.
func (s *Sim) whyUnwatched(v check.Violation) string {
	key := check.JobKey{Namespace: v.Namespace, ID: v.Job}
	if v.Kind() != "P9/restless" {
		return s.unwatched[unwatched{key, v.Group, v.Node}]
	}
	// Every single placement it still wants must be such a one
	why := ""
	for node, allocs := range s.Turn.Plan.NodeAllocation {
		for _, a := range allocs {
			n, err := s.State.NodeByID(nil, node)
			s.must(err)
			if why = s.unwatched[unwatched{key, a.TaskGroup, n.Name}]; why == "" {
				return ""
			}
		}
	}
	return why
}
