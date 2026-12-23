// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package state

import (
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/bacanoo-io/norca/norca/ci"
	"github.com/bacanoo-io/norca/norca/helper/pointer"
	"github.com/bacanoo-io/norca/norca/helper/uuid"
	"github.com/bacanoo-io/norca/norca/norca/mock"
	"github.com/bacanoo-io/norca/norca/norca/structs"
	memdb "github.com/hashicorp/go-memdb"
	"github.com/shoenig/test/must"
)

func disruptionTestJob(t *testing.T, s *StateStore, index uint64, count int, budget *structs.DisruptionBudget) (*structs.Job, []*structs.Allocation) {
	t.Helper()
	job := mock.Job()
	job.TaskGroups[0].Count = count
	job.TaskGroups[0].Disruption = budget
	must.NoError(t, s.UpsertJob(structs.MsgTypeTestSetup, index, nil, job))

	allocs := make([]*structs.Allocation, count)
	for i := range allocs {
		a := mock.Alloc()
		a.Job = job
		a.JobID = job.ID
		a.TaskGroup = job.TaskGroups[0].Name
		a.ClientStatus = structs.AllocClientStatusRunning
		a.DeploymentStatus = &structs.AllocDeploymentStatus{Healthy: pointer.Of(true)}
		allocs[i] = a
	}
	must.NoError(t, s.UpsertAllocs(structs.MsgTypeTestSetup, index+1, allocs))
	return job, allocs
}

func TestStateStore_EvictAlloc(t *testing.T) {
	ci.Parallel(t)

	s := testStateStore(t)
	job, allocs := disruptionTestJob(t, s, 100, 4, &structs.DisruptionBudget{MaxUnavailable: "1"})

	evict := func(index uint64, alloc *structs.Allocation) (bool, error) {
		eval := mock.Eval()
		eval.JobID = job.ID
		return s.EvictAlloc(structs.AllocEvictRequestType, index, &structs.AllocEvictRequest{
			AllocID: alloc.ID, Eval: eval, NoShutdownDelay: true,
		})
	}

	// The first eviction is allowed
	evicted, err := evict(200, allocs[0])
	must.NoError(t, err)
	must.True(t, evicted)

	out, err := s.AllocByID(nil, allocs[0].ID)
	must.NoError(t, err)
	must.True(t, out.DesiredTransition.ShouldMigrate())
	must.True(t, out.DesiredTransition.ShouldIgnoreShutdownDelay())
	must.Eq(t, 200, out.ModifyIndex)
	evals, err := s.EvalsByJob(nil, job.Namespace, job.ID)
	must.NoError(t, err)
	must.Len(t, 1, evals)

	// Evicting the same allocation again is a no-op
	evicted, err = evict(201, allocs[0])
	must.NoError(t, err)
	must.False(t, evicted)

	// The second one exceeds the budget while the first is pending
	evicted, err = evict(202, allocs[1])
	must.True(t, errors.Is(err, structs.ErrDisruptionBudgetExceeded))
	must.False(t, evicted)
	out, err = s.AllocByID(nil, allocs[1].ID)
	must.NoError(t, err)
	must.False(t, out.DesiredTransition.ShouldMigrate())
	evals, err = s.EvalsByJob(nil, job.Namespace, job.ID)
	must.NoError(t, err)
	must.Len(t, 1, evals)

	// An unhealthy allocation can be evicted while the group meets its
	// requirement: 3 healthy allocations, 3 required
	unhealthy := allocs[2].Copy()
	unhealthy.DeploymentStatus = &structs.AllocDeploymentStatus{Healthy: pointer.Of(false)}
	must.NoError(t, s.UpdateAllocsFromClient(structs.MsgTypeTestSetup, 203, []*structs.Allocation{unhealthy}))
	_, err = evict(204, allocs[1])
	must.True(t, errors.Is(err, structs.ErrDisruptionBudgetExceeded))
	// ...but not after that, as the group is below the requirement
	evicted, err = evict(205, allocs[2])
	must.True(t, errors.Is(err, structs.ErrDisruptionBudgetExceeded))
	must.False(t, evicted)

	// Unknown allocations
	_, err = s.EvictAlloc(structs.AllocEvictRequestType, 206, &structs.AllocEvictRequest{AllocID: uuid.Generate()})
	must.True(t, structs.IsErrUnknownAllocation(err))
}

func TestStateStore_EvictAlloc_NoBudget(t *testing.T) {
	ci.Parallel(t)

	s := testStateStore(t)
	_, allocs := disruptionTestJob(t, s, 100, 2, nil)

	for i, alloc := range allocs {
		evicted, err := s.EvictAlloc(structs.AllocEvictRequestType, uint64(200+i), &structs.AllocEvictRequest{AllocID: alloc.ID})
		must.NoError(t, err)
		must.True(t, evicted)
	}
}

func TestStateStore_DisruptionStatusByJob(t *testing.T) {
	ci.Parallel(t)

	s := testStateStore(t)
	job, allocs := disruptionTestJob(t, s, 100, 6, &structs.DisruptionBudget{MinHealthy: "50%"})

	stopped := allocs[0].Copy()
	stopped.DesiredStatus = structs.AllocDesiredStatusStop
	must.NoError(t, s.UpsertAllocs(structs.MsgTypeTestSetup, 110, []*structs.Allocation{stopped}))

	out, index, err := s.DisruptionStatusByJob(nil, job.Namespace, job.ID)
	must.NoError(t, err)
	must.Eq(t, 110, index)
	must.MapLen(t, 1, out)
	status := out[job.TaskGroups[0].Name]
	must.Eq(t, 5, status.Healthy)
	must.Eq(t, 3, status.RequiredHealthy)
	must.Eq(t, 2, status.DisruptionsAllowed)

	out, _, err = s.DisruptionStatusByJob(nil, job.Namespace, "missing")
	must.NoError(t, err)
	must.Nil(t, out)
}

