// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package norca

import (
	"fmt"
	"math/rand"
	"slices"
	"testing"
	"time"

	"github.com/bacanoo-io/norca/norca/ci"
	"github.com/bacanoo-io/norca/norca/norca/mock"
	"github.com/bacanoo-io/norca/norca/norca/structs"
	"github.com/shoenig/test/must"
)

func brokerEval(id, namespace, job, kind string, priority int, index uint64) *structs.Evaluation {
	eval := mock.Eval()
	eval.ID, eval.Namespace, eval.JobID, eval.Type = id, namespace, job, kind
	eval.Priority, eval.CreateIndex, eval.ModifyIndex = priority, index, index
	return eval
}

// A worker takes service and batch evaluations. The one with the highest priority of all
// goes first, also when its queue has one of a lower priority.
func TestEvalBroker_PriorityAcrossTypes(t *testing.T) {
	ci.Parallel(t)
	b := testBroker(t, 0)
	b.SetEnabled(true)
	b.Enqueue(brokerEval("high", "default", "a", structs.JobTypeService, 90, 1))
	b.Enqueue(brokerEval("low", "default", "b", structs.JobTypeService, 10, 2))
	b.Enqueue(brokerEval("middle", "default", "c", structs.JobTypeBatch, 50, 3))
	var got []string
	for range 3 {
		eval, _, err := b.Dequeue([]string{structs.JobTypeService, structs.JobTypeBatch}, time.Second)
		must.NoError(t, err)
		got = append(got, eval.ID)
	}
	must.Eq(t, []string{"high", "middle", "low"}, got)
}

// Jobs of two namespaces can have the same ID. The priority counts between them too.
func TestEvalBroker_PriorityAcrossNamespaces(t *testing.T) {
	ci.Parallel(t)
	b := testBroker(t, 0)
	b.SetEnabled(true)
	b.Enqueue(brokerEval("dev", "dev", "web", structs.JobTypeService, 10, 1))
	b.Enqueue(brokerEval("prod", "prod", "web", structs.JobTypeService, 90, 2))
	eval, _, err := b.Dequeue([]string{structs.JobTypeService}, time.Second)
	must.NoError(t, err)
	must.Eq(t, "prod", eval.ID)
}

// Random jobs of three namespaces and types: each time the one with the highest priority of
// all goes, and the oldest in its queue among those with the same priority.
func TestEvalBroker_ReadyOrder(t *testing.T) {
	ci.Parallel(t)
	seed := time.Now().UnixNano()
	t.Logf("seed %d", seed)
	rng := rand.New(rand.NewSource(seed))
	types := []string{structs.JobTypeService, structs.JobTypeBatch, structs.JobTypeSystem}
	for range 200 {
		b := testBroker(t, 0)
		b.SetEnabled(true)
		waiting := map[string]*structs.Evaluation{}
		for i := range 40 {
			eval := brokerEval(fmt.Sprint("e", i), fmt.Sprint("ns", i/14), fmt.Sprint("job", i%14), // one of each job
				types[rng.Intn(3)], 1+rng.Intn(10), uint64(i+1))
			waiting[eval.ID] = eval
			b.Enqueue(eval)
		}
		for len(waiting) > 0 {
			got, _, err := b.Dequeue(types, time.Second)
			must.NoError(t, err)
			for _, eval := range waiting {
				must.LessEq(t, got.Priority, eval.Priority)
				if eval.Priority == got.Priority && eval.Type == got.Type {
					must.GreaterEq(t, got.CreateIndex, eval.CreateIndex)
				}
			}
			delete(waiting, got.ID)
		}
	}
}

