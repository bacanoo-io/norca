// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package state

import (
	"math/rand"
	"testing"

	"github.com/shoenig/test/must"

	"github.com/bacanoo-io/norca/norca/ci"
	"github.com/bacanoo-io/norca/norca/norca/mock"
	"github.com/bacanoo-io/norca/norca/norca/structs"
)

// The deployment that serves a group is the newest one that has the group, whose canaries are
// promoted or that has none, that no gate holds or refused, and that did not fail. When there is
// none, it is the newest of those that only failed. Deployments are written, changed and deleted
// in any order, and the answer is the same as that of a walk over all of them.
func TestStateStore_ServingDeployment(t *testing.T) {
	ci.Parallel(t)
	for seed := range int64(20) {
		r := rand.New(rand.NewSource(seed))
		store, index := testStateStore(t), uint64(100)
		stored := map[string]*structs.Deployment{}
		groups, jobs := []string{"a", "ab", "b"}, []string{"job", "job-2"}
		for range 60 {
			index++
			d := mock.Deployment()
			for _, old := range stored {
				if r.Intn(3) == 0 {
					d = old.Copy()
				}
				break
			}
			if stored[d.ID] != nil && r.Intn(4) == 0 {
				must.NoError(t, store.DeleteDeployment(index, []string{d.ID}))
				delete(stored, d.ID)
				continue
			}
			if stored[d.ID] == nil {
				d.JobID, d.JobCreateIndex, d.JobVersion = jobs[r.Intn(2)], uint64(1+r.Intn(2)), uint64(r.Intn(300))
			}
			d.TaskGroups, d.Gate, d.Status = map[string]*structs.DeploymentState{}, nil, structs.DeploymentStatusRunning
			if r.Intn(2) == 0 {
				d.Status = structs.DeploymentStatusFailed
			}
			for _, group := range groups {
				if r.Intn(3) > 0 {
					d.TaskGroups[group] = &structs.DeploymentState{DesiredCanaries: r.Intn(2), Promoted: r.Intn(3) == 0}
				}
			}
			if decision := r.Intn(6); decision < 3 {
				d.Gate = &structs.DeploymentGate{Decision: []string{"", structs.DeploymentGateApproved, structs.DeploymentGateRejected}[decision]}
			}
			must.NoError(t, store.UpsertDeployment(index, d))
			stored[d.ID] = d
		}
		for _, job := range jobs {
			for _, created := range []uint64{1, 2, 3} {
				for _, group := range append(groups, "none", "") {
					var want *structs.Deployment
					for _, d := range stored {
						state := d.TaskGroups[group]
						if d.JobID != job || d.JobCreateIndex != created || state == nil || state.DesiredCanaries > 0 && !state.Promoted ||
							d.Gate != nil && d.Gate.Decision != structs.DeploymentGateApproved {
							continue
						}
						if goesBefore(d, want) {
							want = d
						}
					}
					got, err := store.ServingDeployment(nil, structs.DefaultNamespace, job, created, group)
					must.NoError(t, err)
					must.Eq(t, want, got, must.Sprintf("seed %d, job %s created at %d, group %q", seed, job, created, group))
				}
			}
		}
	}
}

// goesBefore returns whether d serves a group rather than other, when neither waits.
func goesBefore(d, other *structs.Deployment) bool {
	if other == nil {
		return true
	}
	failed, otherFailed := d.Status == structs.DeploymentStatusFailed, other.Status == structs.DeploymentStatusFailed
	switch {
	case failed != otherFailed:
		return otherFailed
	case d.JobVersion != other.JobVersion:
		return d.JobVersion > other.JobVersion
	}
	return d.CreateIndex > other.CreateIndex
}