func TestEventsFromChanges_AllocEvict(t *testing.T) {
	ci.Parallel(t)
	s := TestStateStoreCfg(t, TestStateStorePublisher(t))
	defer s.StopEventBroker()

	job, allocs := disruptionTestJob(t, s, 10, 2, &structs.DisruptionBudget{MinHealthy: "1"})
	eval := mock.Eval()
	eval.JobID = job.ID

	evicted, err := s.EvictAlloc(structs.AllocEvictRequestType, 100,
		&structs.AllocEvictRequest{AllocID: allocs[0].ID, Eval: eval})
	must.NoError(t, err)
	must.True(t, evicted)

	events := WaitForEvents(t, s, 100, 1, 1*time.Second)
	must.Len(t, 2, events)
	topics := map[structs.Topic]bool{}
	for _, e := range events {
		must.Eq(t, structs.TypeAllocationEvicted, e.Type)
		topics[e.Topic] = true
	}
	must.True(t, topics[structs.TopicAllocation])
	must.True(t, topics[structs.TopicEvaluation])
}

// moveTestNode registers a ready node a move can target.
func moveTestNode(t *testing.T, s *StateStore, index uint64) *structs.Node {
	t.Helper()
	node := mock.Node()
	must.NoError(t, s.UpsertNode(structs.MsgTypeTestSetup, index, node))
	return node
}

// moveTestRequest returns the request of a move of alloc, planned on the
// stored job of the allocation.
func moveTestRequest(t *testing.T, s *StateStore, alloc *structs.Allocation, nodeID, datacenter string) *structs.AllocEvictRequest {
	t.Helper()
	job, err := s.JobByID(nil, alloc.Namespace, alloc.JobID)
	must.NoError(t, err)
	must.NotNil(t, job)

	eval := mock.Eval()
	eval.JobID = alloc.JobID
	return &structs.AllocEvictRequest{
		AllocID: alloc.ID,
		Eval:    eval,
		Move: &structs.AllocMoveTarget{
			NodeID:         nodeID,
			Datacenter:     datacenter,
			JobCreateIndex: job.CreateIndex,
			JobModifyIndex: job.JobModifyIndex,
			JobVersion:     job.Version,
		},
	}
}

func mustAlloc(t *testing.T, s *StateStore, id string) *structs.Allocation {
	t.Helper()
	alloc, err := s.AllocByID(nil, id)
	must.NoError(t, err)
	must.NotNil(t, alloc)
	return alloc
}

func TestStateStore_EvictAlloc_Move(t *testing.T) {
	ci.Parallel(t)

	s := testStateStore(t)
	job, allocs := disruptionTestJob(t, s, 100, 4, nil)
	node := moveTestNode(t, s, 110)

	// What an old marker left on allocations that are not marked any more
	must.NoError(t, s.UpdateAllocsDesiredTransitions(structs.MsgTypeTestSetup, 111, map[string]*structs.DesiredTransition{
		allocs[0].ID: {MigrateDatacenter: pointer.Of("old-dc"), NoShutdownDelay: pointer.Of(true)},
		allocs[1].ID: {MigrateNode: pointer.Of("old-node"), MigrateHintSoft: pointer.Of(false)},
	}, nil))

	cases := []struct {
		name             string
		alloc            *structs.Allocation
		node, datacenter string
	}{
		{name: "node", alloc: allocs[0], node: node.ID},
		{name: "datacenter", alloc: allocs[1], datacenter: "dc2"},
	}
	for i, tc := range cases {
		index := uint64(200 + i)
		req := moveTestRequest(t, s, tc.alloc, tc.node, tc.datacenter)
		// A move never skips the shutdown delay
		req.NoShutdownDelay = true

		moved, err := s.EvictAlloc(structs.AllocEvictRequestType, index, req)
		must.NoError(t, err, must.Sprint(tc.name))
		must.True(t, moved, must.Sprint(tc.name))

		out := mustAlloc(t, s, tc.alloc.ID)
		must.Eq(t, structs.DesiredTransition{
			Migrate:           pointer.Of(true),
			NoShutdownDelay:   pointer.Of(false),
			MigrateNode:       pointer.Of(tc.node),
			MigrateDatacenter: pointer.Of(tc.datacenter),
			MigrateHintSoft:   pointer.Of(true),
		}, out.DesiredTransition, must.Sprint(tc.name))
		must.Eq(t, index, out.ModifyIndex)
		must.Eq(t, index, out.AllocModifyIndex)

		// The evaluation is written with the mark
		eval, err := s.EvalByID(nil, req.Eval.ID)
		must.NoError(t, err)
		must.NotNil(t, eval)
		must.Eq(t, index, eval.CreateIndex)
	}

	// A write of the servers to the job that is no new version does not
	// outdate the plan of a move
	req := moveTestRequest(t, s, allocs[2], node.ID, "")
	must.NoError(t, s.UpdateJobStability(210, job.Namespace, job.ID, job.Version, true))
	stored, err := s.JobByID(nil, job.Namespace, job.ID)
	must.NoError(t, err)
	must.Eq(t, 210, stored.ModifyIndex)
	moved, err := s.EvictAlloc(structs.AllocEvictRequestType, 211, req)
	must.NoError(t, err)
	must.True(t, moved)

	// An eviction without a target writes no hint
	moved, err = s.EvictAlloc(structs.AllocEvictRequestType, 212, &structs.AllocEvictRequest{AllocID: allocs[3].ID})
	must.NoError(t, err)
	must.True(t, moved)
	must.Eq(t, structs.DesiredTransition{
		Migrate: pointer.Of(true), NoShutdownDelay: pointer.Of(false),
	}, mustAlloc(t, s, allocs[3].ID).DesiredTransition)
}

