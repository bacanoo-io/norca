// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package structs

// JobSummariesReconcileRequest is the log entry that makes the summaries of all jobs again.
type JobSummariesReconcileRequest struct {
	// Queued has the jobs whose number of queued allocations is not the one in their
	// summary. The others keep theirs.
	Queued []*JobQueuedAllocations
}

// JobQueuedAllocations is how many allocations of a job wait for a place, as the leader found
// it with the scheduler.
type JobQueuedAllocations struct {
	Namespace string
	JobID     string
	Queued    map[string]int // by task group

	// The indexes of the job and of its summary at that time, 0 for no summary
	JobIndex     uint64
	SummaryIndex uint64
}

// MadeFrom returns whether the job and its summary, which can be nil, did not change since the
// allocations were counted.
func (q *JobQueuedAllocations) MadeFrom(job *Job, summary *JobSummary) bool {
	index := uint64(0)
	if summary != nil {
		index = summary.ModifyIndex
	}
	return q.JobIndex == job.ModifyIndex && q.SummaryIndex == index
}
