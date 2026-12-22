// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package scheduler

import (
	"os"
	"sort"
	"testing"
	"time"

	"github.com/bacanoo-io/norca/norca/helper/pointer"
	"github.com/bacanoo-io/norca/norca/helper/testlog"
	"github.com/bacanoo-io/norca/norca/helper/uuid"
	"github.com/bacanoo-io/norca/norca/norca/mock"
	"github.com/bacanoo-io/norca/norca/norca/structs"
)

// openReconcilerFindings makes the tests of open findings run instead of
// being skipped. They fail until their finding is fixed.
const openReconcilerFindings = "NORCA_OPEN_FINDINGS"

// skipOpenFinding skips a test that shows an open finding of the review of
// the reconciler. The fix of the finding removes the call.
func skipOpenFinding(t *testing.T, id, line string) {
	t.Helper()
	if os.Getenv(openReconcilerFindings) == "" {
		t.Skipf("open finding %s: %s", id, line)
	}
}

// rvEvalID is the ID of the evaluation the tests reconcile for, when it does
// not matter which one it is.
const rvEvalID = "11111111-1111-1111-1111-111111111111"

// rvJob returns a service job with the group web of the given count, without
// an update block, that reschedules without a limit after 30 seconds.
func rvJob(count int, change ...func(*structs.TaskGroup)) *structs.Job {
	job := mock.Job()
	job.ID = "job"
	job.Version = 1
	job.JobModifyIndex = 100
	job.Update = structs.UpdateStrategy{}
	tg := job.TaskGroups[0]
	tg.Count = count
	tg.Update = nil
	tg.ReschedulePolicy = &structs.ReschedulePolicy{
		Delay: 30 * time.Second, DelayFunction: "constant", Unlimited: true,
	}
	for _, c := range change {
		c(tg)
	}
	return job
}

// rvNext returns the next version of job, changed by change.
func rvNext(job *structs.Job, change ...func(*structs.TaskGroup)) *structs.Job {
	next := job.Copy()
	next.Version++
	next.JobModifyIndex++
	for _, c := range change {
		c(next.TaskGroups[0])
	}
	return next
}

func rvCount(count int) func(*structs.TaskGroup) {
	return func(tg *structs.TaskGroup) { tg.Count = count }
}

// rvUpdate gives the group an update block.
func rvUpdate(maxParallel, canary int) func(*structs.TaskGroup) {
	return func(tg *structs.TaskGroup) {
		tg.Update = structs.DefaultUpdateStrategy.Copy()
		tg.Update.MaxParallel = maxParallel
		tg.Update.Canary = canary
	}
}

func rvMaxDisconnect(d time.Duration) func(*structs.TaskGroup) {
	return func(tg *structs.TaskGroup) { tg.MaxClientDisconnect = pointer.Of(d) }
}

func rvStopAfter(d time.Duration) func(*structs.TaskGroup) {
	return func(tg *structs.TaskGroup) { tg.StopAfterClientDisconnect = pointer.Of(d) }
}

// rvAlloc returns a running allocation of the group web with the given index,
// on a node of its own.
func rvAlloc(job *structs.Job, index int, change ...func(*structs.Allocation)) *structs.Allocation {
	a := mock.Alloc()
	a.Job, a.JobID, a.Namespace = job, job.ID, job.Namespace
	a.NodeID = uuid.Generate()
	a.Name = structs.AllocName(job.ID, a.TaskGroup, uint(index))
	a.DesiredStatus = structs.AllocDesiredStatusRun
	a.ClientStatus = structs.AllocClientStatusRunning
	a.DeploymentID = ""
	a.TaskStates = nil
	a.Metrics = nil
	for _, c := range change {
		c(a)
	}
	return a
}

// rvAllocs returns count running allocations with the indexes 0 to count-1.
func rvAllocs(job *structs.Job, count int, change ...func(*structs.Allocation)) []*structs.Allocation {
	var allocs []*structs.Allocation
	for i := range count {
		allocs = append(allocs, rvAlloc(job, i, change...))
	}
	return allocs
}

// rvFailedAt makes an allocation one that failed at the given time.
func rvFailedAt(at time.Time) func(*structs.Allocation) {
	return func(a *structs.Allocation) {
		a.ClientStatus = structs.AllocClientStatusFailed
		a.TaskStates = map[string]*structs.TaskState{"web": {
			State: structs.TaskStateDead, Failed: true, StartedAt: at.Add(-time.Hour), FinishedAt: at,
		}}
	}
}

// rvUnknownSince makes an allocation one whose client was disconnected at the
// given time and did not come back.
func rvUnknownSince(at time.Time) func(*structs.Allocation) {
	return func(a *structs.Allocation) {
		a.ClientStatus = structs.AllocClientStatusUnknown
		a.AllocStates = []*structs.AllocState{{
			Field: structs.AllocStateFieldClientStatus, Value: structs.AllocClientStatusUnknown, Time: at,
		}}
	}
}

// rvStoppedLost makes an allocation one that was lost and stopped by an
// earlier evaluation at the given time.
func rvStoppedLost(at time.Time) func(*structs.Allocation) {
	return func(a *structs.Allocation) {
		a.DesiredStatus = structs.AllocDesiredStatusStop
		a.DesiredDescription = allocLost
		a.ClientStatus = structs.AllocClientStatusLost
		a.AllocStates = []*structs.AllocState{{
			Field: structs.AllocStateFieldClientStatus, Value: structs.AllocClientStatusLost, Time: at,
		}}
	}
}