func TestStateStore_EvictAlloc_MoveChanged(t *testing.T) {
	ci.Parallel(t)

	cases := []struct {
		name string
		// change happens between the plan of the move and its write
		change func(t *testing.T, s *StateStore, job *structs.Job, node *structs.Node)
		want   string
	}{
		{
			name: "job version",
			change: func(t *testing.T, s *StateStore, job *structs.Job, _ *structs.Node) {
				job = job.Copy()
				job.Priority++
				must.NoError(t, s.UpsertJob(structs.MsgTypeTestSetup, 150, nil, job))
			},
			want: "has a new version",
		},
		{
			name: "job purged",
			change: func(t *testing.T, s *StateStore, job *structs.Job, _ *structs.Node) {
				must.NoError(t, s.DeleteJob(150, job.Namespace, job.ID))
			},
			want: "is gone",
		},
		{
			name: "job purged and registered again",
			change: func(t *testing.T, s *StateStore, job *structs.Job, _ *structs.Node) {
				must.NoError(t, s.DeleteJob(150, job.Namespace, job.ID))
				job = job.Copy()
				job.Version = 0
				must.NoError(t, s.UpsertJob(structs.MsgTypeTestSetup, 151, nil, job))
			},
			want: "was registered again",
		},
		{
			name: "job stopped",
			change: func(t *testing.T, s *StateStore, job *structs.Job, _ *structs.Node) {
				job = job.Copy()
				job.Stop = true
				must.NoError(t, s.UpsertJob(structs.MsgTypeTestSetup, 150, nil, job))
			},
			want: "is stopped",
		},
		{
			name: "node gone",
			change: func(t *testing.T, s *StateStore, _ *structs.Job, node *structs.Node) {
				must.NoError(t, s.DeleteNode(structs.MsgTypeTestSetup, 150, []string{node.ID}))
			},
			want: "is gone",
		},
		{
			name: "node down",
			change: func(t *testing.T, s *StateStore, _ *structs.Job, node *structs.Node) {
				must.NoError(t, s.UpdateNodeStatus(structs.MsgTypeTestSetup, 150, node.ID, structs.NodeStatusDown, 1, nil))
			},
			want: "has the status down",
		},
		{
			name: "node ineligible",
			change: func(t *testing.T, s *StateStore, _ *structs.Job, node *structs.Node) {
				must.NoError(t, s.UpdateNodeEligibility(structs.MsgTypeTestSetup, 150, node.ID,
					structs.NodeSchedulingIneligible, 1, nil, false))
			},
			want: "is not eligible",
		},
		{
			name: "node draining",
			change: func(t *testing.T, s *StateStore, _ *structs.Job, node *structs.Node) {
				must.NoError(t, s.UpdateNodeDrain(structs.MsgTypeTestSetup, 150, node.ID,
					&structs.DrainStrategy{DrainSpec: structs.DrainSpec{Deadline: time.Hour}}, false, 1, nil, nil, ""))
			},
			want: "is draining",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			s := testStateStore(t)
			// The budget has nothing to spare: the change is named first
			job, allocs := disruptionTestJob(t, s, 100, 2, &structs.DisruptionBudget{MinHealthy: "2"})
			node := moveTestNode(t, s, 110)
			req := moveTestRequest(t, s, allocs[0], node.ID, "")

			tc.change(t, s, job, node)
			before := mustAlloc(t, s, allocs[0].ID)
			allocsIndex, err := s.Index("allocs")
			must.NoError(t, err)

			moved, err := s.EvictAlloc(structs.AllocEvictRequestType, 200, req)
			must.ErrorIs(t, err, structs.ErrAllocMoveChanged)
			must.ErrorContains(t, err, tc.want)
			must.False(t, moved)

			must.Eq(t, before, mustAlloc(t, s, allocs[0].ID))
			after, err := s.Index("allocs")
			must.NoError(t, err)
			must.Eq(t, allocsIndex, after)
			eval, err := s.EvalByID(nil, req.Eval.ID)
			must.NoError(t, err)
			must.Nil(t, eval)
		})
	}

	// Each value of the job is checked on its own
	for name, change := range map[string]func(*structs.AllocMoveTarget){
		"create index": func(m *structs.AllocMoveTarget) { m.JobCreateIndex++ },
		"modify index": func(m *structs.AllocMoveTarget) { m.JobModifyIndex++ },
		"version":      func(m *structs.AllocMoveTarget) { m.JobVersion++ },
	} {
		t.Run(name, func(t *testing.T) {
			s := testStateStore(t)
			_, allocs := disruptionTestJob(t, s, 100, 1, nil)
			req := moveTestRequest(t, s, allocs[0], "", "dc2")
			change(req.Move)

			moved, err := s.EvictAlloc(structs.AllocEvictRequestType, 200, req)
			must.ErrorIs(t, err, structs.ErrAllocMoveChanged)
			must.False(t, moved)
		})
	}
}

