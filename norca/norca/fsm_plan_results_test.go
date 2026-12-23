// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package norca

import (
	"context"
	"testing"
	"time"

	"github.com/shoenig/test/must"

	"github.com/bacanoo-io/norca/norca/ci"
	"github.com/bacanoo-io/norca/norca/norca/stream"
	"github.com/bacanoo-io/norca/norca/norca/structs"
)

// TestFSM_ApplyPlanResults_NodeNotReady: a node goes down or gets ineligible after the applier checked a
// plan for it, and the entry of the plan comes behind that of the node. No evaluation of
// the node knows the allocation, so the plan brings its own. It makes the scheduler
// place the allocation elsewhere. Every server has the same evaluation. The client of an
// ineligible node would run the allocation, so it is marked to migrate, as by a drain.
func TestFSM_ApplyPlanResults_NodeNotReady(t *testing.T) {
	ci.Parallel(t)
	ineligible := func(t *testing.T, f *nomadFSM, id string) {
		must.NoError(t, f.state.UpdateNodeEligibility(structs.MsgTypeTestSetup, 50, id, structs.NodeSchedulingIneligible, 0, nil, false))
	}
	drain := func(ignoreSystem bool) func(*testing.T, *nomadFSM, string) {
		return func(t *testing.T, f *nomadFSM, id string) {
			must.NoError(t, f.state.UpdateNodeDrain(structs.MsgTypeTestSetup, 50, id,
				&structs.DrainStrategy{DrainSpec: structs.DrainSpec{IgnoreSystemJobs: ignoreSystem}}, false, 0, nil, nil, ""))
		}
	}
	cases := []struct {
		name   string
		node   func(*testing.T, *nomadFSM, string)
		update bool // the allocation is on the node already
		want   bool
		mark   bool   // the allocation is marked to migrate
		kind   string // of the job, a service when it is empty
	}{
		{name: "ready", node: func(*testing.T, *nomadFSM, string) {}},
		{name: "down", want: true, node: func(t *testing.T, f *nomadFSM, id string) {
			must.NoError(t, f.state.UpdateNodeStatus(structs.MsgTypeTestSetup, 50, id, structs.NodeStatusDown, 0, nil))
		}},
		{name: "gone", want: true, node: func(t *testing.T, f *nomadFSM, id string) {
			must.NoError(t, f.state.DeleteNode(structs.MsgTypeTestSetup, 50, []string{id}))
		}},
		{name: "down, the allocation is there already", update: true, node: func(t *testing.T, f *nomadFSM, id string) {
			must.NoError(t, f.state.UpdateNodeStatus(structs.MsgTypeTestSetup, 50, id, structs.NodeStatusDown, 0, nil))
		}},
		{name: "ineligible", want: true, mark: true, node: ineligible},
		{name: "draining", want: true, mark: true, node: drain(false)},
		{name: "ineligible, the allocation is there already", update: true, node: ineligible},
		// Those that are there stay as well
		{name: "system, ineligible", kind: structs.JobTypeSystem, node: ineligible},
		{name: "sysbatch, ineligible", kind: structs.JobTypeSysBatch, node: ineligible},
		{name: "system, draining without system jobs", kind: structs.JobTypeSystem, node: drain(true)},
		{name: "system, draining", kind: structs.JobTypeSystem, want: true, mark: true, node: drain(false)},
		{name: "sysbatch, draining without system jobs", kind: structs.JobTypeSysBatch, want: true, mark: true, node: drain(true)},
		{name: "system, down", kind: structs.JobTypeSystem, want: true, node: func(t *testing.T, f *nomadFSM, id string) {
			must.NoError(t, f.state.UpdateNodeStatus(structs.MsgTypeTestSetup, 50, id, structs.NodeStatusDown, 0, nil))
		}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ci.Parallel(t)

			// The plan of a real scheduler for a job of one allocation, on a node beside
			// another one
			w := newPairWorld(t)
			job := w.job("a", func(j *structs.Job) {
				if tc.kind != "" {
					j.Type = tc.kind
				}
				if tc.kind == structs.JobTypeSystem {
					j.TaskGroups[0].ReschedulePolicy = nil
				}
			})
			eval := w.eval(job)
			plan := w.plan(w.snapshot(), eval)
			must.NotNil(t, plan)
			applier := newSimApplier()
			defer applier.Close()
			result, err := applier.Evaluate(w.snapshot(), plan)
			must.NoError(t, err)
			req := applier.Request(plan, result, time.Now())
			must.Len(t, 1, req.AllocsUpdated)
			nodeID := req.AllocsUpdated[0].NodeID
			buf, err := structs.Encode(structs.ApplyPlanResultsRequestType, req)
			must.NoError(t, err)

			apply := func(leader bool) *nomadFSM {
				f := testFSM(t)
				f.evalBroker.SetEnabled(leader)
				must.NoError(t, f.state.UpsertNode(structs.MsgTypeTestSetup, 10, w.node.Copy()))
				must.NoError(t, f.state.UpsertJob(structs.MsgTypeTestSetup, 11, nil, job.Copy()))
				must.NoError(t, f.state.UpsertEvals(structs.MsgTypeTestSetup, 12, []*structs.Evaluation{eval.Copy()}))
				if tc.update {
					there := req.AllocsUpdated[0].Copy()
					there.Job = job.Copy()
					must.NoError(t, f.state.UpsertAllocs(structs.MsgTypeTestSetup, 13, []*structs.Allocation{there}))
				}
				tc.node(t, f, nodeID)
				log := makeLog(buf)
				log.Index = 60
				must.Nil(t, f.Apply(log))
				return f
			}
			evals := func(f *nomadFSM) (out []*structs.Evaluation) {
				all, err := f.state.EvalsByJob(nil, job.Namespace, job.ID)
				must.NoError(t, err)
				for _, e := range all {
					if e.ID != eval.ID {
						out = append(out, e)
					}
				}
				return out
			}
			leader, follower := apply(true), apply(false)
			got := evals(leader)
			must.Eq(t, got, evals(follower))
			for _, f := range []*nomadFSM{leader, follower} {
				alloc, err := f.state.AllocByID(nil, req.AllocsUpdated[0].ID)
				must.NoError(t, err)
				must.Eq(t, tc.mark, alloc.DesiredTransition.ShouldMigrate())
			}
			if !tc.want {
				must.SliceEmpty(t, got)
				return
			}
			must.Len(t, 1, got)
			must.Eq(t, 1, leader.evalBroker.Stats().TotalReady)

			// It is published
			broker, err := leader.state.EventBroker()
			must.NoError(t, err)
			sub, err := broker.Subscribe(&stream.SubscribeRequest{Namespace: job.Namespace, Index: 60,
				Topics: map[structs.Topic][]string{structs.TopicEvaluation: {got[0].ID}}})
			must.NoError(t, err)
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			events, err := sub.Next(ctx)
			must.NoError(t, err)
			must.Eq(t, got[0].ID, events.Events[0].Payload.(*structs.EvaluationEvent).Evaluation.ID)

			// The scheduler places the allocation on another node
			w.state, w.index = leader.state, 100
			other := w.addNode("n2")
			next := w.plan(w.snapshot(), got[0])
			must.NotNil(t, next)
			must.Len(t, 1, next.NodeUpdate[nodeID])
			must.Len(t, 1, next.NodeAllocation[other.ID])
		})
	}
}
