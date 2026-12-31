// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package norca

import (
	"fmt"
	"testing"
	"time"

	"github.com/hashicorp/go-version"
	"github.com/shoenig/test/must"
	"github.com/shoenig/test/wait"

	"github.com/bacanoo-io/norca/norca/ci"
	"github.com/bacanoo-io/norca/norca/helper/testlog"
	"github.com/bacanoo-io/norca/norca/norca/mock"
	"github.com/bacanoo-io/norca/norca/norca/structs"
	"github.com/bacanoo-io/norca/norca/scheduler"
	"github.com/bacanoo-io/norca/norca/testutil"
)

// refusedPlanner is a worker whose first plan is refused, as others took the nodes meanwhile.
// It writes evaluations as a worker does, with the index of the first snapshot.
type refusedPlanner struct {
	w           *waitServer
	index       uint64
	meanwhile   func()
	beforeWrite func()
	plans       int
}

func (p *refusedPlanner) SubmitPlan(plan *structs.Plan) (*structs.PlanResult, scheduler.State, error) {
	p.plans++
	if p.plans > 1 {
		return nil, nil, fmt.Errorf("the second try has nothing to place")
	}
	p.meanwhile()
	snap, err := p.w.s.State().Snapshot()
	return &structs.PlanResult{RefreshIndex: 1}, snap, err
}

func (p *refusedPlanner) CreateEval(eval *structs.Evaluation) error {
	p.beforeWrite()
	eval.SnapshotIndex = p.index
	p.w.apply(structs.EvalUpdateRequestType, &structs.EvalUpdateRequest{Evals: []*structs.Evaluation{eval}})
	return nil
}
func (p *refusedPlanner) UpdateEval(*structs.Evaluation) error                  { return nil }
func (p *refusedPlanner) ReblockEval(*structs.Evaluation) error                 { return nil }
func (p *refusedPlanner) ServersMeetMinimumVersion(*version.Version, bool) bool { return true }

// TestBlockedEvals_WokenAfterRefusedPlan: no node meets the constraint of one group. The other one
// has room on the first try, which looks at a few nodes only, and none on the second one. An
// allocation that ends on any node then wakes the evaluation, whatever class the first try did
// not look at, and whenever that is.
func TestBlockedEvals_WokenAfterRefusedPlan(t *testing.T) {
	ci.Parallel(t)
	for name, constraint := range map[string]*structs.Constraint{
		"class":  {LTarget: "${attr.rack}", Operand: "=", RTarget: "9"},
		"memory": {LTarget: "${attr.memory.totalbytes}", Operand: ">=", RTarget: "9000"},
		"unique": {LTarget: "${attr.unique.storage.bytestotal}", Operand: ">=", RTarget: "9000"},
	} {
		for _, when := range []string{"later", "before the write", "around a change of the leader"} {
			t.Run(name+", "+when, func(t *testing.T) {
				ci.Parallel(t)
				s, cleanup := TestServer(t, func(c *Config) { c.NumSchedulers = 0 })
				t.Cleanup(cleanup)
				testutil.WaitForLeader(t, s.RPC)
				w := &waitServer{t: t, s: s}
				job := affJob("two")
				job.Constraints = nil
				big := job.TaskGroups[0]
				big.Name = "big"
				big.Tasks[0].Resources.CPU = 3000
				small := big.Copy()
				small.Name = "small"
				big.Constraints = []*structs.Constraint{constraint}
				job.TaskGroups = []*structs.TaskGroup{big, small}

				filler := affJob("filler")
				var fill, first []*structs.Allocation
				for i := range 20 {
					n := mock.Node()
					n.NodeClass = fmt.Sprint("class", i) // most of them are not looked at
					n.Attributes["memory.totalbytes"], n.Attributes["unique.storage.bytestotal"] = "8000", "8000"
					must.NoError(t, n.ComputeClass())
					w.apply(structs.NodeRegisterRequestType, &structs.NodeRegisterRequest{Node: n})
					a := mock.Alloc()
					a.Job, a.JobID, a.NodeID, a.Name = filler, filler.ID, n.ID, structs.AllocName(filler.ID, "web", uint(i))
					a.AllocatedResources.Shared.Networks, a.AllocatedResources.Shared.Ports = nil, nil
					for _, r := range a.AllocatedResources.Tasks {
						r.Cpu.CpuShares, r.Networks = 3000, nil
					}
					fill = append(fill, a)
				}
				w.apply(structs.JobRegisterRequestType, &structs.JobRegisterRequest{Job: job})

				snap, err := s.State().Snapshot()
				must.NoError(t, err)
				index, err := snap.LatestIndex()
				must.NoError(t, err)
				p := &refusedPlanner{w: w, index: index, beforeWrite: func() {}}
				p.meanwhile = func() {
					w.apply(structs.ApplyPlanResultsRequestType, &structs.ApplyPlanResultsRequest{
						AllocUpdateRequest: structs.AllocUpdateRequest{Alloc: fill, Job: filler}})
				}
				end := func(allocs []*structs.Allocation) {
					var ended []*structs.Allocation
					for _, a := range allocs {
						a = a.Copy()
						a.ClientStatus = structs.AllocClientStatusComplete
						ended = append(ended, a)
					}
					w.apply(structs.AllocClientUpdateRequestType, &structs.AllocUpdateRequest{Alloc: ended})
				}
				if when == "before the write" {
					first = fill[:1]
					p.beforeWrite = func() { end(first) }
				}
				eval := mock.Eval()
				eval.JobID, eval.Namespace, eval.Type, eval.TriggeredBy = job.ID, job.Namespace, job.Type, structs.EvalTriggerJobRegister
				must.NoError(t, scheduler.NewServiceScheduler(testlog.HCLogger(t), nil, snap, p).Process(eval))
				must.Eq(t, 1, p.plans)

				woken := func() {
					t.Helper()
					must.Wait(t, wait.InitialSuccess(
						wait.BoolFunc(func() bool { return s.blockedEvals.Stats().TotalBlocked == 0 && s.evalBroker.Stats().TotalReady == 1 }),
						wait.Timeout(5*time.Second), wait.Gap(10*time.Millisecond)), must.Sprint("the evaluation still waits"))
				}
				if when == "before the write" {
					woken()
					return
				}
				must.Eq(t, 1, s.blockedEvals.Stats().TotalBlocked)
				if when == "later" {
					end(fill[:1])
				} else {
					w.whileOff(func() { end(fill[:1]) })
				}
				woken()
			})
		}
	}
}