func TestStateStore_EvictAlloc_MoveBudget(t *testing.T) {
	ci.Parallel(t)

	t.Run("nothing to spare", func(t *testing.T) {
		s := testStateStore(t)
		_, allocs := disruptionTestJob(t, s, 100, 3, &structs.DisruptionBudget{MinHealthy: "3"})
		node := moveTestNode(t, s, 110)

		req := moveTestRequest(t, s, allocs[0], node.ID, "")
		moved, err := s.EvictAlloc(structs.AllocEvictRequestType, 200, req)
		must.ErrorIs(t, err, structs.ErrDisruptionBudgetExceeded)
		must.False(t, moved)
		must.Eq(t, structs.DesiredTransition{}, mustAlloc(t, s, allocs[0].ID).DesiredTransition)
	})

	t.Run("parallel", func(t *testing.T) {
		s := testStateStore(t)
		job, allocs := disruptionTestJob(t, s, 100, 10, &structs.DisruptionBudget{MaxUnavailable: "1"})
		node := moveTestNode(t, s, 110)

		// Every move is planned on the same state
		reqs := make([]*structs.AllocEvictRequest, len(allocs))
		for i, alloc := range allocs {
			reqs[i] = moveTestRequest(t, s, alloc, node.ID, "")
		}

		moved := make([]bool, len(reqs))
		errs := make([]error, len(reqs))
		var wg sync.WaitGroup
		for i, req := range reqs {
			wg.Go(func() {
				moved[i], errs[i] = s.EvictAlloc(structs.AllocEvictRequestType, uint64(200+i), req)
			})
		}
		wg.Wait()

		written := 0
		for i := range reqs {
			if moved[i] {
				must.NoError(t, errs[i])
				written++
				continue
			}
			must.ErrorIs(t, errs[i], structs.ErrDisruptionBudgetExceeded)
		}
		must.Eq(t, 1, written)

		marked := 0
		for _, alloc := range allocs {
			if mustAlloc(t, s, alloc.ID).DesiredTransition.ShouldMigrate() {
				marked++
			}
		}
		must.Eq(t, 1, marked)
		evals, err := s.EvalsByJob(nil, job.Namespace, job.ID)
		must.NoError(t, err)
		must.Len(t, 1, evals)
	})
}

