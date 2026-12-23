// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package norca

import (
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/bacanoo-io/norca/norca/helper/testlog"
	"github.com/bacanoo-io/norca/norca/helper/uuid"
	"github.com/bacanoo-io/norca/norca/norca/mock"
	"github.com/bacanoo-io/norca/norca/norca/state"
	"github.com/bacanoo-io/norca/norca/norca/structs"
)

// BenchmarkBlockedEvals_NobodyWaits is the time the state machine of the leader
// spends with a released claim of a volume, and with a plan that places something in
// a namespace, that no blocked evaluation waits for. A plugin that is missing gives
// a reason for each node.
func BenchmarkBlockedEvals_NobodyWaits(b *testing.B) {
	for _, size := range [][2]int{{1000, 3}, {10000, 3}, {100, 9000}, {1000, 9000}} {
		evals, count := size[0], size[1]
		reasons := make([]string, count)
		for i := range reasons {
			reasons[i] = fmt.Sprintf("CSI plugin csi is missing from client %08d-1111-2222-3333-444444444444", i)
		}
		blocked, _ := testBlockedEvals(b)
		for range evals {
			eval := mock.BlockedEval()
			eval.ClassEligibility = map[string]bool{"v1:1": true}
			filtered := make(map[string]int, count)
			for _, reason := range reasons {
				filtered[reason] = 1
			}
			eval.FailedTGAllocs = map[string]*structs.AllocMetric{"web": {ConstraintFiltered: filtered}}
			blocked.Block(eval)
		}
		name := fmt.Sprintf("%dx%d", evals, count)
		b.Run("claim/"+name, func(b *testing.B) {
			for i := range b.N {
				blocked.UnblockWaiting([]blockedWait{volumeWait("default", "data")}, uint64(i))
			}
		})
		b.Run("plan/"+name, func(b *testing.B) {
			for i := range b.N {
				blocked.UnblockAllocAffinity(map[string]struct{}{"other": {}}, uint64(i))
			}
		})
	}
}

// BenchmarkBlockedEvals_All is the time for all evaluations of so many jobs to be
// blocked, as on a new leader, and for one change to unblock them all.
func BenchmarkBlockedEvals_All(b *testing.B) {
	for _, count := range []int{1000, 10000} {
		evals := make([]*structs.Evaluation, count)
		for i := range evals {
			eval := mock.BlockedEval()
			eval.JobID = fmt.Sprintf("job-%d", i)
			eval.ClassEligibility = map[string]bool{"v1:1": true}
			eval.FailedTGAllocs = map[string]*structs.AllocMetric{"web": {
				NodesAvailable:     map[string]int{"dc1": 100, "dc2": 100},
				ClassExhausted:     map[string]int{"large": 100},
				DimensionExhausted: map[string]int{"memory": 100},
				ResourcesExhausted: map[string]*structs.Resources{"web": {CPU: 500, MemoryMB: 256}},
				NodesExhausted:     100,
			}}
			evals[i] = eval
		}
		blocked, _ := testBlockedEvals(b)
		blockAll := func() {
			for _, eval := range evals {
				blocked.Block(eval)
			}
		}
		b.Run(fmt.Sprintf("block/%d", count), func(b *testing.B) {
			for b.Loop() {
				blockAll()
				b.StopTimer()
				blocked.Flush()
				b.StartTimer()
			}
		})
		b.Run(fmt.Sprintf("unblock/%d", count), func(b *testing.B) {
			for b.Loop() {
				b.StopTimer()
				blocked.Flush()
				blockAll()
				b.StartTimer()
				// No evaluation is behind the index 0 of this change.
				blocked.UnblockWaiting([]blockedWait{preemptionWait(evals[0].Type)}, 0)
				b.StopTimer()
				if n := blocked.Stats().TotalBlocked; n != 0 {
					b.Fatalf("%d evaluations still wait", n)
				}
				b.StartTimer()
			}
		})
	}
}

// BenchmarkBlockedEvals_SeparateOthers is the time the state machine of the leader spends
// with a report that 1000 allocations of as many jobs ended, while 10000 evaluations wait
// for the end of others by a separate rule.
func BenchmarkBlockedEvals_SeparateOthers(b *testing.B) {
	for name, rule := range map[string]func(int) string{
		"one selector":     func(int) string { return "app=db" },
		"own selectors":    func(i int) string { return fmt.Sprintf("app=db-%d", i) },
		"one, common pair": func(int) string { return "env=prod,role=db" },
		"own, common pair": func(i int) string { return fmt.Sprintf("env=prod,role=db-%d", i) },
		"100, common pair": func(i int) string { return fmt.Sprintf("env=prod,role=db-%d", i%100) },
	} {
		blocked, _ := testBlockedEvals(b)
		for i := range 10000 {
			eval := mock.BlockedEval()
			eval.JobID, eval.SnapshotIndex = fmt.Sprintf("job-%d", i), 100
			eval.FailedTGAllocs = map[string]*structs.AllocMetric{"web": {ConstraintFiltered: map[string]int{
				"separate {" + rule(i) + "} by ${meta.rack}": 1}}}
			blocked.Block(eval)
		}
		ended := make([]*structs.Allocation, 1000)
		for i := range ended {
			ended[i] = mock.Alloc()
			ended[i].JobID = ended[i].Job.ID
			ended[i].Job.Meta = map[string]string{"app": fmt.Sprintf("batch-%d", i), "env": "prod", "team": "a"}
		}
		b.Run(name, func(b *testing.B) {
			for b.Loop() {
				blocked.UnblockSeparated(ended, 90)
			}
		})
		if n := blocked.Stats().TotalBlocked; n != 10000 {
			b.Fatalf("%d evaluations wait", n)
		}
	}
}

