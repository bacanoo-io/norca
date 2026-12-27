// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package norca

import (
	"strings"

	"github.com/bacanoo-io/norca/norca/norca/metricsstore"
	"github.com/bacanoo-io/norca/norca/norca/state"
	"github.com/bacanoo-io/norca/norca/norca/structs"
)

// The runs of a periodic or parameterized job are jobs of their own, each with
// a new ID. The metrics store keeps them as one job, their parent: a job that
// runs every minute would fill max_series in a day otherwise, and what a user
// wants to see is the usage over the runs. The autoscaler gets nothing from
// them: a run has no scaling policy, and the usage of the runs that were says
// nothing about the count of the next one.

// usageJobID returns the job whose series hold the usage of the job: its
// parent for a run, itself for any other job. A run that is gone from the
// state is told by its ID, so that its history can still be found.
func usageJobID(store *state.StateStore, namespace, jobID string) string {
	for {
		parent := ""
		if job, err := store.JobByID(nil, namespace, jobID); err == nil && job != nil {
			parent = job.ParentID
		} else if i := max(strings.LastIndex(jobID, structs.PeriodicLaunchSuffix),
			strings.LastIndex(jobID, structs.DispatchLaunchSuffix)); i > 0 {
			parent = jobID[:i]
		}
		// The ID of a run begins with that of its parent, so this ends. A
		// dispatched job can be periodic: its runs have two ancestors.
		if parent == "" || !strings.HasPrefix(jobID, parent+"/") {
			return jobID
		}
		jobID = parent
	}
}

// usageOfRuns returns the report as the metrics store keeps it: the usage of a
// run is that of its parent. The report is not changed.
func usageOfRuns(store *state.StateStore, report *structs.TaskGroupUsageReport) *structs.TaskGroupUsageReport {
	out := *report
	out.Groups = make([]*structs.TaskGroupUsage, 0, len(report.Groups))
	for _, g := range report.Groups {
		if g == nil {
			continue
		}
		namespace := g.Namespace
		if namespace == "" {
			namespace = structs.DefaultNamespace
		}
		if id := usageJobID(store, namespace, g.JobID); id != g.JobID {
			own := *g
			own.JobID = id
			g = &own
		}
		out.Groups = append(out.Groups, g)
	}
	return &out
}

// hasRuns reports whether the series of a job hold the usage of its runs.
func hasRuns(store *state.StateStore, namespace, jobID string) bool {
	job, err := store.JobByID(nil, namespace, jobID)
	return err == nil && job != nil && (job.IsPeriodic() || job.IsParameterized())
}

// addAllocCounts adds the allocations of a run to those of its job.
func addAllocCounts(a, b metricsstore.AllocCounts) metricsstore.AllocCounts {
	return metricsstore.AllocCounts{
		Running:  a.Running + b.Running,
		Queued:   a.Queued + b.Queued,
		Starting: a.Starting + b.Starting,
		Failed:   a.Failed + b.Failed,
		Lost:     a.Lost + b.Lost,
		Restarts: a.Restarts + b.Restarts,
	}
}