func TestStateStore_DesiredTransition_FirstMarkerWins(t *testing.T) {
	ci.Parallel(t)

	update := func(t *testing.T, s *StateStore, index uint64, allocID string, transition *structs.DesiredTransition, evals ...*structs.Evaluation) {
		t.Helper()
		given := *transition
		must.NoError(t, s.UpdateAllocsDesiredTransitions(structs.MsgTypeTestSetup, index,
			map[string]*structs.DesiredTransition{allocID: transition}, evals))
		// The transition belongs to the caller
		must.Eq(t, given, *transition)
	}

	t.Run("a move, then a drain", func(t *testing.T) {
		s := testStateStore(t)
		_, allocs := disruptionTestJob(t, s, 100, 1, nil)
		node := moveTestNode(t, s, 110)
		moved, err := s.EvictAlloc(structs.AllocEvictRequestType, 200, moveTestRequest(t, s, allocs[0], node.ID, ""))
		must.NoError(t, err)
		must.True(t, moved)

		update(t, s, 201, allocs[0].ID, &structs.DesiredTransition{
			Migrate: pointer.Of(true), MigrateDatacenter: pointer.Of("dc1"),
		})
		out := mustAlloc(t, s, allocs[0].ID)
		datacenter, nodeID := out.DesiredTransition.MigrateHint()
		must.Eq(t, "", datacenter)
		must.Eq(t, node.ID, nodeID)
		must.True(t, *out.DesiredTransition.MigrateHintSoft)
		must.Eq(t, 201, out.ModifyIndex)
	})

	t.Run("a drain, then a move", func(t *testing.T) {
		s := testStateStore(t)
		_, allocs := disruptionTestJob(t, s, 100, 1, nil)
		node := moveTestNode(t, s, 110)
		drain := structs.DesiredTransition{Migrate: pointer.Of(true), MigrateDatacenter: pointer.Of("dc1")}
		update(t, s, 200, allocs[0].ID, &drain)

		moved, err := s.EvictAlloc(structs.AllocEvictRequestType, 201, moveTestRequest(t, s, allocs[0], node.ID, ""))
		must.NoError(t, err)
		must.False(t, moved)
		must.Eq(t, drain, mustAlloc(t, s, allocs[0].ID).DesiredTransition)

		// The hint stays one of a drain: hard, and without a node
		update(t, s, 202, allocs[0].ID, &structs.DesiredTransition{
			Migrate: pointer.Of(true), MigrateNode: pointer.Of(node.ID),
			MigrateDatacenter: pointer.Of(""), MigrateHintSoft: pointer.Of(true),
		})
		must.Eq(t, drain, mustAlloc(t, s, allocs[0].ID).DesiredTransition)
	})

	t.Run("a mark that is taken back", func(t *testing.T) {
		s := testStateStore(t)
		_, allocs := disruptionTestJob(t, s, 100, 3, nil)
		marked := structs.DesiredTransition{
			Migrate: pointer.Of(true), MigrateDatacenter: pointer.Of("dc7"), MigrateNode: pointer.Of("n"),
			MigrateHintSoft: pointer.Of(true), NoShutdownDelay: pointer.Of(true),
		}
		want := structs.DesiredTransition{Migrate: pointer.Of(false), NoShutdownDelay: pointer.Of(true)}
		for i, back := range []structs.DesiredTransition{
			{Migrate: pointer.Of(false)},
			{Migrate: pointer.Of(false), MigrateDatacenter: pointer.Of("dc1"), MigrateHintSoft: pointer.Of(false)},
		} {
			update(t, s, 200, allocs[i].ID, &marked)
			update(t, s, 201, allocs[i].ID, &structs.DesiredTransition{NoShutdownDelay: pointer.Of(true)})
			must.Eq(t, marked, mustAlloc(t, s, allocs[i].ID).DesiredTransition)
			given := back
			update(t, s, 202, allocs[i].ID, &given)
			must.Eq(t, want, mustAlloc(t, s, allocs[i].ID).DesiredTransition)
			must.Eq(t, back, given)
		}

		// Without a mark there is nothing to take back, and no hint to keep.
		update(t, s, 203, allocs[2].ID, &structs.DesiredTransition{Migrate: pointer.Of(false), MigrateNode: pointer.Of("n")})
		must.Eq(t, structs.DesiredTransition{Migrate: pointer.Of(false)}, mustAlloc(t, s, allocs[2].ID).DesiredTransition)
	})

	t.Run("a marker without a hint", func(t *testing.T) {
		s := testStateStore(t)
		_, allocs := disruptionTestJob(t, s, 100, 1, nil)
		update(t, s, 200, allocs[0].ID, &structs.DesiredTransition{Migrate: pointer.Of(true)})
		update(t, s, 201, allocs[0].ID, &structs.DesiredTransition{
			Migrate: pointer.Of(true), MigrateDatacenter: pointer.Of("dc1"),
		})
		must.Eq(t, structs.DesiredTransition{Migrate: pointer.Of(true)}, mustAlloc(t, s, allocs[0].ID).DesiredTransition)
	})

	t.Run("the rest of an update applies", func(t *testing.T) {
		s := testStateStore(t)
		_, allocs := disruptionTestJob(t, s, 100, 1, nil)
		move := moveTestRequest(t, s, allocs[0], "", "dc2")
		moved, err := s.EvictAlloc(structs.AllocEvictRequestType, 200, move)
		must.NoError(t, err)
		must.True(t, moved)

		// As a stop of the allocation by an operator
		eval := mock.Eval()
		eval.JobID = allocs[0].JobID
		update(t, s, 201, allocs[0].ID, &structs.DesiredTransition{
			Migrate: pointer.Of(true), NoShutdownDelay: pointer.Of(true),
		}, eval)
		out := mustAlloc(t, s, allocs[0].ID)
		must.True(t, out.DesiredTransition.ShouldIgnoreShutdownDelay())
		datacenter, _ := out.DesiredTransition.MigrateHint()
		must.Eq(t, "dc2", datacenter)
		stored, err := s.EvalByID(nil, eval.ID)
		must.NoError(t, err)
		must.NotNil(t, stored)
	})

	t.Run("a marked allocation that ended", func(t *testing.T) {
		s := testStateStore(t)
		_, allocs := disruptionTestJob(t, s, 100, 1, nil)
		drain := structs.DesiredTransition{Migrate: pointer.Of(true), MigrateDatacenter: pointer.Of("dc1")}
		update(t, s, 200, allocs[0].ID, &drain)
		failed := mustAlloc(t, s, allocs[0].ID).Copy()
		failed.ClientStatus = structs.AllocClientStatusFailed
		must.NoError(t, s.UpdateAllocsFromClient(structs.MsgTypeTestSetup, 201, []*structs.Allocation{failed}))

		// The scheduler reads the hint of an allocation that failed as well.
		// A forced reschedule is written, and changes no hint.
		update(t, s, 202, allocs[0].ID, &structs.DesiredTransition{
			Migrate: pointer.Of(true), ForceReschedule: pointer.Of(true), MigrateNode: pointer.Of("other"),
			MigrateDatacenter: pointer.Of("dc2"), MigrateHintSoft: pointer.Of(true),
		})
		want := drain
		want.ForceReschedule = pointer.Of(true)
		must.Eq(t, want, mustAlloc(t, s, allocs[0].ID).DesiredTransition)
	})

	t.Run("not marked", func(t *testing.T) {
		s := testStateStore(t)
		_, allocs := disruptionTestJob(t, s, 100, 1, nil)
		drain := structs.DesiredTransition{Migrate: pointer.Of(true), MigrateDatacenter: pointer.Of("dc1")}
		update(t, s, 200, allocs[0].ID, &drain)
		must.Eq(t, drain, mustAlloc(t, s, allocs[0].ID).DesiredTransition)
	})
}

// TestStateStore_DesiredTransition_NewMarker asserts that a marker of an
// allocation whose earlier mark was taken back starts without its hint.
func TestStateStore_DesiredTransition_NewMarker(t *testing.T) {
	ci.Parallel(t)

	drain := func(transition *structs.DesiredTransition) func(*StateStore, string) error {
		return func(s *StateStore, allocID string) error {
			return s.UpdateAllocsDesiredTransitions(structs.MsgTypeTestSetup, 202,
				map[string]*structs.DesiredTransition{allocID: transition}, nil)
		}
	}
	cases := []struct {
		name string
		mark func(s *StateStore, allocID string) error
		// want is the datacenter of the hint, nil for none
		want *string
	}{
		{
			name: "drain with a datacenter",
			mark: drain(&structs.DesiredTransition{Migrate: pointer.Of(true), MigrateDatacenter: pointer.Of("dc1")}),
			want: pointer.Of("dc1"),
		},
		{
			name: "drain without a hint",
			mark: drain(&structs.DesiredTransition{Migrate: pointer.Of(true)}),
		},
		{
			name: "eviction",
			mark: func(s *StateStore, allocID string) error {
				_, err := s.EvictAlloc(structs.AllocEvictRequestType, 202, &structs.AllocEvictRequest{AllocID: allocID})
				return err
			},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			s := testStateStore(t)
			_, allocs := disruptionTestJob(t, s, 100, 1, nil)
			node := moveTestNode(t, s, 110)
			moved, err := s.EvictAlloc(structs.AllocEvictRequestType, 200, moveTestRequest(t, s, allocs[0], node.ID, ""))
			must.NoError(t, err)
			must.True(t, moved)
			must.NoError(t, s.UpdateAllocsDesiredTransitions(structs.MsgTypeTestSetup, 201,
				map[string]*structs.DesiredTransition{allocs[0].ID: {Migrate: pointer.Of(false)}}, nil))

			must.NoError(t, tc.mark(s, allocs[0].ID))
			must.Eq(t, structs.DesiredTransition{
				Migrate:           pointer.Of(true),
				NoShutdownDelay:   pointer.Of(false),
				MigrateDatacenter: tc.want,
			}, mustAlloc(t, s, allocs[0].ID).DesiredTransition)
		})
	}
}