// BenchmarkBlockedEvals_Restore is the time a new leader needs for 5000 blocked evaluations
// in a region of 10000 nodes with 200000 allocations, half of them ended. The nodes are in
// 5 node pools of 4 classes each. It reports how many evaluations are tried again.
func BenchmarkBlockedEvals_Restore(b *testing.B) {
	const pools, classes, nodes, jobs, allocs, snapshot = 5, 4, 10000, 5000, 200000, 1000
	for name, size := range map[string]struct {
		changed, ended int  // nodes with a change and with an allocation that ended since
		unique         bool // each node has a class of its own
		lowered        bool // each job got a lower priority in place before
	}{
		"nothing changed":            {},
		"one node changed":           {changed: 1},
		"one allocation ended":       {ended: 1},
		"all changed":                {changed: nodes, ended: nodes},
		"nothing changed, unique":    {unique: true},
		"one node changed, unique":   {changed: 1, unique: true},
		"all nodes changed, unique":  {changed: nodes, unique: true},
		"all of a node pool changed": {changed: nodes / pools},
		"lower priorities":           {lowered: true},
	} {
		b.Run(name, func(b *testing.B) {
			store := state.TestStateStore(b)
			ids := make([]string, nodes)
			for i := range ids {
				node := mock.Node()
				// The nodes of a pool follow each other
				pool := i / (nodes / pools)
				node.NodePool = fmt.Sprintf("pool-%d", pool)
				node.ComputedClass = fmt.Sprintf("v1:%d-%d", pool, i%classes)
				if size.unique {
					node.ComputedClass = fmt.Sprintf("v1:%d", i)
				}
				index := uint64(snapshot - 1)
				if i < size.changed {
					index = snapshot + 1
				}
				if err := store.UpsertNode(structs.MsgTypeTestSetup, index, node, state.NodeUpsertWithNodePool); err != nil {
					b.Fatal(err)
				}
				ids[i] = node.ID
			}
			elig := make([]map[string]bool, pools)
			for i := range nodes {
				node, _ := store.NodeByID(nil, ids[i])
				pool := i / (nodes / pools)
				if elig[pool] == nil {
					elig[pool] = make(map[string]bool)
				}
				elig[pool][node.ComputedClass] = true
			}

			config := &structs.SchedulerConfiguration{PreemptionConfig: structs.PreemptionConfig{ServiceSchedulerEnabled: size.lowered}}
			if err := store.SchedulerSetConfig(snapshot-1, config); err != nil {
				b.Fatal(err)
			}

			restore, err := store.Restore()
			if err != nil {
				b.Fatal(err)
			}
			for i := range jobs {
				job := &structs.Job{ID: fmt.Sprintf("job-%d", i), Namespace: structs.DefaultNamespace, Type: structs.JobTypeService,
					NodePool: fmt.Sprintf("pool-%d", i%pools), Datacenters: []string{"dc*"}, TaskGroups: []*structs.TaskGroup{{Name: "web"}}}
				eval := mock.BlockedEval()
				eval.JobID, eval.SnapshotIndex, eval.ClassEligibility = job.ID, snapshot, elig[i%pools]
				eval.FailedTGAllocs = map[string]*structs.AllocMetric{"web": {NodesExhausted: nodes / pools}}
				if size.lowered {
					before := job.Copy()
					before.Priority = 30
					if err := restore.JobVersionRestore(before); err != nil {
						b.Fatal(err)
					}
					job.Version, job.Priority, job.JobModifyIndex = 1, 20, snapshot-1
				}
				err := errors.Join(restore.JobRestore(job), restore.JobVersionRestore(job), restore.EvalRestore(eval))
				for k := i * allocs / jobs; k < (i+1)*allocs/jobs; k++ {
					alloc := &structs.Allocation{ID: uuid.Generate(), EvalID: uuid.Generate(), NodeID: ids[k%nodes], Namespace: job.Namespace,
						JobID: job.ID, Job: job, TaskGroup: "web", ClientStatus: structs.AllocClientStatusRunning, ModifyIndex: snapshot - 1}
					if k < allocs/2 {
						alloc.ClientStatus = structs.AllocClientStatusComplete
					}
					if k < size.ended {
						alloc.ModifyIndex = snapshot + 1
					}
					err = errors.Join(err, restore.AllocRestore(alloc))
				}
				if err != nil {
					b.Fatal(err)
				}
			}
			if err := restore.Commit(); err != nil {
				b.Fatal(err)
			}

			blocked, broker := testBlockedEvals(b)
			var retried int
			for b.Loop() {
				missed := newMissedWaits(store, blocked)
				if err := missed.noteUnblocks(); err != nil {
					b.Fatal(err)
				}
				iter, err := store.Evals(nil, false)
				if err != nil {
					b.Fatal(err)
				}
				for raw := iter.Next(); raw != nil; raw = iter.Next() {
					eval := raw.(*structs.Evaluation)
					if err := missed.note(eval); err != nil {
						b.Fatal(err)
					}
					blocked.Restore(eval, missed.concerns(eval))
				}
				b.StopTimer()
				retried = broker.Stats().TotalReady
				if retried+blocked.Stats().TotalBlocked != jobs {
					b.Fatalf("%d tried again and %d wait", retried, blocked.Stats().TotalBlocked)
				}
				blocked.Flush()
				broker.SetEnabled(false)
				broker.SetEnabled(true)
				b.StartTimer()
			}
			b.ReportMetric(float64(retried), "retried")
		})
	}
}

