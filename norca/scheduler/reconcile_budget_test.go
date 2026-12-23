// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package scheduler

import (
	"testing"

	"github.com/bacanoo-io/norca/norca/ci"
	"github.com/bacanoo-io/norca/norca/helper/pointer"
	"github.com/bacanoo-io/norca/norca/norca/structs"
	"github.com/shoenig/test/must"
)

// budgetOf gives the group a disruption budget.
func budgetOf(minHealthy string) func(*structs.TaskGroup) {
	return func(tg *structs.TaskGroup) { tg.Disruption = &structs.DisruptionBudget{MinHealthy: minHealthy} }
}

// budgetState is a group of 6 in a deployment from job version 1 to version 2, for the
// tests of the budget. The allocations 0 to old-1 are of version 1, the others of the
// deployment, all healthy.
type budgetState struct {
	rvCase
	d *structs.Deployment
}

func newBudgetState(old, maxParallel int) *budgetState {
	v1 := rvJob(6, rvUpdate(maxParallel, 0))
	v2 := rvNext(v1)
	d := rvDeployment(v2, structs.DeploymentState{DesiredTotal: 6, PlacedAllocs: 6 - old, HealthyAllocs: 6 - old})
	s := &budgetState{rvCase: rvCase{job: v2, deployment: d, nodes: map[string]*structs.Node{}}, d: d}
	for i := range 6 {
		if i < old {
			s.allocs = append(s.allocs, rvAlloc(v1, i, func(a *structs.Allocation) {
				a.DeploymentStatus = &structs.AllocDeploymentStatus{Healthy: pointer.Of(true)}
			}))
		} else {
			s.allocs = append(s.allocs, rvAlloc(v2, i, rvInDeployment(d, pointer.Of(true), false)))
		}
	}
	return s
}

// moved replaces the allocation with the index, which was marked, by one of the current
// version with the health, that is part of the deployment if in is set.
func (s *budgetState) moved(index int, healthy *bool, in bool) {
	was := s.allocs[index]
	rvMigrating(was)
	was.DesiredStatus = structs.AllocDesiredStatusStop
	now := rvAlloc(s.job, index)
	now.DeploymentStatus = nil
	if healthy != nil {
		now.DeploymentStatus = &structs.AllocDeploymentStatus{Healthy: healthy}
	}
	if in {
		rvInDeployment(s.d, healthy, false)(now)
	}
	rvReplacedBy(was, now)
	s.allocs = append(s.allocs, now)
}

func (s *budgetState) unhealthy(indexes ...int) {
	for _, i := range indexes {
		s.allocs[i].DeploymentStatus = &structs.AllocDeploymentStatus{Healthy: pointer.Of(false)}
	}
}

// TestReconciler_Budget_NothingMoves tests that a deployment takes the same steps with a
// disruption budget that spares nothing as without one, while no allocation of the group
// is moved.
func TestReconciler_Budget_NothingMoves(t *testing.T) {
	ci.Parallel(t)
	for _, c := range []struct {
		name   string
		old    int
		change func(*budgetState)
		want   int // the destructive updates with a max_parallel of 2
	}{
		{"first step", 6, func(s *budgetState) { s.deployment = nil }, 2},
		{"next step", 4, nil, 2},
		{"last step", 1, nil, 1},
		{"a step in flight", 4, func(s *budgetState) { s.allocs[5].DeploymentStatus.Healthy = nil }, 1},
		{"a full step in flight", 4, func(s *budgetState) {
			s.allocs[4].DeploymentStatus.Healthy, s.allocs[5].DeploymentStatus.Healthy = nil, nil
		}, 0},
		{"below the requirement", 4, func(s *budgetState) { s.unhealthy(2, 3) }, 2},
		{"one is missing", 4, func(s *budgetState) { s.allocs = s.allocs[1:] }, 1},
		{"a node drains and nothing is marked", 4, func(s *budgetState) {
			s.nodes = rvNodes(structs.NodeStatusReady, s.allocs[0])
			s.nodes[s.allocs[0].NodeID].DrainStrategy = &structs.DrainStrategy{}
		}, 2},
		{"a lost node", 4, func(s *budgetState) { s.nodes = rvNodes(structs.NodeStatusDown, s.allocs[0]) }, 1},
		{"a move that ended", 4, func(s *budgetState) { s.moved(5, pointer.Of(true), false) }, 2},
		{"a move that ended in the deployment", 4, func(s *budgetState) { s.moved(5, pointer.Of(true), true) }, 2},
		{"a move that ended unhealthy", 4, func(s *budgetState) { s.moved(5, pointer.Of(false), false) }, 2},
		{"canaries to place", 6, func(s *budgetState) {
			s.job.TaskGroups[0].Update.Canary = 1
			s.d.TaskGroups["web"].DesiredCanaries = 1
		}, 0},
		{"paused", 4, func(s *budgetState) { s.d.Status = structs.DeploymentStatusPaused }, 0},
		{"no update block", 4, func(s *budgetState) { s.job.TaskGroups[0].Update, s.deployment = nil, nil }, 4},
	} {
		t.Run(c.name, func(t *testing.T) {
			steps := func(budget *structs.DisruptionBudget) *reconcileResults {
				s := newBudgetState(c.old, 2)
				if c.change != nil {
					c.change(s)
				}
				s.job.TaskGroups[0].Disruption = budget
				return s.run(t)
			}
			with, without := steps(&structs.DisruptionBudget{MinHealthy: "6"}), steps(nil)
			must.Eq(t, rvFingerprint(without), rvFingerprint(with))
			must.Len(t, c.want, with.destructiveUpdate)
		})
	}
}