// TestStateStore_EvictAlloc_Gate evicts while a version waits for its approval: the
// budget and the count are those of the version that runs.
func TestStateStore_EvictAlloc_Gate(t *testing.T) {
	ci.Parallel(t)

	s := testStateStore(t)
	job, allocs := disruptionTestJob(t, s, 100, 4, &structs.DisruptionBudget{MaxUnavailable: "1"})
	group := job.TaskGroups[0].Name

	next := job.Copy()
	next.Gated = true
	next.TaskGroups[0].Count = 1
	next.TaskGroups[0].Tasks[0].Env = map[string]string{"VERSION": "2"}
	must.NoError(t, s.UpsertJob(structs.MsgTypeTestSetup, 110, nil, next))
	evict := func(index uint64, alloc *structs.Allocation) error {
		_, err := s.EvictAlloc(structs.AllocEvictRequestType, index, &structs.AllocEvictRequest{AllocID: alloc.ID})
		return err
	}
	required := func() int {
		out, _, err := s.DisruptionStatusByJob(nil, job.Namespace, job.ID)
		must.NoError(t, err)
		must.MapContainsKey(t, out, group)
		return out[group].RequiredHealthy
	}

	// Before the evaluation that creates the deployment, and while that waits
	must.Eq(t, 3, required())
	must.NoError(t, evict(120, allocs[0]))
	must.ErrorIs(t, evict(121, allocs[1]), structs.ErrDisruptionBudgetExceeded)
	stored, err := s.JobByID(nil, job.Namespace, job.ID)
	must.NoError(t, err)
	d := structs.NewDeployment(stored, 50)
	d.Status = structs.DeploymentStatusPending
	d.Gate = &structs.DeploymentGate{}
	d.TaskGroups[group] = &structs.DeploymentState{DesiredTotal: 1}
	must.NoError(t, s.UpsertDeployment(130, d))
	must.Eq(t, 3, required())
	must.ErrorIs(t, evict(131, allocs[1]), structs.ErrDisruptionBudgetExceeded)

	// Approved: 3 are healthy, none has to be
	d = d.Copy()
	d.Status = structs.DeploymentStatusRunning
	d.Gate.Decision = structs.DeploymentGateApproved
	must.NoError(t, s.UpsertDeployment(140, d))
	must.Eq(t, 0, required())
	must.NoError(t, evict(141, allocs[1]))
}

// TestStateStore_HealthEndsMove tests when the health of an allocation tells that a move
// is over that a deployment waits for.
func TestStateStore_HealthEndsMove(t *testing.T) {
	ci.Parallel(t)
	for _, c := range []struct {
		name   string
		change func(job *structs.Job, d *structs.Deployment, moved, alloc, update *structs.Allocation)
		want   bool
	}{
		{"outside the deployment", nil, true},
		{"unhealthy", func(_ *structs.Job, _ *structs.Deployment, _, _, update *structs.Allocation) {
			update.DeploymentStatus.Healthy = pointer.Of(false)
		}, true},
		{"no health yet", func(_ *structs.Job, _ *structs.Deployment, _, _, update *structs.Allocation) {
			update.DeploymentStatus = nil
		}, false},
		{"ended without a health", func(_ *structs.Job, _ *structs.Deployment, _, _, update *structs.Allocation) {
			update.DeploymentStatus, update.ClientStatus = nil, structs.AllocClientStatusFailed
		}, true},
		{"part of the deployment, ended without a health", func(_ *structs.Job, d *structs.Deployment, _, alloc, update *structs.Allocation) {
			alloc.DeploymentID = d.ID
			update.DeploymentStatus, update.ClientStatus = nil, structs.AllocClientStatusFailed
		}, true},
		{"known before", func(_ *structs.Job, _ *structs.Deployment, _, alloc, _ *structs.Allocation) {
			alloc.DeploymentStatus = &structs.AllocDeploymentStatus{Healthy: pointer.Of(true)}
		}, false},
		{"replaces nothing", func(_ *structs.Job, _ *structs.Deployment, _, alloc, _ *structs.Allocation) {
			alloc.PreviousAllocation = ""
		}, false},
		{"not moved", func(_ *structs.Job, _ *structs.Deployment, moved, _, _ *structs.Allocation) {
			moved.DesiredTransition = structs.DesiredTransition{}
		}, false},
		{"part of the deployment", func(_ *structs.Job, d *structs.Deployment, _, alloc, _ *structs.Allocation) {
			alloc.DeploymentID = d.ID
		}, false},
		{"the deployment is over", func(_ *structs.Job, d *structs.Deployment, _, _, _ *structs.Allocation) {
			d.Status = structs.DeploymentStatusSuccessful
		}, false},
		{"no disruption block", func(job *structs.Job, _ *structs.Deployment, _, _, _ *structs.Allocation) {
			job.TaskGroups[0].Disruption = nil
		}, false},
	} {
		t.Run(c.name, func(t *testing.T) {
			job := mock.Job()
			job.TaskGroups[0].Disruption = &structs.DisruptionBudget{MinHealthy: "4"}
			d := structs.NewDeployment(job, 50)
			newAlloc := func() *structs.Allocation {
				a := mock.Alloc()
				a.Job, a.JobID, a.DeploymentID, a.DeploymentStatus = job, job.ID, "", nil
				return a
			}
			moved, alloc := newAlloc(), newAlloc()
			moved.DesiredTransition.Migrate = pointer.Of(true)
			alloc.PreviousAllocation = moved.ID
			update := alloc.Copy()
			update.DeploymentStatus = &structs.AllocDeploymentStatus{Healthy: pointer.Of(true)}
			if c.change != nil {
				c.change(job, d, moved, alloc, update)
			}

			store := testStateStore(t)
			must.NoError(t, store.UpsertJob(structs.MsgTypeTestSetup, 10, nil, job))
			must.NoError(t, store.UpsertDeployment(11, d))
			must.NoError(t, store.UpsertAllocs(structs.MsgTypeTestSetup, 12, []*structs.Allocation{moved, alloc}))
			got, err := store.HealthEndsMove(alloc, update)
			must.NoError(t, err)
			must.Eq(t, c.want, got)
		})
	}
}

