// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package simtest

import (
	"testing"
	"time"

	"github.com/shoenig/test/must"

	"github.com/bacanoo-io/norca/norca/norca/state"
	"github.com/bacanoo-io/norca/norca/norca/structs"
	"github.com/bacanoo-io/norca/norca/scheduler/simtest/check"
)

// commit is an applier that takes every plan. The real one is not exported, so
// the simulation itself is tested in the server package.
type commit struct{}

func (commit) Close() {}

func (commit) Evaluate(_ *state.StateSnapshot, plan *structs.Plan) (*structs.PlanResult, error) {
	return &structs.PlanResult{
		NodeUpdate: plan.NodeUpdate, NodeAllocation: plan.NodeAllocation, NodePreemptions: plan.NodePreemptions,
		Deployment: plan.Deployment, DeploymentUpdates: plan.DeploymentUpdates,
	}, nil
}

func (commit) Request(plan *structs.Plan, result *structs.PlanResult, now time.Time) *structs.ApplyPlanResultsRequest {
	req := &structs.ApplyPlanResultsRequest{
		AllocUpdateRequest: structs.AllocUpdateRequest{Job: plan.Job},
		Deployment:         result.Deployment, DeploymentUpdates: result.DeploymentUpdates, EvalID: plan.EvalID,
	}
	for _, list := range result.NodeUpdate {
		for _, a := range list {
			req.AllocsStopped = append(req.AllocsStopped, &structs.AllocationDiff{ID: a.ID, DesiredDescription: a.DesiredDescription, ClientStatus: a.ClientStatus, ModifyTime: now.UnixNano()})
		}
	}
	for _, list := range result.NodeAllocation {
		for _, a := range list {
			if a.CreateTime == 0 {
				a.CreateTime = now.UnixNano()
			}
			a.ModifyTime = now.UnixNano()
			req.AllocsUpdated = append(req.AllocsUpdated, a)
		}
	}
	return req
}

// TestShrink cuts a run down to what the violation needs: one node and one job.
func TestShrink(t *testing.T) {
	cfg := DefaultConfig()
	cfg.Known = OpenFindings()
	// A rule that is wrong on purpose: no allocation may use 500 MHz or more
	cfg.Checks = []Check{func(_ *Sim, c *check.Cluster) []check.Violation {
		for _, a := range c.Allocs {
			if main := a.AllocatedResources.Tasks["main"]; check.Live(a) && len(main.Cpu.ReservedCores) == 0 && main.Cpu.CpuShares >= 500 {
				return []check.Violation{{Rule: "test", Check: "small", Job: a.JobID}}
			}
		}
		return nil
	}}
	r := NewRunner(t, cfg, func() Applier { return commit{} })

	var sc Scenario
	for seed := uint64(0); ; seed++ {
		sc = Generate(seed, cfg)
		if r.Run(sc).Has("test/small") && len(sc.Events) > 15 {
			break
		}
	}
	s := &Shrink{Runner: r, Fails: OfKind("test/small"), Budget: 10_000}
	small := s.Run(sc)
	must.True(t, r.Run(small).Has("test/small"))
	must.Positive(t, s.Budget, must.Sprint("it ended because it found nothing smaller"))
	must.Len(t, 2, small.Events, must.Sprint(small))
	must.Eq(t, NodeJoin, small.Events[0].Kind)
	must.Eq(t, JobRegister, small.Events[1].Kind)
	must.Eq(t, 500, small.Events[1].Job.Groups[0].Tasks[0].CPU)
	must.Eq(t, 500, small.Events[0].Node.CPU)
}

func TestReduce(t *testing.T) {
	type inner struct{ A, B int }
	type value struct {
		Name string
		List []inner
		Set  map[string]int
	}
	in := value{Name: "x", List: []inner{{1, 2}, {30, 4}, {5, 6}}, Set: map[string]int{"a": 1, "b": 2}}
	got := reduce(in, func(v value) bool {
		for _, i := range v.List {
			if i.A >= 10 && v.Set["b"] > 0 {
				return true
			}
		}
		return false
	})
	must.Eq(t, value{Name: "x", List: []inner{{A: 10}}, Set: map[string]int{"b": 1}}, got)
}
