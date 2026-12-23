// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package autoscaler

import (
	"cmp"
	"maps"
	"slices"
	"strings"

	"github.com/bacanoo-io/norca/norca/norca/state"
	"github.com/bacanoo-io/norca/norca/norca/structs"
)

// What the last node of a group showed of the system jobs. A group without a node gets one
// for work that fits only when a system job does not run there (needsBareNode). When the job
// does run there, the node takes none of the work and goes again. The next node would be the
// same, so status.systemJobs keeps which system jobs ran on the nodes of the group. An empty
// group is counted without their room, for all work, and a new leader does so too.
//
// This holds for one version of a system job and one template of the group (templateOf). A
// change of either is a reason to try again.

const (
	// systemJobsKey is the field of the status, and maxSystemJobs the most task groups
	// that it holds. Work is tried beside those that are left out.
	systemJobsKey = "systemJobs"
	maxSystemJobs = 100
)

// systemSeen is the content of status.systemJobs.
type systemSeen struct {
	template string
	index    uint64 // nodes that joined up to this index may be of an earlier template

	// ran is the JobModifyIndex of the system job for each task group that ran on the
	// newest node.
	ran map[blockedWork]uint64
}

func (s systemSeen) isEqual(o systemSeen) bool {
	return s.template == o.template && s.index == o.index && maps.Equal(s.ran, o.ran)
}

// templateMark is the template that a leader last saw, and the index when it found it
// changed, 0 when it did not.
type templateMark struct {
	template string
	index    uint64
}

func (w systemWork) key() blockedWork {
	return blockedWork{namespace: w.job.Namespace, job: w.job.ID, group: w.tg.Name}
}

// seeSystemWork sets what is known of the system jobs on the nodes of the group: what the
// status says of the versions that run now, and what its newest node shows.
func (r *runner) seeSystemWork(g *demandGroup, status map[string]any, all []systemWork, store *state.StateStore) error {
	index, err := store.LatestIndex()
	if err != nil {
		return err
	}
	seen, isWritten := parseSystemJobs(status[systemJobsKey])
	mark, isKnown := r.templateSince[g.name]
	if isKnown && mark.template != g.template || isWritten && seen.template != g.template {
		mark.index = index
	}
	mark.template = g.template
	r.templateSince[g.name] = mark
	if seen.template != g.template {
		seen = systemSeen{template: g.template, ran: map[blockedWork]uint64{}}
	}
	seen.index = max(seen.index, mark.index)
	g.seen = seen

	current := make(map[blockedWork]uint64, len(all))
	for _, w := range all {
		current[w.key()] = w.job.JobModifyIndex
	}
	maps.DeleteFunc(seen.ran, func(work blockedWork, version uint64) bool { return current[work] != version })
	if len(g.members) == 0 || g.members[0].CreateIndex <= seen.index {
		return nil
	}

	allocs, err := store.AllocsByNode(nil, g.members[0].ID)
	if err != nil {
		return err
	}
	for _, w := range all {
		switch work := w.key(); {
		case !g.surelyRuns(w):
			delete(seen.ran, work) // the node is another one than that which showed it
		case len(seen.ran) < maxSystemJobs && slices.ContainsFunc(allocs, w.isRunBy):
			seen.ran[work] = w.job.JobModifyIndex
		}
	}
	return nil
}

// isRunBy reports whether the allocation runs the work in this version of its job.
func (w systemWork) isRunBy(alloc *structs.Allocation) bool {
	return alloc.ClientStatus == structs.AllocClientStatusRunning && alloc.Job != nil &&
		alloc.Namespace == w.job.Namespace && alloc.JobID == w.job.ID && alloc.TaskGroup == w.tg.Name &&
		alloc.Job.CreateIndex == w.job.CreateIndex && alloc.Job.Version == w.job.Version
}

// hasRun reports whether the work ran on the nodes that the group had.
func (g *demandGroup) hasRun(w systemWork) bool {
	version, ok := g.seen.ran[w.key()]
	return ok && version == w.job.JobModifyIndex
}

// systemJobsDoc builds status.systemJobs, nil when there is nothing to keep.
func systemJobsDoc(seen systemSeen) any {
	if len(seen.ran) == 0 && seen.index == 0 {
		return nil
	}
	jobs := []any{}
	for _, work := range slices.SortedFunc(maps.Keys(seen.ran), func(a, b blockedWork) int {
		return cmp.Or(strings.Compare(a.namespace, b.namespace), strings.Compare(a.job, b.job), strings.Compare(a.group, b.group))
	}) {
		jobs = append(jobs, map[string]any{"namespace": work.namespace, "job": work.job, "group": work.group,
			"jobModifyIndex": float64(seen.ran[work])})
	}
	return map[string]any{"template": seen.template, "index": float64(seen.index), "jobs": jobs}
}

// parseSystemJobs reads status.systemJobs, and reports whether there is one.
func parseSystemJobs(raw any) (systemSeen, bool) {
	doc := asMap(raw)
	seen := systemSeen{template: asString(doc["template"]), index: uint64(max(asInt(doc["index"]), 0)), ran: map[blockedWork]uint64{}}
	jobs, _ := doc["jobs"].([]any)
	for _, raw := range jobs {
		job := asMap(raw)
		work := blockedWork{namespace: asString(job["namespace"]), job: asString(job["job"]), group: asString(job["group"])}
		if work.job != "" && work.group != "" && len(seen.ran) < maxSystemJobs {
			seen.ran[work] = uint64(max(asInt(job["jobModifyIndex"]), 0))
		}
	}
	return seen, doc != nil
}
