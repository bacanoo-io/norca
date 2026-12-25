// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package norca

import (
	"maps"
	"sync"

	memdb "github.com/hashicorp/go-memdb"
	lru "github.com/hashicorp/golang-lru/v2"

	"github.com/bacanoo-io/norca/norca/norca/state"
	"github.com/bacanoo-io/norca/norca/norca/structs"
)

// batchWorkJobs is how many jobs batchWorkCounter remembers. One that is asked for again after
// it was forgotten is counted from the start.
const batchWorkJobs = 256

// batchWorkCounter tells how much of the work of the batch jobs is done. The numbers follow
// from the allocations, so they are not stored in the state: there each garbage collection,
// restore and change of the rule would have to keep them right. They are counted when somebody
// asks. All who watch a job share what was counted, and a change counts only the work that it
// touches.
type batchWorkCounter struct {
	lock sync.Mutex
	jobs *lru.Cache[structs.NamespacedID, *countedWork]
}

// countedWork is the work of one job as it was counted last.
type countedWork struct {
	lock sync.Mutex

	job    *structs.Job
	allocs []*structs.Allocation // by ID
	// changed is closed when an allocation of the job changes
	changed memdb.WatchSet

	work map[string]structs.TaskGroupWork
	// index is that of the last change that moved a number, or a later one
	index uint64
}

func newBatchWorkCounter() *batchWorkCounter {
	jobs, _ := lru.New[structs.NamespacedID, *countedWork](batchWorkJobs) // fails for a size below 1 only
	return &batchWorkCounter{jobs: jobs}
}

// count returns how much of the work of a batch job is done, and the index at which that
// changed last. It returns nil for any other job. The caller does not change the result.
func (c *batchWorkCounter) count(ws memdb.WatchSet, state *state.StateStore, namespace, jobID string) (map[string]structs.TaskGroupWork, uint64, error) {
	job, err := state.JobByID(ws, namespace, jobID)
	if err != nil {
		return nil, 0, err
	}
	id := structs.NamespacedID{Namespace: namespace, ID: jobID}
	if job == nil || job.Type != structs.JobTypeBatch {
		c.jobs.Remove(id)
		return nil, 0, nil
	}
	c.lock.Lock()
	counted, ok := c.jobs.Get(id)
	if !ok {
		if err := c.forgetPurged(state); err != nil {
			c.lock.Unlock()
			return nil, 0, err
		}
		counted = &countedWork{}
		c.jobs.Add(id, counted)
	}
	c.lock.Unlock()

	counted.lock.Lock()
	defer counted.lock.Unlock()
	if err := counted.update(state, job); err != nil {
		return nil, 0, err
	}
	if ws != nil {
		maps.Copy(ws, counted.changed)
	}
	return counted.work, counted.index, nil
}

// forgetPurged drops the jobs that the state does not have any more: what was counted keeps the
// allocations of the job in memory.
func (c *batchWorkCounter) forgetPurged(state *state.StateStore) error {
	for _, id := range c.jobs.Keys() {
		job, err := state.JobByID(nil, id.Namespace, id.ID)
		if err != nil {
			return err
		}
		if job == nil {
			c.jobs.Remove(id)
		}
	}
	return nil
}

// update brings the numbers to those of the state, of which job is the stored job.
func (c *countedWork) update(state *state.StateStore, job *structs.Job) error {
	// A restore of the state makes other objects, so the same job is of the same state
	if c.job == job && !isClosed(c.changed) {
		return nil
	}
	changed := memdb.NewWatchSet()
	allocs, err := state.AllocsByJob(changed, job.Namespace, job.ID, true)
	if err != nil {
		return err
	}

	var work map[string]structs.TaskGroupWork
	if c.job == job {
		work = maps.Clone(c.work)
		names := changedNames(c.allocs, allocs)
		addWork(work, structs.BatchWork(job, named(c.allocs, names)), -1)
		addWork(work, structs.BatchWork(job, named(allocs, names)), 1)
	} else {
		work = structs.BatchWork(job, allocs)
	}

	switch {
	case c.job == nil:
		c.index = job.ModifyIndex
		for _, alloc := range allocs {
			c.index = max(c.index, alloc.ModifyIndex)
		}
	case !maps.Equal(c.work, work):
		if c.index, err = state.LatestIndex(); err != nil {
			c.job = nil
			return err
		}
	}
	c.job, c.allocs, c.changed, c.work = job, allocs, changed, work
	return nil
}

func isClosed(ws memdb.WatchSet) bool {
	for ch := range ws {
		select {
		case <-ch:
			return true
		default:
		}
	}
	return false
}

// changedNames returns the names of the allocations that are not the same in both. Both are
// ordered by ID.
func changedNames(before, after []*structs.Allocation) map[string]struct{} {
	names := make(map[string]struct{})
	for len(before) > 0 || len(after) > 0 {
		switch {
		case len(after) == 0 || len(before) > 0 && before[0].ID < after[0].ID:
			names[before[0].Name] = struct{}{}
			before = before[1:]
		case len(before) == 0 || after[0].ID < before[0].ID:
			names[after[0].Name] = struct{}{}
			after = after[1:]
		default:
			if before[0] != after[0] {
				names[before[0].Name], names[after[0].Name] = struct{}{}, struct{}{}
			}
			before, after = before[1:], after[1:]
		}
	}
	return names
}

// named returns the allocations that have one of the names.
func named(allocs []*structs.Allocation, names map[string]struct{}) []*structs.Allocation {
	var out []*structs.Allocation
	for _, alloc := range allocs {
		if _, ok := names[alloc.Name]; ok {
			out = append(out, alloc)
		}
	}
	return out
}

// addWork adds the done and the held work of some names to that of the job, or takes
// it away.
func addWork(work, some map[string]structs.TaskGroupWork, sign int) {
	for group, w := range some {
		sum := work[group]
		sum.Done += sign * w.Done
		sum.Interrupted += sign * w.Interrupted
		sum.Failed += sign * w.Failed
		work[group] = sum
	}
}
