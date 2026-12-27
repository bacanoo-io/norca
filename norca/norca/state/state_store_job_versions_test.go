// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package state

import (
	"testing"

	"github.com/shoenig/test/must"

	"github.com/bacanoo-io/norca/norca/ci"
	"github.com/bacanoo-io/norca/norca/norca/mock"
	"github.com/bacanoo-io/norca/norca/norca/structs"
)

// The version that runs stays stored while later ones wait for their promotion or approval,
// and the servers do not keep more versions for it.
func TestStateStore_JobVersions_KeepsWhatRuns(t *testing.T) {
	ci.Parallel(t)

	const (
		byDeployment = "deployment"
		byAlloc      = "allocation"
		none         = "nothing"
	)
	for _, tc := range []struct {
		name  string
		tells string // what tells the version that runs
		next  func(job *structs.Job, i int) *structs.Deployment
		keeps bool
	}{
		{"canaries", byDeployment, unpromoted, true},
		{"canaries, deployment collected", byAlloc, unpromoted, true},
		{"canaries, nothing runs", none, unpromoted, false},
		{"rollouts failed", byDeployment, failed, true},
		{"rollouts failed, deployment collected", byAlloc, failed, true},
		{"rollouts failed, nothing runs", none, failed, false},
		{"promoted, rollouts failed", byDeployment, func(job *structs.Job, i int) *structs.Deployment {
			d := unpromoted(job, i)
			d.Status, d.TaskGroups["web"].Promoted = structs.DeploymentStatusFailed, true
			return d
		}, true},
		{"the last one rolls out", byDeployment, func(job *structs.Job, i int) *structs.Deployment {
			d := failed(job, i)
			if i == 7 {
				d.Status = structs.DeploymentStatusRunning
			}
			return d
		}, true},
		{"one served later", byDeployment, func(job *structs.Job, i int) *structs.Deployment {
			d := failed(job, i)
			if i == 2 {
				d.Status = structs.DeploymentStatusSuccessful
			}
			return d
		}, false},
		{"gate", byDeployment, waiting, true},
		{"gate, deployment collected", byAlloc, waiting, true},
		{"rolls out", byDeployment, func(job *structs.Job, _ int) *structs.Deployment {
			d := structs.NewDeployment(job, 50)
			d.TaskGroups["web"] = &structs.DeploymentState{DesiredTotal: 1}
			return d
		}, false},
		{"promoted later", byDeployment, func(job *structs.Job, i int) *structs.Deployment {
			d := unpromoted(job, i)
			d.TaskGroups["web"].Promoted = i == 3
			return d
		}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			store, index := testStateStore(t), uint64(100)
			next := func() uint64 { index++; return index }
			register := func(job *structs.Job) *structs.Job {
				must.NoError(t, store.UpsertJob(structs.MsgTypeTestSetup, next(), nil, job))
				stored, err := store.JobByID(nil, job.Namespace, job.ID)
				must.NoError(t, err)
				return stored
			}
			job := register(mock.Job())
			switch tc.tells {
			case byDeployment:
				d := structs.NewDeployment(job, 50)
				d.TaskGroups["web"] = &structs.DeploymentState{DesiredTotal: 1}
				must.NoError(t, store.UpsertDeployment(next(), d))
			case byAlloc:
				alloc := mock.Alloc()
				alloc.Job, alloc.JobID, alloc.DeploymentID = job, job.ID, ""
				must.NoError(t, store.UpsertAllocs(structs.MsgTypeTestSetup, next(), []*structs.Allocation{alloc}))
			}
			var last *structs.Deployment
			for i := range 9 {
				up := job.Copy()
				up.TaskGroups[0].Tasks[0].Env = map[string]string{"i": string(rune('a' + i))}
				up.TaskGroups[0].Update = structs.DefaultUpdateStrategy.Copy()
				d := tc.next(up, i)
				up = register(up)
				d.JobVersion, d.JobCreateIndex, d.JobModifyIndex = up.Version, up.CreateIndex, up.JobModifyIndex
				must.NoError(t, store.UpsertDeployment(next(), d))
				// The scheduler ends the one before
				if last != nil && last.Active() {
					last = last.Copy()
					last.Status = structs.DeploymentStatusCancelled
					must.NoError(t, store.UpsertDeployment(next(), last))
				}
				last = d
			}

			versions, err := store.JobVersionsByID(nil, job.Namespace, job.ID)
			must.NoError(t, err)
			must.Len(t, structs.JobDefaultTrackedVersions, versions)
			must.Eq(t, 9, versions[0].Version)
			kept, err := store.JobByIDAndVersion(nil, job.Namespace, job.ID, 0)
			must.NoError(t, err)
			must.Eq(t, tc.keeps, kept != nil)
		})
	}
}