// TestReconciler_Budget_Move tests that a step of a deployment stops only what the
// disruption budget can spare while an allocation of the group is moved, and that what
// is not healthy does not wait for it.
func TestReconciler_Budget_Move(t *testing.T) {
	ci.Parallel(t)
	for _, c := range []struct {
		name       string
		minHealthy string
		change     func(*budgetState)
		want       []int // the indexes that the step stops, with a max_parallel of 3
	}{
		{"marked, the budget spares none", "5", func(s *budgetState) { rvMigrating(s.allocs[0]) }, nil},
		{"marked, the budget spares one", "4", func(s *budgetState) { rvMigrating(s.allocs[0]) }, []int{1}},
		{"marked, the budget spares more than max_parallel", "1", func(s *budgetState) { rvMigrating(s.allocs[0]) }, []int{1, 2, 3}},
		{"the replacement has no health yet", "5", func(s *budgetState) { s.moved(0, nil, true) }, nil},
		{"the replacement outside the deployment has no health yet", "4", func(s *budgetState) { s.moved(0, nil, false) }, []int{1}},
		{"below the requirement, the unhealthy ones go", "5", func(s *budgetState) {
			s.moved(0, nil, true)
			s.unhealthy(2, 3)
		}, []int{2, 3}},
		{"the unhealthy ones go before the healthy ones", "3", func(s *budgetState) {
			s.moved(0, nil, true)
			s.unhealthy(3)
		}, []int{3, 1}},
	} {
		t.Run(c.name, func(t *testing.T) {
			s := newBudgetState(4, 3)
			c.change(s)
			budgetOf(c.minHealthy)(s.job.TaskGroups[0])
			r := s.run(t)
			var got []int
			for _, u := range r.destructiveUpdate {
				got = append(got, int(u.stopAlloc.Index()))
			}
			must.Eq(t, c.want, got)
			u := r.desiredTGUpdates["web"]
			must.Eq(t, uint64(len(c.want)), u.DestructiveUpdate)
		})
	}
}

// TestReconciler_Budget_BelowRequirementEnds tests that a deployment of a group whose
// healthy count is below the requirement comes to its end, also when one of its
// allocations is moved on the way.
func TestReconciler_Budget_BelowRequirementEnds(t *testing.T) {
	ci.Parallel(t)
	s := newBudgetState(6, 1)
	budgetOf("6")(s.job.TaskGroups[0])
	s.unhealthy(1, 4)
	rvMigrating(s.allocs[2])

	for step := range 20 {
		r := s.run(t)
		if len(r.place)+len(r.destructiveUpdate) == 0 {
			break
		}
		must.Less(t, 19, step, must.Sprint("the deployment does not come to its end"))
		s.allocs = rvApply(s.job, s.allocs, r)
		for _, a := range s.allocs {
			if a.Job == s.job && a.DeploymentID == "" {
				rvInDeployment(s.d, pointer.Of(true), false)(a)
			}
		}
	}
	for _, a := range s.allocs {
		must.True(t, a.TerminalStatus() || a.Job.Version == s.job.Version, must.Sprintf("%s was not updated", a.Name))
	}
	must.Len(t, 6, rvRunning(s.allocs))
}
