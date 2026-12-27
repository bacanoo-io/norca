// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package state

import (
	"context"
	"encoding/json"
	"fmt"
	"runtime"
	"slices"
	"testing"
	"time"

	"github.com/shoenig/test/must"

	"github.com/bacanoo-io/norca/norca/ci"
	"github.com/bacanoo-io/norca/norca/helper/uuid"
	"github.com/bacanoo-io/norca/norca/norca/mock"
	"github.com/bacanoo-io/norca/norca/norca/stream"
	"github.com/bacanoo-io/norca/norca/norca/structs"
)

// Who keeps a copy of the evaluations, allocations and deployments from the event stream
// has to learn that one is gone, with what tells it apart from others.
func TestEvents_Deletion(t *testing.T) {
	ci.Parallel(t)

	s := TestStateStoreCfg(t, TestStateStorePublisher(t))
	t.Cleanup(s.StopEventBroker)
	testNamespaces(t, s, "prod")

	alloc := mock.Alloc()
	alloc.Namespace, alloc.Job.Namespace = "prod", "prod"
	alloc.ClientStatus = structs.AllocClientStatusRunning
	alloc.TaskStates = map[string]*structs.TaskState{"web": {State: structs.TaskStateDead}}
	d := mock.Deployment()
	d.Namespace, d.JobID = "prod", alloc.JobID
	alloc.DeploymentID = d.ID
	eval := mock.Eval()
	eval.Namespace, eval.JobID, eval.DeploymentID, eval.Status = "prod", alloc.JobID, d.ID, structs.EvalStatusComplete
	eval.FailedTGAllocs = map[string]*structs.AllocMetric{"web": {}}
	must.NoError(t, s.UpsertJob(structs.JobRegisterRequestType, 10, nil, alloc.Job))
	must.NoError(t, s.UpsertDeployment(11, d))
	must.NoError(t, s.UpsertEvals(structs.EvalUpdateRequestType, 12, []*structs.Evaluation{eval}))
	must.NoError(t, s.UpsertAllocs(structs.MsgTypeTestSetup, 13, []*structs.Allocation{alloc}))

	must.NoError(t, s.DeleteEval(20, []string{eval.ID, uuid.Generate()}, []string{alloc.ID, uuid.Generate()}, false))
	must.NoError(t, s.DeleteDeployment(21, []string{d.ID}))

	byTopic := map[structs.Topic]structs.Event{}
	for _, e := range eventsFrom(t, s, "prod", 20, 4) {
		must.MapNotContainsKey(t, byTopic, e.Topic)
		byTopic[e.Topic] = e
	}
	e := byTopic[structs.TopicEvaluation]
	must.Eq(t, structs.TypeEvalDeleted, e.Type)
	must.Eq(t, eval.ID, e.Key)
	must.Eq(t, []string{eval.JobID, d.ID}, e.FilterKeys)
	must.Eq(t, uint64(20), e.Index)
	must.Eq(t, structs.DeletedEvaluation{
		ID: eval.ID, Namespace: "prod", JobID: eval.JobID, DeploymentID: d.ID,
		TriggeredBy: eval.TriggeredBy, Status: structs.EvalStatusComplete, CreateIndex: 12, ModifyIndex: 12,
	}, e.Payload.(*structs.EvaluationDeletedEvent).Evaluation)

	e = byTopic[structs.TopicAllocation]
	must.Eq(t, structs.TypeAllocationDeleted, e.Type)
	must.Eq(t, alloc.ID, e.Key)
	must.Eq(t, []string{alloc.JobID, d.ID}, e.FilterKeys)
	must.Eq(t, structs.DeletedAllocation{
		ID: alloc.ID, Namespace: "prod", Name: alloc.Name, JobID: alloc.JobID, TaskGroup: alloc.TaskGroup,
		EvalID: alloc.EvalID, DeploymentID: d.ID, NodeID: alloc.NodeID,
		DesiredStatus: structs.AllocDesiredStatusRun, ClientStatus: structs.AllocClientStatusRunning,
		CreateIndex: 13, ModifyIndex: 13,
	}, e.Payload.(*structs.AllocationDeletedEvent).Allocation)

	e = byTopic[structs.TopicDeployment]
	must.Eq(t, structs.TypeDeploymentDeleted, e.Type)
	must.Eq(t, d.ID, e.Key)
	must.Eq(t, []string{d.JobID}, e.FilterKeys)
	must.Eq(t, d.ID, e.Payload.(*structs.DeploymentEvent).Deployment.ID)

	// The job has a new status since its evaluation is gone. That is no deletion.
	e = byTopic[structs.TopicJob]
	must.Eq(t, structs.TypeEvalUpdated, e.Type)
	must.Eq(t, structs.JobStatusDead, e.Payload.(*structs.JobEvent).Job.Status)
}