// The delay after a nack is of the broker: the evaluation, which is the object of the
// state, does not change, and a later wake-up of a blocked one has no delay.
func TestEvalBroker_NackKeepsEvaluation(t *testing.T) {
	ci.Parallel(t)
	skipSR7(t, "SR7-007")
	b := testBroker(t, 0)
	b.initialNackDelay = 10 * time.Millisecond
	b.SetEnabled(true)
	eval := brokerEval("e", "default", "a", structs.JobTypeService, 50, 1)
	b.Enqueue(eval)
	_, token, err := b.Dequeue([]string{structs.JobTypeService}, time.Second)
	must.NoError(t, err)
	must.NoError(t, b.Nack("e", token))
	_, token, err = b.Dequeue([]string{structs.JobTypeService}, time.Second)
	must.NoError(t, err)
	must.NoError(t, b.Ack("e", token))
	must.Zero(t, eval.Wait)
}

// The numbers are 0 again after an evaluation that reached the delivery limit was
// nacked once more, as when the leader cannot write that it failed.
func TestEvalBroker_StatsOfFailed(t *testing.T) {
	ci.Parallel(t)
	skipSR7(t, "SR7-008")
	b := testBroker(t, 0)
	b.initialNackDelay, b.subsequentNackDelay = 0, 0
	b.SetEnabled(true)
	b.Enqueue(brokerEval("e", "default", "a", structs.JobTypeService, 50, 1))
	for i := range 5 {
		queue := structs.JobTypeService
		if i >= b.deliveryLimit {
			queue = failedQueue
		}
		eval, token, err := b.Dequeue([]string{queue}, time.Second)
		must.NoError(t, err)
		must.NotNil(t, eval)
		if i < 4 {
			must.NoError(t, b.Nack("e", token))
		} else {
			must.NoError(t, b.Ack("e", token))
		}
	}
	for name, stats := range b.Stats().ByScheduler {
		must.Eq(t, SchedulerStats{}, *stats, must.Sprint(name))
	}
}

// Random evaluations of random jobs, acked, nacked and tried again. At each step a job
// has at most one evaluation at a worker, no ready one has a higher priority than the one
// that is taken, and at the end each evaluation was acked, cancelled or has failed.
func TestEvalBroker_Properties(t *testing.T) {
	ci.Parallel(t)
	seed := time.Now().UnixNano()
	t.Logf("seed %d", seed)
	rng := rand.New(rand.NewSource(seed))
	for range 200 {
		b := testBroker(t, time.Minute)
		b.initialNackDelay, b.subsequentNackDelay = 0, 0
		b.SetEnabled(true)
		type held struct {
			eval  *structs.Evaluation
			token string
		}
		var out []held
		open := map[string]bool{}
		ended := map[string]bool{}
		requeued := map[string]bool{}
		jobs := 1 + rng.Intn(8)
		take := func(queue string) bool {
			b.l.RLock()
			best := -1
			for _, eval := range b.ready[queue] {
				best = max(best, eval.Priority)
			}
			b.l.RUnlock()
			if best < 0 {
				return false
			}
			eval, token, err := b.Dequeue([]string{queue}, time.Second)
			must.NoError(t, err)
			must.Eq(t, best, eval.Priority)
			must.False(t, slices.ContainsFunc(out, func(h held) bool { return h.eval.JobID == eval.JobID }),
				must.Sprint("two evaluations of a job"))
			out = append(out, held{eval, token})
			return true
		}
		finish := func(ack bool) {
			i := rng.Intn(len(out))
			h := out[i]
			out = slices.Delete(out, i, i+1)
			if !ack {
				must.NoError(t, b.Nack(h.eval.ID, h.token))
				return
			}
			// A blocked evaluation can be woken before its worker acks it.
			again := !requeued[h.eval.ID] && rng.Intn(4) == 0
			if again {
				requeued[h.eval.ID] = true
				b.EnqueueAll(map[*structs.Evaluation]string{h.eval: h.token})
			}
			must.NoError(t, b.Ack(h.eval.ID, h.token))
			if !again {
				ended[h.eval.ID] = true
			}
		}
		for i := range 60 {
			switch n := rng.Intn(10); {
			case n < 4:
				job := rng.Intn(jobs)
				id := fmt.Sprint("e", i)
				open[id] = true
				b.Enqueue(brokerEval(id, "default", fmt.Sprint("job", job), structs.JobTypeService, 1+rng.Intn(100), uint64(i+1)))
			case n < 7:
				take(structs.JobTypeService)
			case len(out) > 0:
				finish(n < 9)
			}
		}
		for len(out) > 0 || take(structs.JobTypeService) || take(failedQueue) {
			finish(true)
		}
		for _, eval := range b.Cancelable(1000) {
			ended[eval.ID] = true
		}
		must.Eq(t, open, ended)
		stats := b.Stats()
		must.Zero(t, stats.TotalReady+stats.TotalPending+stats.TotalUnacked+stats.TotalWaiting)
	}
}

