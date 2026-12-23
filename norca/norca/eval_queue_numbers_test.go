// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package norca

import (
	"fmt"
	"math/rand"
	"testing"
	"time"

	"github.com/bacanoo-io/norca/norca/ci"
	"github.com/bacanoo-io/norca/norca/norca/structs"
	"github.com/shoenig/test/must"
)

// A backlog of 5000 evaluations of all types leaves the broker by priority, for a worker
// that takes all types. It logs how many went before one with a higher priority, and what
// the last one of the highest priority had to wait for.
func TestEvalBroker_Backlog(t *testing.T) {
	ci.Parallel(t)
	const evals = 5000
	types := []string{structs.JobTypeService, structs.JobTypeBatch, structs.JobTypeSystem}
	priorities := []int{20, 50, 80}
	for seed := range int64(5) {
		rng := rand.New(rand.NewSource(seed))
		b := testBroker(t, 0)
		b.SetEnabled(true)
		left := map[int]int{}
		for i := range evals {
			// Each job ID is in three namespaces
			priority := priorities[[]int{0, 1, 1, 1, 2}[rng.Intn(5)]]
			left[priority]++
			b.Enqueue(brokerEval(fmt.Sprint("e", i), fmt.Sprint("ns", i%3), fmt.Sprint("job", i/3),
				types[[]int{0, 0, 0, 1, 1, 2}[rng.Intn(6)]], priority, uint64(i+1)))
		}
		high, early, last := left[80], 0, 0
		for i := range evals {
			eval, _, err := b.Dequeue(types, time.Second)
			must.NoError(t, err)
			left[eval.Priority]--
			if left[80] > 0 && eval.Priority < 80 || left[50] > 0 && eval.Priority < 50 {
				early++
			}
			if eval.Priority == 80 {
				last = i + 1
			}
		}
		t.Logf("seed %d: %d of %d went before one with a higher priority; the last of %d with priority 80 went as number %d", seed, early, evals, high, last)
		must.Zero(t, early)
		must.Eq(t, high, last)
	}
}

// A stream of evaluations of a high priority that keeps the workers busy: those of a low
// priority wait, also those of another type. This is the order without aging.
func TestEvalBroker_Stream(t *testing.T) {
	ci.Parallel(t)
	b := testBroker(t, 0)
	b.SetEnabled(true)
	index := uint64(0)
	add := func(kind string, priority int) {
		index++
		b.Enqueue(brokerEval(fmt.Sprint("e", index), "default", fmt.Sprint("job", index), kind, priority, index))
	}
	for range 100 {
		add(structs.JobTypeService, 20)
		add(structs.JobTypeBatch, 50)
	}
	went := map[int]int{}
	for range 1000 {
		add(structs.JobTypeService, 80)
		eval, _, err := b.Dequeue([]string{structs.JobTypeService, structs.JobTypeBatch}, time.Second)
		must.NoError(t, err)
		went[eval.Priority]++
	}
	t.Logf("1000 of priority 80 came one by one; of 1000 that went, %d had 80, %d 50 (batch), %d 20 (service)", went[80], went[50], went[20])
	must.Eq(t, 1000, went[80])
}

// 24 schedulers try 5000 evaluations that wait for room, while quotas that are not theirs
// change. It logs how many tries it takes until all are tracked.
func TestBlockedEvals_TriesWithOtherQuotas(t *testing.T) {
	ci.Parallel(t)
	const evals, schedulers, limit = 5000, 24, 50000
	for _, every := range []int{1000, 100, 50, 20} {
		blocked, broker := testBlockedEvals(t)
		index := uint64(1000)
		for i := range evals {
			eval := brokerEval(fmt.Sprint("e", i), "default", fmt.Sprint("job", i), structs.JobTypeService, 50, uint64(i+1))
			eval.Status, eval.ClassEligibility = structs.EvalStatusBlocked, map[string]bool{"v1:1": true}
			eval.FailedTGAllocs = map[string]*structs.AllocMetric{"web": {NodesExhausted: 1}}
			broker.Enqueue(eval)
		}
		type try struct {
			eval  *structs.Evaluation
			token string
		}
		var running []try
		tries := 0
		for tries < limit && (broker.Stats().TotalReady > 0 || len(running) > 0) {
			for len(running) < schedulers && broker.Stats().TotalReady > 0 {
				eval, token, err := broker.Dequeue([]string{structs.JobTypeService}, time.Second)
				must.NoError(t, err)
				eval = eval.Copy()
				eval.SnapshotIndex = index
				running = append(running, try{eval, token})
			}
			done := running[0]
			running = running[1:]
			tries++
			if tries%every == 0 {
				index++
				blocked.UnblockQuota("other", index)
			}
			blocked.Reblock(done.eval, done.token)
			must.NoError(t, broker.Ack(done.eval.ID, done.token))
		}
		t.Logf("another quota changes every %d tries: %d tries for %d evaluations, %d are tracked", every, tries, evals, blocked.Stats().TotalBlocked)
		must.Eq(t, evals, tries)
	}
}