// The canaries of one of two groups are not promoted in version 1, so that version 0 runs that
// one. The versions that come then wait for their approval, and remove the group: both
// versions that run stay stored.
func TestStateStore_JobVersions_KeepsTheRemovedGroup(t *testing.T) {
	ci.Parallel(t)
	store, index := testStateStore(t), uint64(100)
	register := func(job *structs.Job, d *structs.Deployment) *structs.Job {
		index++
		must.NoError(t, store.UpsertJob(structs.MsgTypeTestSetup, index, nil, job))
		stored, err := store.JobByID(nil, job.Namespace, job.ID)
		must.NoError(t, err)
		index++
		d.JobVersion, d.JobCreateIndex = stored.Version, stored.CreateIndex
		must.NoError(t, store.UpsertDeployment(index, d))
		return stored.Copy()
	}
	job := mock.Job()
	other := job.TaskGroups[0].Copy()
	other.Name = "removed"
	job.TaskGroups = append(job.TaskGroups, other)
	d := structs.NewDeployment(job, 50)
	d.TaskGroups["web"], d.TaskGroups["removed"] = &structs.DeploymentState{DesiredTotal: 1}, &structs.DeploymentState{DesiredTotal: 1}
	job = register(job, d)

	job.Priority++
	d = structs.NewDeployment(job, 50)
	d.TaskGroups["web"], d.TaskGroups["removed"] = &structs.DeploymentState{DesiredTotal: 1}, &structs.DeploymentState{DesiredTotal: 1, DesiredCanaries: 1}
	job = register(job, d)

	job.TaskGroups = job.TaskGroups[:1]
	for i := range 9 {
		job.TaskGroups[0].Tasks[0].Env = map[string]string{"i": string(rune('a' + i))}
		d = waiting(job, i)
		job = register(job, d)
	}
	for version := range uint64(3) {
		kept, err := store.JobByIDAndVersion(nil, job.Namespace, job.ID, version)
		must.NoError(t, err)
		must.Eq(t, version < 2, kept != nil, must.Sprintf("version %d", version))
	}
}

// Version 0 has a deployment, and version 1, without an update block, none: its allocation
// tells that it runs. Both stay stored while later ones wait for their promotion. A version that
// updated an allocation in place while its own canaries wait does not run for good.
func TestStateStore_JobVersions_KeepsTheOneWithoutDeployment(t *testing.T) {
	ci.Parallel(t)
	store, index := testStateStore(t), uint64(100)
	register := func(job *structs.Job) *structs.Job {
		index++
		must.NoError(t, store.UpsertJob(structs.MsgTypeTestSetup, index, nil, job))
		stored, err := store.JobByID(nil, job.Namespace, job.ID)
		must.NoError(t, err)
		return stored.Copy()
	}
	deployed := func(job *structs.Job, state *structs.DeploymentState) {
		index++
		d := structs.NewDeployment(job, 50)
		d.TaskGroups["web"] = state
		must.NoError(t, store.UpsertDeployment(index, d))
	}
	run := func(job *structs.Job) {
		index++
		alloc := mock.Alloc()
		alloc.Job, alloc.JobID, alloc.DeploymentID = job.Copy(), job.ID, ""
		must.NoError(t, store.UpsertAllocs(structs.MsgTypeTestSetup, index, []*structs.Allocation{alloc}))
	}
	job := register(mock.Job())
	deployed(job, &structs.DeploymentState{DesiredTotal: 1})
	job.TaskGroups[0].Update = nil
	job.TaskGroups[0].Tasks[0].Env = map[string]string{"i": "no block"}
	job = register(job)
	run(job)
	for i := range 9 {
		job.TaskGroups[0].Update = structs.DefaultUpdateStrategy.Copy()
		job.TaskGroups[0].Update.Canary = 1
		job.TaskGroups[0].Tasks[0].Env = map[string]string{"i": string(rune('a' + i))}
		job = register(job)
		deployed(job, &structs.DeploymentState{DesiredTotal: 1, DesiredCanaries: 1})
		if i == 0 {
			run(job)
		}
	}
	for version := range uint64(3) {
		kept, err := store.JobByIDAndVersion(nil, job.Namespace, job.ID, version)
		must.NoError(t, err)
		must.Eq(t, version < 2, kept != nil, must.Sprintf("version %d", version))
	}
}