// TestStateStore_UpdateAllocsDesiredTransitionsInBudget tests that the marks of a drain
// are checked against the disruption budget as it is when they are written.
func TestStateStore_UpdateAllocsDesiredTransitionsInBudget(t *testing.T) {
	ci.Parallel(t)

	s := testStateStore(t)
	job, allocs := disruptionTestJob(t, s, 100, 6, &structs.DisruptionBudget{MinHealthy: "4"})
	_, others := disruptionTestJob(t, s, 200, 3, nil)
	slices.SortFunc(allocs, func(a, b *structs.Allocation) int { return strings.Compare(a.ID, b.ID) })
	marks := make(map[string]*structs.DesiredTransition)
	for _, a := range append(slices.Clone(allocs), others...) {
		marks[a.ID] = &structs.DesiredTransition{Migrate: pointer.Of(true)}
	}
	delete(marks, allocs[5].ID)
	marks[uuid.Generate()] = &structs.DesiredTransition{Migrate: pointer.Of(true)} // gone
	marked := func() (ids []string) {
		for _, a := range allocs {
			if mustAlloc(t, s, a.ID).DesiredTransition.ShouldMigrate() {
				ids = append(ids, a.ID)
			}
		}
		return ids
	}

	// One is evicted after the drain was decided: only one more may go.
	_, err := s.EvictAlloc(structs.AllocEvictRequestType, 300, &structs.AllocEvictRequest{AllocID: allocs[5].ID})
	must.NoError(t, err)
	eval := mock.Eval()
	eval.JobID = job.ID
	must.NoError(t, s.UpdateAllocsDesiredTransitionsInBudget(structs.MsgTypeTestSetup, 301, marks, []*structs.Evaluation{eval}))
	must.Eq(t, []string{allocs[0].ID, allocs[5].ID}, marked())
	for _, a := range others {
		must.True(t, mustAlloc(t, s, a.ID).DesiredTransition.ShouldMigrate())
	}
	got, err := s.EvalByID(nil, eval.ID)
	must.NoError(t, err)
	must.NotNil(t, got)

	// Nothing more goes, and what is marked is written again.
	must.NoError(t, s.UpdateAllocsDesiredTransitionsInBudget(structs.MsgTypeTestSetup, 302, marks, nil))
	must.Eq(t, []string{allocs[0].ID, allocs[5].ID}, marked())
	must.Eq(t, 302, mustAlloc(t, s, allocs[0].ID).AllocModifyIndex)
	must.Eq(t, 101, mustAlloc(t, s, allocs[1].ID).AllocModifyIndex)
	must.MapLen(t, 9, marks, must.Sprint("the request of the caller was changed"))

	// Without the budget all go, as at the deadline of a drain.
	must.NoError(t, s.UpdateAllocsDesiredTransitions(structs.MsgTypeTestSetup, 303, marks, nil))
	must.Len(t, 6, marked())
}

// BenchmarkUpdateAllocsDesiredTransitions marks the 200 allocations of a node, with and
// without the check of the disruption budget.
// TestStateStore_StartingVersion tests that only a pending evaluation of the job itself
// counts: not one of a job whose ID begins the same, or differs in upper and lower case.
// A reader that waits is woken when the evaluation is complete.
func TestStateStore_StartingVersion(t *testing.T) {
	ci.Parallel(t)

	s := testStateStore(t)
	job, _ := disruptionTestJob(t, s, 100, 2, &structs.DisruptionBudget{MaxUnavailable: "1"})
	index := uint64(200)
	put := func(e *structs.Evaluation, jobID, status string) *structs.Evaluation {
		t.Helper()
		e = e.Copy()
		e.JobID, e.Status = jobID, status
		index++
		must.NoError(t, s.UpsertEvals(structs.MsgTypeTestSetup, index, []*structs.Evaluation{e}))
		return e
	}
	starting := func(ws memdb.WatchSet) bool {
		t.Helper()
		got, err := s.StartingVersion(ws, job, nil)
		must.NoError(t, err)
		return got != nil
	}

	put(mock.Eval(), job.ID+"-1", structs.EvalStatusPending)
	put(mock.Eval(), strings.ToUpper(job.ID), structs.EvalStatusPending)
	put(mock.Eval(), job.ID, structs.EvalStatusComplete)
	put(mock.Eval(), job.ID, structs.EvalStatusBlocked)
	ws := memdb.NewWatchSet()
	must.False(t, starting(ws))
	eval := put(mock.Eval(), job.ID, structs.EvalStatusPending)
	must.False(t, ws.Watch(time.After(5*time.Second)), must.Sprint("not woken by the new evaluation"))

	ws = memdb.NewWatchSet()
	must.True(t, starting(ws))
	put(eval, job.ID, structs.EvalStatusComplete)
	must.False(t, ws.Watch(time.After(5*time.Second)), must.Sprint("not woken by the end of the evaluation"))
	must.False(t, starting(nil))
}

