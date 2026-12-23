// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package norca

import (
	"fmt"
	"math/rand"
	"os"
	"strconv"
	"testing"
	"time"

	"github.com/hashicorp/go-memdb"
	"github.com/hashicorp/go-version"
	"github.com/shoenig/test/must"

	"github.com/bacanoo-io/norca/norca/ci"
	"github.com/bacanoo-io/norca/norca/helper/pointer"
	"github.com/bacanoo-io/norca/norca/norca/mock"
	"github.com/bacanoo-io/norca/norca/norca/state"
	"github.com/bacanoo-io/norca/norca/norca/structs"
)

// summariesEntry is the log entry that the leader makes from the state of this server.
func summariesEntry(t *testing.T, fsm *nomadFSM) []byte {
	queued, err := queuedForSummaries(t.Context(), fsm.logger, fsm.State(), func(*version.Version, bool) bool { return true })
	must.NoError(t, err)
	buf, err := structs.Encode(structs.ReconcileJobSummariesRequestType, structs.JobSummariesReconcileRequest{Queued: queued})
	must.NoError(t, err)
	return buf
}

// randomRegion returns the writes that make a region with a few nodes and jobs of all types,
// whose times run out after 30 to 80 ms. The writes can be done to more than one server.
func randomRegion(r *rand.Rand) (writes []func(*testing.T, *state.StateStore)) {
	index := uint64(1000)
	write := func(f func(s *state.StateStore, index uint64) error) {
		index++
		at := index
		writes = append(writes, func(t *testing.T, s *state.StateStore) { must.NoError(t, f(s, at)) })
	}
	soon := func() time.Duration { return time.Duration(30+r.Intn(50)) * time.Millisecond }
	now := time.Now()

	config := &structs.SchedulerConfiguration{PreemptionConfig: structs.PreemptionConfig{
		SystemSchedulerEnabled: r.Intn(2) == 0, SysBatchSchedulerEnabled: r.Intn(2) == 0,
		BatchSchedulerEnabled: r.Intn(2) == 0, ServiceSchedulerEnabled: r.Intn(2) == 0}}
	write(func(s *state.StateStore, i uint64) error { return s.SchedulerSetConfig(i, config) })
	var nodes []*structs.Node
	for range 2 + r.Intn(5) {
		node := mock.Node()
		node.NodeResources.Cpu.CpuShares = int64(1000 + 500*r.Intn(5))
		node.Meta["zone"] = strconv.Itoa(r.Intn(2))
		_ = node.ComputeClass()
		status := []string{structs.NodeStatusReady, structs.NodeStatusReady, structs.NodeStatusDisconnected, structs.NodeStatusDown}[r.Intn(4)]
		nodes = append(nodes, node)
		write(func(s *state.StateStore, i uint64) error {
			return s.UpsertNode(structs.MsgTypeTestSetup, i, node.Copy())
		})
		write(func(s *state.StateStore, i uint64) error {
			return s.UpdateNodeStatus(structs.MsgTypeTestSetup, i, node.ID, status, now.UnixNano(), nil)
		})
	}
	for n := range 2 + r.Intn(5) {
		job := []func() *structs.Job{mock.Job, mock.BatchJob, mock.SystemJob, mock.SystemBatchJob}[r.Intn(4)]()
		job.ID = fmt.Sprintf("job-%d", n)
		job.Name, job.Constraints, job.Priority = job.ID, nil, 10+20*r.Intn(4)
		tg := job.TaskGroups[0]
		tg.Networks, tg.Constraints, tg.Tasks[0].Services, tg.Services = nil, nil, nil, nil
		tg.Tasks[0].Resources = &structs.Resources{CPU: 200 + 300*r.Intn(4), MemoryMB: 64}
		if r.Intn(3) == 0 {
			tg.Constraints = []*structs.Constraint{{LTarget: "${meta.zone}", RTarget: "1", Operand: "="}}
		}
		each := job.Type == structs.JobTypeSystem || job.Type == structs.JobTypeSysBatch
		if !each {
			tg.Count = 1 + r.Intn(4)
			tg.ReschedulePolicy = &structs.ReschedulePolicy{Unlimited: true, Delay: soon(), DelayFunction: "constant"}
		}
		if r.Intn(3) > 0 {
			tg.MaxClientDisconnect = pointer.Of(soon())
		}
		write(func(s *state.StateStore, i uint64) error {
			return s.UpsertJob(structs.MsgTypeTestSetup, i, nil, job.Copy())
		})
		job.CreateIndex, job.ModifyIndex, job.JobModifyIndex = index, index, index // as it is stored

		var allocs []*structs.Allocation
		for k := range len(nodes) {
			if r.Intn(4) == 0 || !each && k >= tg.Count {
				continue
			}
			alloc := mock.Alloc()
			alloc.Job, alloc.JobID, alloc.NodeID, alloc.TaskGroup = job, job.ID, nodes[k].ID, tg.Name
			alloc.Name = structs.AllocName(job.ID, tg.Name, uint(k))
			if each {
				alloc.Name = structs.AllocName(job.ID, tg.Name, 0)
			}
			alloc.AllocatedResources.Tasks = map[string]*structs.AllocatedTaskResources{tg.Tasks[0].Name: {
				Cpu:    structs.AllocatedCpuResources{CpuShares: int64(tg.Tasks[0].Resources.CPU)},
				Memory: structs.AllocatedMemoryResources{MemoryMB: 64}}}
			alloc.TaskStates = map[string]*structs.TaskState{tg.Tasks[0].Name: {State: structs.TaskStateRunning, StartedAt: now}}
			alloc.ClientStatus = structs.AllocClientStatusRunning
			switch r.Intn(4) {
			case 0:
				alloc.ClientStatus = structs.AllocClientStatusFailed
				alloc.TaskStates[tg.Tasks[0].Name] = &structs.TaskState{State: structs.TaskStateDead, Failed: true, StartedAt: now, FinishedAt: now}
			case 1:
				alloc.ClientStatus = structs.AllocClientStatusUnknown
				alloc.AppendState(structs.AllocStateFieldClientStatus, alloc.ClientStatus)
			}
			allocs = append(allocs, alloc)
		}
		write(func(s *state.StateStore, i uint64) error {
			var copies []*structs.Allocation
			for _, alloc := range allocs {
				copies = append(copies, alloc.Copy())
			}
			return s.UpsertAllocs(structs.MsgTypeTestSetup, i, copies)
		})
		if r.Intn(2) == 0 {
			next := job.Copy()
			next.TaskGroups[0].Tasks[0].User = []string{"", "bob"}[r.Intn(2)]
			next.TaskGroups[0].Tasks[0].KillTimeout++
			write(func(s *state.StateStore, i uint64) error {
				return s.UpsertJob(structs.MsgTypeTestSetup, i, nil, next.Copy())
			})
		}
		if r.Intn(4) == 0 {
			write(func(s *state.StateStore, i uint64) error { return s.DeleteJobSummary(i, job.Namespace, job.ID) })
		}
	}
	return writes
}