// Deployments are written by the ways that the servers write them: a plan, a change of the
// status, the decision at the gate, a promotion, a deletion and a restore. The index gives what a
// walk over all of them gives, and has no entry of an earlier state of one.
func TestStateStore_ServingDeployment_WaysToWrite(t *testing.T) {
	ci.Parallel(t)
	for seed := range int64(40) {
		r := rand.New(rand.NewSource(seed))
		store, index := testStateStore(t), uint64(100)
		job := mock.Job()
		job.Gated = true
		must.NoError(t, store.UpsertJob(structs.MsgTypeTestSetup, index, nil, job))
		job, err := store.JobByID(nil, job.Namespace, job.ID)
		must.NoError(t, err)
		all := func(s *StateStore) (out []*structs.Deployment) {
			iter, err := s.Deployments(nil, SortDefault)
			must.NoError(t, err)
			for raw := iter.Next(); raw != nil; raw = iter.Next() {
				out = append(out, raw.(*structs.Deployment))
			}
			return out
		}
		check := func(s *StateStore, step int, did string) {
			var want *structs.Deployment
			entries := 0
			for _, d := range all(s) {
				waits := d.TaskGroups["web"].DesiredCanaries > 0 && !d.TaskGroups["web"].Promoted ||
					d.Gate != nil && d.Gate.Decision != structs.DeploymentGateApproved
				if !waits {
					entries++
					if goesBefore(d, want) {
						want = d
					}
				}
			}
			got, err := s.ServingDeployment(nil, job.Namespace, job.ID, job.CreateIndex, "web")
			must.NoError(t, err)
			must.Eq(t, want, got, must.Sprintf("seed %d, step %d, %s", seed, step, did))
			iter, err := s.db.ReadTxn().Get("deployment", indexServing+"_prefix", job.Namespace, job.ID, job.CreateIndex, "web")
			must.NoError(t, err)
			for raw := iter.Next(); raw != nil; raw = iter.Next() {
				entries--
			}
			must.Eq(t, 0, entries, must.Sprintf("seed %d, step %d, %s: entries", seed, step, did))
		}
		for step := range 80 {
			index++
			list, did := all(store), "plan"
			var d *structs.Deployment
			if len(list) > 0 {
				d = list[r.Intn(len(list))]
			}
			switch what := r.Intn(6); {
			case d == nil || what < 2:
				d = structs.NewDeployment(job, 50)
				d.JobVersion = uint64(r.Intn(6))
				d.TaskGroups["web"] = &structs.DeploymentState{DesiredTotal: 2, DesiredCanaries: r.Intn(2)}
				if r.Intn(2) == 0 {
					d.Gate = &structs.DeploymentGate{}
					d.Status = structs.DeploymentStatusPending
				}
				must.NoError(t, store.UpsertPlanResults(structs.MsgTypeTestSetup, index, &structs.ApplyPlanResultsRequest{
					AllocUpdateRequest: structs.AllocUpdateRequest{Job: job}, Deployment: d}))
			case what == 2:
				did = "status"
				u := &structs.DeploymentStatusUpdate{DeploymentID: d.ID, Status: structs.DeploymentStatusRunning}
				if !d.WaitsForApproval() && r.Intn(2) == 0 {
					u.Status = structs.DeploymentStatusFailed
				}
				if d.WaitsForApproval() {
					did = "gate"
					u.Gate = &structs.DeploymentGate{Decision: structs.DeploymentGateApproved}
					if r.Intn(2) == 0 {
						u.Status, u.Gate.Decision = structs.DeploymentStatusFailed, structs.DeploymentGateRejected
					}
				}
				// One that ended is refused, after which nothing is written
				_ = store.UpdateDeploymentStatus(structs.MsgTypeTestSetup, index, &structs.DeploymentStatusUpdateRequest{DeploymentUpdate: u})
			case what == 3:
				did = "promote"
				_ = store.UpdateDeploymentPromotion(structs.MsgTypeTestSetup, index, &structs.ApplyDeploymentPromoteRequest{
					DeploymentPromoteRequest: structs.DeploymentPromoteRequest{DeploymentID: d.ID, All: true}})
				if d.TaskGroups["web"].DesiredCanaries > 0 && !d.TaskGroups["web"].Promoted && r.Intn(2) == 0 {
					next := d.Copy()
					next.TaskGroups["web"].Promoted = true
					must.NoError(t, store.UpsertDeployment(index, next))
				}
			case what == 4:
				did = "delete"
				must.NoError(t, store.DeleteDeployment(index, []string{d.ID}))
			default:
				did = "restore"
				other := testStateStore(t)
				restore, err := other.Restore()
				must.NoError(t, err)
				must.NoError(t, restore.JobRestore(job.Copy()))
				for _, d := range all(store) {
					must.NoError(t, restore.DeploymentRestore(d.Copy()))
				}
				must.NoError(t, restore.Commit())
				store = other
			}
			check(store, step, did)
		}
	}
}
