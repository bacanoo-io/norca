// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package scheduler

import (
	"fmt"
	"math/rand/v2"
	"testing"

	"github.com/hashicorp/go-hclog"
	"github.com/shoenig/test/must"

	"github.com/bacanoo-io/norca/norca/ci"
	"github.com/bacanoo-io/norca/norca/helper/pointer"
	"github.com/bacanoo-io/norca/norca/norca/structs"
)

// keepPlan takes the plan of a scheduler as a whole and writes nothing.
type keepPlan struct {
	RejectPlan
	plan *structs.Plan
}

func (k *keepPlan) SubmitPlan(plan *structs.Plan) (*structs.PlanResult, State, error) {
	k.plan = plan
	return &structs.PlanResult{NodeUpdate: plan.NodeUpdate, NodeAllocation: plan.NodeAllocation,
		NodePreemptions: plan.NodePreemptions, Deployment: plan.Deployment, AllocIndex: 1}, nil, nil
}

// TestPlacementSim_RandomMatchesScheduler compares the simulation with the scheduler on
// random clusters. For each allocation of a job and each other node, the scheduler gets
// the allocation to migrate with a hint that leaves only that node. It places the
// replacement exactly when the simulation finds the node feasible, with the same score.
func TestPlacementSim_RandomMatchesScheduler(t *testing.T) {
	ci.Parallel(t)
	yes, no := 0, 0
	for seed := range uint64(60) {
		rnd := rand.New(rand.NewPCG(seed, 10))
		h := NewHarness(t)
		var nodes []*structs.Node
		for i := range 5 {
			n := simNode(fmt.Sprintf("r%d", i%3))
			n.Name = fmt.Sprintf("n%d", i)
			nodes = append(nodes, n)
		}
		simUpsertNodes(t, h, nodes...)

		job := affinityJob("web", 3)
		tg := job.TaskGroups[0]
		tg.Tasks[0].Resources.CPU = 200 + rnd.IntN(1500)
		if rnd.IntN(3) == 0 {
			simStaticPort(job, 8080)
		}
		switch rnd.IntN(4) {
		case 0:
			job.Constraints = append(job.Constraints, &structs.Constraint{Operand: structs.ConstraintDistinctHosts, RTarget: "true"})
		case 1:
			job.Constraints = append(job.Constraints, &structs.Constraint{LTarget: simRack, RTarget: "2", Operand: structs.ConstraintDistinctProperty})
		case 2:
			tg.Constraints = append(tg.Constraints, &structs.Constraint{LTarget: simRack, RTarget: "r1", Operand: "!="})
		}
		if rnd.IntN(2) == 0 {
			tg.Affinities = []*structs.Affinity{{LTarget: simRack, RTarget: "r2", Operand: "=", Weight: 50}}
		}
		if rnd.IntN(2) == 0 {
			tg.Spreads = []*structs.Spread{{Attribute: simRack, Weight: 100}}
		}
		if rnd.IntN(3) == 0 {
			tg.Separate = []*structs.AllocAffinity{{Selector: map[string]string{"app": "noisy"}, Scope: "${node.unique.id}", Required: true}}
		}
		job = simUpsertJob(t, h, job)
		noisy := simUpsertJob(t, h, affinityJob("noisy", 5))

		cpu := job.TaskGroups[0].Tasks[0].Resources.CPU
		var allocs []*structs.Allocation
		for i := range 3 {
			a := affinityAlloc(job, nodes[rnd.IntN(len(nodes))], i, cpu)
			if len(job.TaskGroups[0].Networks) > 0 {
				simUsePort(a, 8080)
			}
			allocs = append(allocs, a)
		}
		for i := range 5 {
			if rnd.IntN(2) == 0 {
				simUpsertAllocs(t, h, affinityAlloc(noisy, nodes[i], i, 200+rnd.IntN(3000)))
			}
		}
		simUpsertAllocs(t, h, allocs...)

		for _, a := range allocs {
			for _, n := range nodes {
				if n.ID == a.NodeID {
					continue
				}
				marked := a.Copy()
				marked.DesiredTransition = structs.DesiredTransition{Migrate: pointer.Of(true), MigrateNode: pointer.Of(n.ID)}
				simUpsertAllocs(t, h, marked)

				snap, err := h.State.Snapshot()
				must.NoError(t, err)
				p := simCheck(t, NewPlacementSim(hclog.NewNullLogger(), snap), marked).On(n)

				keep := &keepPlan{RejectPlan: RejectPlan{Harness: h}}
				h.Planner = keep
				replProcess(t, h, job, structs.EvalTriggerNodeDrain)
				h.Planner = nil
				must.NotNil(t, keep.plan)
				var placed *structs.Allocation
				for _, b := range placedAllocs(keep.plan) {
					if b.PreviousAllocation == a.ID {
						placed = b
					}
				}
				msg := must.Sprintf("seed %d, allocation %s to %s: the simulation says %v %q", seed, a.Name, n.Name, p.Feasible, p.Reason)
				must.Eq(t, p.Feasible, placed != nil, msg)
				if placed == nil {
					no++
				} else {
					yes++
					must.Eq(t, n.ID, placed.NodeID, msg)
					must.InDelta(t, placed.Metrics.MaxNormScore().NormScore, p.Score, 1e-9, msg)
				}

				simUpsertAllocs(t, h, a.Copy())
			}
		}
	}
	t.Logf("%d placements and %d refusals agree", yes, no)
	must.Greater(t, 100, yes)
	must.Greater(t, 100, no)
}