// A token sees the deletions in its namespaces.
func TestEvents_Deletion_ACL(t *testing.T) {
	ci.Parallel(t)

	s := TestStateStoreCfg(t, TestStateStorePublisher(t))
	t.Cleanup(s.StopEventBroker)
	testNamespaces(t, s, "prod")
	mine, other := mock.Eval(), mock.Eval()
	mine.Namespace = "prod"
	must.NoError(t, s.UpsertEvals(structs.EvalUpdateRequestType, 10, []*structs.Evaluation{mine, other}))
	token := mock.CreatePolicyAndToken(t, s, 11, "prod", `namespace "prod" { policy = "read" }`)

	broker, err := s.EventBroker()
	must.NoError(t, err)
	sub, _, err := broker.SubscribeWithACLCheck(&stream.SubscribeRequest{
		Topics:    map[structs.Topic][]string{structs.TopicEvaluation: {"*"}},
		Namespace: "*", Token: token.SecretID, Index: 20, StartExactlyAtIndex: true,
	})
	must.NoError(t, err)
	t.Cleanup(sub.Unsubscribe)
	must.NoError(t, s.DeleteEval(20, []string{mine.ID, other.ID}, nil, false))
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	events, err := sub.Next(ctx)
	must.NoError(t, err)
	must.Len(t, 1, events.Events)
	must.Eq(t, mine.ID, events.Events[0].Key)
}

// The garbage collection deletes up to structs.MaxUUIDsPerWriteRequest objects with one
// entry of the log: json-MB is the size of the line that a subscriber reads, and heap-MB
// what the event buffer keeps for each entry.
func BenchmarkStateStore_DeleteEval_Events(b *testing.B) {
	for _, publish := range []bool{false, true} {
		b.Run(fmt.Sprintf("events=%v", publish), func(b *testing.B) {
			config := TestStateStorePublisher(b)
			config.EnablePublisher = publish
			s := TestStateStoreCfg(b, config)
			b.Cleanup(s.StopEventBroker)
			index := uint64(1000)
			taskEvents := make([]*structs.TaskEvent, 10)
			before, entries := heapMB(), 0
			for b.Loop() {
				entries++
				b.StopTimer()
				var evals []*structs.Evaluation
				var allocs []*structs.Allocation
				var evalIDs, allocIDs []string
				for range structs.MaxUUIDsPerWriteRequest / 2 {
					eval, alloc := mock.Eval(), mock.Alloc()
					for i := range taskEvents {
						taskEvents[i] = structs.NewTaskEvent(structs.TaskStarted).SetMessage("Task started by client")
					}
					alloc.TaskStates = map[string]*structs.TaskState{"web": {State: structs.TaskStateDead, Events: slices.Clone(taskEvents)}}
					evals, allocs = append(evals, eval), append(allocs, alloc)
					evalIDs, allocIDs = append(evalIDs, eval.ID), append(allocIDs, alloc.ID)
				}
				must.NoError(b, s.UpsertEvals(structs.MsgTypeTestSetup, index+1, evals))
				must.NoError(b, s.UpsertAllocs(structs.MsgTypeTestSetup, index+2, allocs))
				index += 3
				b.StartTimer()
				must.NoError(b, s.DeleteEval(index, evalIDs, allocIDs, false))
				b.StopTimer()
				if publish {
					buf, err := json.Marshal(eventsOfDeletion(b, s, index))
					must.NoError(b, err)
					b.ReportMetric(float64(len(buf))/1e6, "json-MB")
				}
				b.StartTimer()
			}
			b.StopTimer()
			b.ReportMetric((heapMB()-before)/float64(entries), "heap-MB")
			runtime.KeepAlive(s)
		})
	}
}

// heapMB returns the size of what is in use.
func heapMB() float64 {
	runtime.GC()
	var stats runtime.MemStats
	runtime.ReadMemStats(&stats)
	return float64(stats.HeapAlloc) / 1e6
}

// eventsOfDeletion returns the events of the index.
func eventsOfDeletion(b *testing.B, s *StateStore, index uint64) structs.Events {
	broker, err := s.EventBroker()
	must.NoError(b, err)
	sub, err := broker.Subscribe(&stream.SubscribeRequest{
		Topics:    map[structs.Topic][]string{structs.TopicAll: {"*"}},
		Namespace: "*", Index: index, StartExactlyAtIndex: true,
	})
	must.NoError(b, err)
	defer sub.Unsubscribe()
	events, err := sub.Next(b.Context())
	must.NoError(b, err)
	return events
}
