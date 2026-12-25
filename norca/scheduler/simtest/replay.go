// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package simtest

import (
	"fmt"
	"math"
	"slices"
	"sort"
	"strings"

	log "github.com/hashicorp/go-hclog"
	"github.com/hashicorp/go-version"

	"github.com/bacanoo-io/norca/norca/norca/state"
	"github.com/bacanoo-io/norca/norca/norca/structs"
	"github.com/bacanoo-io/norca/norca/scheduler"
	"github.com/bacanoo-io/norca/norca/scheduler/simtest/check"
)

// Outcome is what one run of a scheduler wanted, written down in a form that
// can be compared: without IDs of new objects, times and dynamic port numbers,
// which are different in every run by design.
type Outcome struct {
	// Plan is the first plan, nil when the scheduler submitted none.
	Plan *structs.Plan

	// Evals are the evaluations it created or blocked again.
	Evals []*structs.Evaluation

	// Final is the evaluation as the scheduler ended it.
	Final *structs.Evaluation

	Err error

	// Parts maps a part of the outcome to its lines, sorted.
	Parts map[string][]string
}

// outcomeParts is the order in which differences are reported: a difference
// in an early part usually causes those in the later ones.
var outcomeParts = []string{"error", "stops", "preemptions", "placements", "failed", "deployment", "evals", "scores"}

// recorder is a planner that commits every plan in full to nowhere.
type recorder struct{ out *Outcome }

func (r recorder) SubmitPlan(plan *structs.Plan) (*structs.PlanResult, scheduler.State, error) {
	if r.out.Plan == nil {
		r.out.Plan = plan
	}
	return &structs.PlanResult{
		NodeUpdate: plan.NodeUpdate, NodeAllocation: plan.NodeAllocation, NodePreemptions: plan.NodePreemptions,
		Deployment: plan.Deployment, DeploymentUpdates: plan.DeploymentUpdates, PlacesGone: plan.PlacesGone,
	}, nil, nil
}

func (r recorder) UpdateEval(e *structs.Evaluation) error { r.out.Final = e; return nil }

func (r recorder) CreateEval(e *structs.Evaluation) error {
	r.out.Evals = append(r.out.Evals, e)
	return nil
}

func (r recorder) ReblockEval(e *structs.Evaluation) error {
	r.out.Evals = append(r.out.Evals, e)
	return nil
}

func (r recorder) ServersMeetMinimumVersion(*version.Version, bool) bool { return true }

// Decide runs the scheduler for the evaluation on the snapshot and returns
// what it wants. Nothing is written.
func Decide(snap *state.StateSnapshot, eval *structs.Evaluation) *Outcome {
	out := &Outcome{}
	sched, err := scheduler.NewScheduler(eval.Type, log.NewNullLogger(), make(chan any, 64), snap, recorder{out})
	if err == nil {
		err = sched.Process(eval.Copy())
	}
	out.Err = err
	out.describe(snap)
	return out
}

func (o *Outcome) describe(snap *state.StateSnapshot) {
	o.Parts = map[string][]string{}
	add := func(part, format string, args ...any) {
		o.Parts[part] = append(o.Parts[part], fmt.Sprintf(format, args...))
	}
	name := func(id string) string {
		if n, _ := snap.NodeByID(nil, id); n != nil {
			return n.Name
		}
		return id
	}
	if o.Err != nil {
		add("error", "%v", o.Err)
	}
	if p := o.Plan; p != nil {
		for node, allocs := range p.NodeUpdate {
			for _, a := range allocs {
				add("stops", "%s on %s: %q %s", a.ID, name(node), a.DesiredDescription, a.ClientStatus)
			}
		}
		for node, allocs := range p.NodePreemptions {
			for _, a := range allocs {
				add("preemptions", "%s on %s", a.ID, name(node))
			}
		}
		for node, allocs := range p.NodeAllocation {
			for _, a := range allocs {
				add("placements", "%s on %s after %q%s", a.Name, name(node), a.PreviousAllocation, holds(a))
				if a.Metrics == nil {
					continue
				}
				for _, m := range a.Metrics.ScoreMetaData {
					add("scores", "%s on %s: %s", a.Name, name(m.NodeID), scoreText(m))
				}
			}
		}
		if d := p.Deployment; d != nil {
			for _, tg := range sortedKeys(d.TaskGroups) {
				s := d.TaskGroups[tg]
				add("deployment", "%s: total %d, canaries %d, promoted %t", tg, s.DesiredTotal, s.DesiredCanaries, s.Promoted)
			}
		}
		for _, u := range p.DeploymentUpdates {
			add("deployment", "%s to %s", u.DeploymentID, u.Status)
		}
	}
	if e := o.Final; e != nil {
		add("evals", "final %s, queued %v", e.Status, e.QueuedAllocations)
		for tg, m := range e.FailedTGAllocs {
			add("failed", "%s: %d more", tg, m.CoalescedFailures)
		}
	}
	for _, e := range o.Evals {
		add("evals", "%s %s after %s on %q, classes %v, escaped %t, quota %q", e.Status, e.TriggeredBy, e.WaitUntil, name(e.NodeID),
			e.ClassEligibility, e.EscapedComputedClass, e.QuotaLimitReached)
	}
	for _, lines := range o.Parts {
		sort.Strings(lines)
	}
}