func rvMigrating(a *structs.Allocation) { a.DesiredTransition.Migrate = pointer.Of(true) }

// rvInDeployment makes an allocation part of the deployment d. healthy is nil
// for one whose health is not known yet.
func rvInDeployment(d *structs.Deployment, healthy *bool, canary bool) func(*structs.Allocation) {
	return func(a *structs.Allocation) {
		a.DeploymentID = d.ID
		a.DeploymentStatus = &structs.AllocDeploymentStatus{Healthy: healthy, Canary: canary}
		if canary {
			dstate := d.TaskGroups[a.TaskGroup]
			dstate.PlacedCanaries = append(dstate.PlacedCanaries, a.ID)
		}
	}
}

// rvReplacedBy links an allocation to the one that replaces it.
func rvReplacedBy(old, replacement *structs.Allocation) {
	old.NextAllocation = replacement.ID
	replacement.PreviousAllocation = old.ID
}

// rvDeployment returns a running deployment of job for the group web.
func rvDeployment(job *structs.Job, dstate structs.DeploymentState) *structs.Deployment {
	d := structs.NewDeployment(job, 50)
	d.TaskGroups["web"] = &dstate
	return d
}

// rvNodes returns the nodes of the allocations, all with the given status.
func rvNodes(status string, allocs ...*structs.Allocation) map[string]*structs.Node {
	nodes := make(map[string]*structs.Node)
	for _, a := range allocs {
		n := mock.Node()
		n.ID, n.Status = a.NodeID, status
		nodes[n.ID] = n
	}
	return nodes
}

// rvUpdateFn updates every allocation of another version destructively.
func rvUpdateFn(existing *structs.Allocation, job *structs.Job, _ *structs.TaskGroup) (bool, bool, *structs.Allocation) {
	same := existing.Job.JobModifyIndex == job.JobModifyIndex
	return same, !same, nil
}

// rvCase is one state to reconcile.
type rvCase struct {
	job        *structs.Job
	deployment *structs.Deployment
	allocs     []*structs.Allocation
	nodes      map[string]*structs.Node
	updateFn   allocUpdateType
	evalID     string
	now        time.Time
}

func (c rvCase) run(t *testing.T) *reconcileResults {
	t.Helper()
	if c.updateFn == nil {
		c.updateFn = rvUpdateFn
	}
	if c.evalID == "" {
		c.evalID = rvEvalID
	}
	r := NewAllocReconciler(testlog.HCLogger(t), c.updateFn, c.job.Type == structs.JobTypeBatch,
		c.job.ID, c.job, c.deployment, c.allocs, c.nodes, c.evalID, 50, true)
	if !c.now.IsZero() {
		r.now = c.now
	}
	return r.Compute()
}

// rvApply returns the allocations as they are after the results were applied
// and every new allocation runs: a stopped allocation is stopped, a placement
// and a destructive update give a new running allocation.
func rvApply(job *structs.Job, allocs []*structs.Allocation, r *reconcileResults) []*structs.Allocation {
	byID := make(map[string]*structs.Allocation, len(allocs))
	for _, a := range allocs {
		byID[a.ID] = a.Copy()
	}
	stop := func(a *structs.Allocation, status string) {
		s := byID[a.ID]
		s.DesiredStatus = structs.AllocDesiredStatusStop
		if status != "" {
			s.ClientStatus = status
		}
	}
	place := func(name string, prev *structs.Allocation) {
		a := rvAlloc(job, int(structs.AllocIndexFromName(name, job.ID, "web")))
		byID[a.ID] = a
		if prev != nil {
			rvReplacedBy(byID[prev.ID], a)
		}
	}
	for _, s := range r.stop {
		stop(s.alloc, s.clientStatus)
	}
	for _, u := range r.destructiveUpdate {
		stop(u.stopAlloc, "")
		place(u.placeName, u.stopAlloc)
	}
	for _, p := range r.place {
		place(p.name, p.previousAlloc)
	}
	out := make([]*structs.Allocation, 0, len(byID))
	for _, a := range byID {
		out = append(out, a)
	}
	return out
}

// rvRunning returns the sorted indexes of the allocations that should run and
// are known to.
func rvRunning(allocs []*structs.Allocation) []int {
	out := []int{}
	for _, a := range allocs {
		if !a.TerminalStatus() && a.ClientStatus != structs.AllocClientStatusUnknown {
			out = append(out, int(a.Index()))
		}
	}
	sort.Ints(out)
	return out
}

// rvStopped returns the sorted indexes of the stopped allocations.
func rvStopped(r *reconcileResults) []int {
	out := []int{}
	for _, s := range r.stop {
		out = append(out, int(s.alloc.Index()))
	}
	sort.Ints(out)
	return out
}

// rvPlaced returns the sorted indexes of the placements.
func rvPlaced(r *reconcileResults) []int {
	out := []int{}
	for _, p := range r.place {
		out = append(out, int(allocNameToIndex(p.name)))
	}
	sort.Ints(out)
	return out
}