// Two groups of a job wait, each for its own class of nodes. The demand of a class is that
// of the group which exhausted it: web asks for 100 MHz on class a, db for 200 on b.
func TestBlockedStats_ByClassOfGroup(t *testing.T) {
	ci.Parallel(t)
	skipSR7(t, "SR7-009")
	eval := mock.BlockedEval()
	eval.FailedTGAllocs = map[string]*structs.AllocMetric{
		"web": {NodesAvailable: map[string]int{"dc1": 2}, ClassExhausted: map[string]int{"a": 1},
			ResourcesExhausted: map[string]*structs.Resources{"web": {CPU: 100}}},
		"db": {NodesAvailable: map[string]int{"dc1": 2}, ClassExhausted: map[string]int{"b": 1},
			ResourcesExhausted: map[string]*structs.Resources{"db": {CPU: 200}}},
	}
	stats := NewBlockedStats()
	stats.Block(eval)
	must.Eq(t, 100, stats.BlockedResources.ByClassInDC[classInDC{"dc1", "a"}].CPU)
	must.Eq(t, 200, stats.BlockedResources.ByClassInDC[classInDC{"dc1", "b"}].CPU)
}

// The sums of a job are those of its blocked evaluation, and all are 0 when none is left.
func TestBlockedStats_Properties(t *testing.T) {
	ci.Parallel(t)
	seed := time.Now().UnixNano()
	t.Logf("seed %d", seed)
	rng := rand.New(rand.NewSource(seed))
	blocked, _ := testBlockedEvals(t)
	blocked.SetEnabled(true)
	want := map[structs.NamespacedID]int{}
	for i := range 2000 {
		job := structs.NewNamespacedID(fmt.Sprint("job", rng.Intn(30)), "default")
		if rng.Intn(3) == 0 {
			blocked.Untrack(job.ID, job.Namespace)
			delete(want, job)
		} else {
			eval := brokerEval(fmt.Sprint("e", i), job.Namespace, job.ID, structs.JobTypeService, 50, uint64(i+1))
			eval.Status, eval.EscapedComputedClass = structs.EvalStatusBlocked, rng.Intn(2) == 0
			eval.FailedTGAllocs = map[string]*structs.AllocMetric{}
			want[job] = 0
			for g := range 1 + rng.Intn(3) {
				cpu := rng.Intn(1000)
				want[job] += cpu
				eval.FailedTGAllocs[fmt.Sprint("g", g)] = &structs.AllocMetric{NodesAvailable: map[string]int{"dc1": 1},
					ClassExhausted: map[string]int{fmt.Sprint("c", rng.Intn(3)): 1}, ResourcesExhausted: map[string]*structs.Resources{"t": {CPU: cpu}}}
			}
			blocked.Block(eval)
		}
		stats := blocked.Stats()
		must.Eq(t, len(want), stats.TotalBlocked)
		for job, sum := range stats.BlockedResources.ByJob {
			must.Eq(t, want[job], sum.CPU)
		}
	}
	for i := range 30 {
		blocked.Untrack(fmt.Sprint("job", i), "default")
	}
	stats := blocked.Stats()
	must.Zero(t, stats.TotalBlocked+stats.TotalEscaped)
	for _, sum := range stats.BlockedResources.ByClassInDC {
		must.True(t, sum.IsZero())
	}
}