// stateTables returns all objects of the tables that a region of randomRegion has.
func stateTables(t *testing.T, s *state.StateStore) map[string][]any {
	tables := make(map[string][]any)
	for name, get := range map[string]func() (memdb.ResultIterator, error){
		"index":       s.Indexes,
		"summaries":   func() (memdb.ResultIterator, error) { return s.JobSummaries(nil) },
		"jobs":        func() (memdb.ResultIterator, error) { return s.Jobs(nil) },
		"evals":       func() (memdb.ResultIterator, error) { return s.Evals(nil, state.SortDefault) },
		"allocs":      func() (memdb.ResultIterator, error) { return s.Allocs(nil, state.SortDefault) },
		"nodes":       func() (memdb.ResultIterator, error) { return s.Nodes(nil) },
		"deployments": func() (memdb.ResultIterator, error) { return s.Deployments(nil, state.SortDefault) },
	} {
		iter, err := get()
		must.NoError(t, err)
		for raw := iter.Next(); raw != nil; raw = iter.Next() {
			tables[name] = append(tables[name], raw)
		}
	}
	return tables
}

// One log entry gives one state: also on a server that applies it later, when a
// max_client_disconnect or the delay of a reschedule has ended, and whose scheduler would
// choose other nodes, ports and victims.
func TestFSM_ReconcileSummaries_RandomRegions(t *testing.T) {
	ci.Parallel(t)
	runs := 200
	if n, err := strconv.Atoi(os.Getenv("NORCA_SCHED_SEEDS")); err == nil {
		runs = n
	}
	differ := 0
	for seed := range int64(runs) {
		writes := randomRegion(rand.New(rand.NewSource(seed)))
		first, second := testFSM(t), testFSM(t)
		for _, write := range writes {
			write(t, first.State())
			write(t, second.State())
		}
		must.Eq(t, summariesOf(t, first), summariesOf(t, second))
		log := makeLog(summariesEntry(t, first))
		log.Index = 5000
		must.Nil(t, first.Apply(log), must.Sprintf("seed %d", seed))
		time.Sleep(80 * time.Millisecond)
		must.Nil(t, second.Apply(log), must.Sprintf("seed %d", seed))
		if a, b := summariesOf(t, first), summariesOf(t, second); a != b {
			differ++
			if differ < 4 {
				t.Errorf("seed %d:\n%s\n%s", seed, a, b)
			}
			continue
		}
		must.Eq(t, stateTables(t, first.State()), stateTables(t, second.State()), must.Sprintf("seed %d", seed))
	}
	if differ > 0 {
		t.Errorf("%d of %d regions differ", differ, runs)
	}
}