// BenchmarkFSM_RestoreReconcile_Ended is the time the state machine spends with the
// reconcile of a restore that ends allocations, while 5000 evaluations wait for other
// classes of nodes, and until the last wake-up is worked off.
func BenchmarkFSM_RestoreReconcile_Ended(b *testing.B) {
	const nodes, waiting = 1000, 5000
	for _, ended := range []int{1000, 5000, 20000} {
		b.Run(fmt.Sprint(ended), func(b *testing.B) {
			var worked time.Duration
			for b.Loop() {
				b.StopTimer()
				blocked, broker := testBlockedEvals(b)
				logger := testlog.HCLogger(b)
				fsm, err := NewFSM(&FSMConfig{EvalBroker: broker, Blocked: blocked, Logger: logger, Region: "global",
					Periodic: NewPeriodicDispatch(logger, NewMockJobEvalDispatcher()), JobTrackedVersions: structs.JobDefaultTrackedVersions})
				if err != nil {
					b.Fatal(err)
				}
				restore, err := fsm.State().Restore()
				if err != nil {
					b.Fatal(err)
				}
				job := mock.Job()
				err = errors.Join(restore.JobRestore(job), restore.JobSummaryRestore(&structs.JobSummary{JobID: job.ID, Namespace: job.Namespace,
					Summary: map[string]structs.TaskGroupSummary{"web": {Running: ended}}}), restore.NamespaceRestore(&structs.Namespace{Name: job.Namespace, Quota: "q"}))
				ids := make([]string, nodes)
				for i := range ids {
					node := mock.Node()
					node.ComputedClass = fmt.Sprintf("v1:%d", i%4)
					ids[i] = node.ID
					err = errors.Join(err, restore.NodeRestore(node))
				}
				req := &structs.RestoreReconcileRequest{RestoreID: "r", Now: 1}
				for i := range ended {
					alloc := &structs.Allocation{ID: uuid.Generate(), EvalID: uuid.Generate(), NodeID: ids[i%nodes], Namespace: job.Namespace,
						JobID: job.ID, Job: job, TaskGroup: "web", DesiredStatus: structs.AllocDesiredStatusRun, ClientStatus: structs.AllocClientStatusRunning}
					req.Lost = append(req.Lost, alloc.ID)
					err = errors.Join(err, restore.AllocRestore(alloc))
				}
				if err := errors.Join(err, restore.Commit()); err != nil {
					b.Fatal(err)
				}
				for i := range waiting {
					eval := mock.BlockedEval()
					eval.JobID, eval.EscapedComputedClass = fmt.Sprint(i), false
					eval.ClassEligibility = map[string]bool{"v1:0": false, "v1:1": false, "v1:2": false, "v1:3": false}
					eval.FailedTGAllocs = map[string]*structs.AllocMetric{"web": {NodesExhausted: 1}}
					blocked.Block(eval)
				}
				buf, err := structs.Encode(structs.RestoreReconcileRequestType, req)
				if err != nil {
					b.Fatal(err)
				}
				log := makeLog(buf)
				log.Index = 2000
				b.StartTimer()
				start := time.Now()
				if err, ok := fsm.Apply(log).(error); ok {
					b.Fatal(err)
				}
				b.StopTimer()
				for len(blocked.capacityChangeCh) > 0 {
					time.Sleep(time.Millisecond)
				}
				worked += time.Since(start)
				if n := blocked.Stats().TotalBlocked; n != waiting {
					b.Fatalf("%d of %d wait", n, waiting)
				}
				blocked.SetEnabled(false)
				broker.SetEnabled(false)
				b.StartTimer()
			}
			b.ReportMetric(float64(worked.Milliseconds())/float64(b.N), "ms-until-worked-off")
		})
	}
}