// BenchmarkUpdateAllocsDesiredTransitionsInBudget_Evals marks 200 allocations of jobs
// without a deployment, for which the evaluations are looked up. own are the complete
// ones of each job, others those of jobs whose ID begins the same.
func BenchmarkUpdateAllocsDesiredTransitionsInBudget_Evals(b *testing.B) {
	for _, c := range []struct{ jobs, own, others int }{{1, 1, 0}, {1, 1, 20000}, {200, 1, 0}, {200, 20, 0}, {200, 1, 100}, {200, 1, 1000}} {
		b.Run(fmt.Sprintf("%d jobs, %d own, %d others", c.jobs, c.own, c.others), func(b *testing.B) {
			s := TestStateStore(b)
			marks, unmark := make(map[string]*structs.DesiredTransition), make(map[string]*structs.DesiredTransition)
			index := uint64(10)
			for j := range c.jobs {
				job := mock.Job()
				job.ID = fmt.Sprintf("web%03d", j)
				job.TaskGroups[0].Count = 200 / c.jobs
				job.TaskGroups[0].Disruption = &structs.DisruptionBudget{MaxUnavailable: "100%"}
				must.NoError(b, s.UpsertJob(structs.MsgTypeTestSetup, index+1, nil, job))
				var allocs []*structs.Allocation
				for i := range job.TaskGroups[0].Count {
					a := mock.Alloc()
					a.Job, a.JobID, a.Name = job, job.ID, structs.AllocName(job.ID, "web", uint(i))
					a.ClientStatus = structs.AllocClientStatusRunning
					a.DeploymentStatus = &structs.AllocDeploymentStatus{Healthy: pointer.Of(true)}
					allocs = append(allocs, a)
					marks[a.ID] = &structs.DesiredTransition{Migrate: pointer.Of(true)}
					unmark[a.ID] = &structs.DesiredTransition{Migrate: pointer.Of(false)}
				}
				must.NoError(b, s.UpsertAllocs(structs.MsgTypeTestSetup, index+2, allocs))
				var evals []*structs.Evaluation
				for i := range c.own + c.others {
					e := mock.Eval()
					e.JobID, e.Status = job.ID, structs.EvalStatusComplete
					if i >= c.own {
						e.JobID = fmt.Sprintf("%s-%d", job.ID, i)
					}
					evals = append(evals, e)
				}
				index += 3
				must.NoError(b, s.UpsertEvals(structs.MsgTypeTestSetup, index, evals))
			}
			for b.Loop() {
				index++
				must.NoError(b, s.UpdateAllocsDesiredTransitionsInBudget(structs.MsgTypeTestSetup, index, marks, nil))
				b.StopTimer()
				index++
				must.NoError(b, s.UpdateAllocsDesiredTransitions(structs.MsgTypeTestSetup, index, unmark, nil))
				b.StartTimer()
			}
		})
	}
}

func BenchmarkUpdateAllocsDesiredTransitions(b *testing.B) {
	for _, c := range []struct{ jobs, count int }{{1, 200}, {200, 10}, {20, 1000}} {
		s := TestStateStore(b)
		marks := make(map[string]*structs.DesiredTransition)
		for j := range c.jobs {
			job := mock.Job()
			job.TaskGroups[0].Count = c.count
			job.TaskGroups[0].Disruption = &structs.DisruptionBudget{MaxUnavailable: "100%"}
			must.NoError(b, s.UpsertJob(structs.MsgTypeTestSetup, uint64(10+2*j), nil, job))
			var allocs []*structs.Allocation
			for i := range c.count {
				a := mock.Alloc()
				a.Job, a.JobID, a.Name = job, job.ID, structs.AllocName(job.ID, "web", uint(i))
				a.ClientStatus = structs.AllocClientStatusRunning
				a.DeploymentStatus = &structs.AllocDeploymentStatus{Healthy: pointer.Of(true)}
				allocs = append(allocs, a)
				if i < 200/c.jobs {
					marks[a.ID] = &structs.DesiredTransition{Migrate: pointer.Of(true)}
				}
			}
			must.NoError(b, s.UpsertAllocs(structs.MsgTypeTestSetup, uint64(11+2*j), allocs))
		}
		must.MapLen(b, 200, marks)
		unmark := make(map[string]*structs.DesiredTransition)
		for id := range marks {
			unmark[id] = &structs.DesiredTransition{Migrate: pointer.Of(false)}
		}
		index := uint64(1000)
		for name, update := range map[string]func(structs.MessageType, uint64, map[string]*structs.DesiredTransition, []*structs.Evaluation) error{
			"plain": s.UpdateAllocsDesiredTransitions, "in budget": s.UpdateAllocsDesiredTransitionsInBudget,
		} {
			b.Run(fmt.Sprintf("%d jobs of %d/%s", c.jobs, c.count, name), func(b *testing.B) {
				for b.Loop() {
					index++
					must.NoError(b, update(structs.MsgTypeTestSetup, index, marks, nil))
					b.StopTimer()
					index++
					must.NoError(b, s.UpdateAllocsDesiredTransitions(structs.MsgTypeTestSetup, index, unmark, nil))
					b.StartTimer()
				}
			})
		}
	}
}