func summariesOf(t *testing.T, fsm *nomadFSM) (out string) {
	for _, raw := range stateTables(t, fsm.State())["summaries"] {
		s := raw.(*structs.JobSummary)
		out += fmt.Sprintf("%s %+v at %d; ", s.JobID, s.Summary, s.ModifyIndex)
	}
	return out
}

// Between the count of the leader and the entry an evaluation or a new version can come: the
// job keeps the number that it has then.
func TestFSM_ReconcileSummaries_ChangedInBetween(t *testing.T) {
	ci.Parallel(t)
	for name, tc := range map[string]struct {
		change func(*testing.T, *state.StateStore, *structs.Job)
		want   int
	}{
		"nothing": {func(*testing.T, *state.StateStore, *structs.Job) {}, 10},
		"an evaluation": {func(t *testing.T, s *state.StateStore, job *structs.Job) {
			eval := mock.Eval()
			eval.JobID, eval.Status, eval.QueuedAllocations = job.ID, structs.EvalStatusComplete, map[string]int{"web": 4}
			must.NoError(t, s.UpsertEvals(structs.MsgTypeTestSetup, 1010, []*structs.Evaluation{eval}))
		}, 4},
		"a new version": {func(t *testing.T, s *state.StateStore, job *structs.Job) {
			next := job.Copy()
			next.TaskGroups[0].Count = 1
			must.NoError(t, s.UpsertJob(structs.MsgTypeTestSetup, 1010, nil, next))
		}, 0},
	} {
		t.Run(name, func(t *testing.T) {
			fsm := testFSM(t)
			job := mock.Job()
			must.NoError(t, fsm.State().UpsertJob(structs.MsgTypeTestSetup, 1000, nil, job))
			entry := makeLog(summariesEntry(t, fsm))
			entry.Index = 1020
			tc.change(t, fsm.State(), job)
			must.Nil(t, fsm.Apply(entry))
			summary, err := fsm.State().JobSummaryByID(nil, job.Namespace, job.ID)
			must.NoError(t, err)
			must.Eq(t, tc.want, summary.Summary["web"].Queued)

			// The entry has only what differs
			queued, err := queuedForSummaries(t.Context(), fsm.logger, fsm.State(), func(*version.Version, bool) bool { return true })
			must.NoError(t, err)
			must.Eq(t, name == "nothing", len(queued) == 0)
		})
	}
}

// The count of one job preempts nothing for the count of the next one.
func TestFSM_ReconcileSummaries_Preemption(t *testing.T) {
	ci.Parallel(t)
	fsm := testFSM(t)
	s := fsm.State()
	must.NoError(t, s.SchedulerSetConfig(900, &structs.SchedulerConfiguration{
		PreemptionConfig: structs.PreemptionConfig{ServiceSchedulerEnabled: true}}))
	node := mock.Node()
	node.NodeResources.Cpu.CpuShares = 1100 // 100 are reserved
	must.NoError(t, s.UpsertNode(structs.MsgTypeTestSetup, 901, node))
	index := uint64(1000)
	for id, priority := range map[string]int{"a-high": 90, "b-low": 10} {
		index += 10
		job := mock.Job()
		job.ID, job.Name, job.Priority, job.Constraints = id, id, priority, nil
		tg := job.TaskGroups[0]
		tg.Count, tg.Networks, tg.Constraints, tg.Tasks[0].Services = 1, nil, nil, nil
		tg.Tasks[0].Resources = &structs.Resources{CPU: 800, MemoryMB: 64}
		must.NoError(t, s.UpsertJob(structs.MsgTypeTestSetup, index, nil, job))
		if id == "a-high" {
			continue
		}
		alloc := mock.Alloc()
		alloc.Job, alloc.JobID, alloc.NodeID, alloc.Name = job, id, node.ID, structs.AllocName(id, "web", 0)
		alloc.AllocatedResources = &structs.AllocatedResources{Tasks: map[string]*structs.AllocatedTaskResources{"web": {
			Cpu: structs.AllocatedCpuResources{CpuShares: 800}, Memory: structs.AllocatedMemoryResources{MemoryMB: 64}}}}
		alloc.ClientStatus = structs.AllocClientStatusRunning
		must.NoError(t, s.UpsertAllocs(structs.MsgTypeTestSetup, index+1, []*structs.Allocation{alloc}))
	}
	entry := makeLog(summariesEntry(t, fsm))
	entry.Index = 2000
	must.Nil(t, fsm.Apply(entry))
	for id, want := range map[string]int{"a-high": 1, "b-low": 0} {
		summary, err := s.JobSummaryByID(nil, structs.DefaultNamespace, id)
		must.NoError(t, err)
		must.Eq(t, want, summary.Summary["web"].Queued, must.Sprint(id))
	}
}