// holds lists what the allocation got that is not a dynamic port.
func holds(a *structs.Allocation) string {
	if a.AllocatedResources == nil {
		return ""
	}
	var b strings.Builder
	for _, task := range sortedKeys(a.AllocatedResources.Tasks) {
		t := a.AllocatedResources.Tasks[task]
		if len(t.Cpu.ReservedCores) > 0 {
			fmt.Fprintf(&b, ", %s has the cores %v", task, t.Cpu.ReservedCores)
		}
		for _, d := range t.Devices {
			fmt.Fprintf(&b, ", %s has %d of %s", task, len(d.DeviceIDs), d.Name)
		}
	}
	return b.String()
}

// scoreText rounds: sums of the same numbers in another order may differ in
// the last digits.
func scoreText(m *structs.NodeScoreMeta) string {
	var b strings.Builder
	fmt.Fprintf(&b, "%.9f", m.NormScore)
	for _, k := range sortedKeys(m.Scores) {
		fmt.Fprintf(&b, " %s=%.9f", k, m.Scores[k])
	}
	return b.String()
}

func sortedKeys[V any](m map[string]V) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	slices.Sort(out)
	return out
}

// Differ returns the first part in which the outcomes differ, and how; "" when
// they are the same.
func (o *Outcome) Differ(p *Outcome) (part, detail string) {
	for _, part := range outcomeParts {
		a, b := o.Parts[part], p.Parts[part]
		if slices.Equal(a, b) {
			continue
		}
		only := func(x, y []string) string {
			for _, l := range x {
				if !slices.Contains(y, l) {
					return l
				}
			}
			return fmt.Sprintf("%d lines", len(x))
		}
		return part, fmt.Sprintf("one run has %q, another has %q", only(a, b), only(b, a))
	}
	return "", ""
}

// Replay checks P1 for one evaluation: it is decided times times on the same
// snapshot, and the outcomes are compared with the first one.
func Replay(snap *state.StateSnapshot, eval *structs.Evaluation, times int, first *Outcome) []check.Violation {
	for range times {
		again := Decide(snap, eval)
		if first == nil {
			first = again
			continue
		}
		if found := compare(eval, first, again); len(found) > 0 {
			return found
		}
	}
	return nil
}

// finiteScores checks P4 on a plan: every score is a number.
func finiteScores(o *Outcome) []check.Violation {
	if o.Plan == nil {
		return nil
	}
	var out []check.Violation
	for _, allocs := range o.Plan.NodeAllocation {
		for _, a := range allocs {
			if a.Metrics == nil {
				continue
			}
			for _, m := range a.Metrics.ScoreMetaData {
				bad := !finite(m.NormScore)
				for _, s := range m.Scores {
					bad = bad || !finite(s)
				}
				if bad {
					out = append(out, check.Violation{Rule: check.RuleFinite, Check: "score", Namespace: a.Namespace, Job: a.JobID,
						Group: a.TaskGroup, Alloc: a.Name, Detail: scoreText(m)})
				}
			}
		}
	}
	return out
}

func finite(f float64) bool { return !math.IsNaN(f) && !math.IsInf(f, 0) }