func unpromoted(job *structs.Job, _ int) *structs.Deployment {
	job.TaskGroups[0].Update.Canary = 1
	d := structs.NewDeployment(job, 50)
	d.TaskGroups["web"] = &structs.DeploymentState{DesiredCanaries: 1, DesiredTotal: 1}
	return d
}

func failed(job *structs.Job, _ int) *structs.Deployment {
	d := structs.NewDeployment(job, 50)
	d.TaskGroups["web"] = &structs.DeploymentState{DesiredTotal: 1}
	d.Status = structs.DeploymentStatusFailed
	return d
}

func waiting(job *structs.Job, _ int) *structs.Deployment {
	job.Gated = true
	d := structs.NewDeployment(job, 50)
	d.TaskGroups["web"] = &structs.DeploymentState{DesiredTotal: 1}
	d.Status, d.Gate = structs.DeploymentStatusPending, &structs.DeploymentGate{WaitingSince: 1}
	return d
}

// A limit of one version keeps the current one, and the one that runs beside it.
func TestStateStore_JobVersions_LimitOfOne(t *testing.T) {
	ci.Parallel(t)
	store := testStateStore(t)
	store.config.JobTrackedVersions = 1
	job := mock.Job()
	must.NoError(t, store.UpsertJob(structs.MsgTypeTestSetup, 100, nil, job))
	must.NoError(t, store.UpdateJobStability(101, job.Namespace, job.ID, 0, true))
	next := job.Copy()
	next.Priority++
	must.NoError(t, store.UpsertJob(structs.MsgTypeTestSetup, 102, nil, next))
	current, err := store.JobByIDAndVersion(nil, job.Namespace, job.ID, 1)
	must.NoError(t, err)
	must.NotNil(t, current)
}

// The IDs of jobs keep their case, so "Web" and "web" are two jobs, whose versions,
// sources and evaluations are apart.
func TestStateStore_JobIDsThatDifferInCase(t *testing.T) {
	ci.Parallel(t)

	s := testStateStore(t)
	upper, lower := mock.Job(), mock.Job()
	upper.ID, lower.ID = "Web", "web"
	must.NoError(t, s.UpsertJob(structs.MsgTypeTestSetup, 10, &structs.JobSubmission{Source: "upper"}, upper))
	must.NoError(t, s.UpsertJob(structs.MsgTypeTestSetup, 11, &structs.JobSubmission{Source: "lower"}, lower))

	blocked, done := mock.Eval(), mock.Eval()
	blocked.JobID, blocked.Status = lower.ID, structs.EvalStatusBlocked
	done.JobID, done.Status = upper.ID, structs.EvalStatusComplete
	must.NoError(t, s.UpsertEvals(structs.MsgTypeTestSetup, 12, []*structs.Evaluation{blocked}))
	must.NoError(t, s.UpsertEvals(structs.MsgTypeTestSetup, 13, []*structs.Evaluation{done}))
	stored, err := s.EvalByID(nil, blocked.ID)
	must.NoError(t, err)
	must.Eq(t, structs.EvalStatusBlocked, stored.Status)

	check := func(id, source string) {
		t.Helper()
		version, err := s.JobByIDAndVersion(nil, upper.Namespace, id, 0)
		must.NoError(t, err)
		must.NotNil(t, version)
		must.Eq(t, id, version.ID)
		submission, err := s.JobSubmission(nil, upper.Namespace, id, 0)
		must.NoError(t, err)
		must.NotNil(t, submission)
		must.Eq(t, source, submission.Source)
	}
	check("Web", "upper")
	check("web", "lower")

	must.NoError(t, s.DeleteJob(14, upper.Namespace, upper.ID))
	check("web", "lower")
}
