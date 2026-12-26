// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package structs

import (
	"testing"

	"github.com/bacanoo-io/norca/norca/ci"
	"github.com/shoenig/test/must"
)

func gateTestJob() *Job {
	job := testJob()
	job.Gate = &JobGate{Approval: true}
	for _, tg := range job.TaskGroups {
		tg.Update = DefaultUpdateStrategy.Copy()
	}
	return job
}

// The mark of a gated version is not part of the spec: a resubmission of
// the same spec is no change.
func TestJob_SpecChanged_IgnoresGated(t *testing.T) {
	job := gateTestJob()
	marked := job.Copy()
	marked.Gated = true
	must.False(t, job.SpecChanged(marked))
	must.False(t, marked.SpecChanged(job))

	off := job.Copy()
	off.Gate = nil
	must.True(t, job.SpecChanged(off), must.Sprint("the gate block is part of the spec"))
}

// The gate is refused on a job that creates no deployments.
func TestJob_Validate_Gate(t *testing.T) {
	job := gateTestJob()
	must.NoError(t, job.validateGate())

	batch := gateTestJob()
	batch.Type = JobTypeBatch
	must.ErrorContains(t, batch.validateGate(), "a batch job creates no deployments to hold")

	system := gateTestJob()
	system.Type = JobTypeSystem
	must.ErrorContains(t, system.validateGate(), "a system job creates no deployments to hold")

	noUpdate := gateTestJob()
	for _, tg := range noUpdate.TaskGroups {
		tg.Update = nil
	}
	must.ErrorContains(t, noUpdate.validateGate(), "has no update strategy")

	none := gateTestJob()
	none.Gate = nil
	none.Type = JobTypeBatch
	must.NoError(t, none.validateGate())
}

// Copies do not share the gates.
func TestGate_Copy(t *testing.T) {
	job := gateTestJob()
	c := job.Copy()
	c.Gate.Approval = false
	must.True(t, job.Gate.Approval)

	d := NewDeployment(job, 50)
	d.Gate = &DeploymentGate{WaitingSince: 1}
	dc := d.Copy()
	dc.Gate.Decision = DeploymentGateApproved
	must.Eq(t, "", d.Gate.Decision)
}

// The job diff shows the gate.
func TestJobDiff_Gate(t *testing.T) {
	old := gateTestJob()
	added := old.Copy()
	old.Gate = nil
	diff, err := old.Diff(added, false)
	must.NoError(t, err)
	must.Eq(t, DiffTypeEdited, diff.Type)
	var gate *ObjectDiff
	for _, o := range diff.Objects {
		if o.Name == "Gate" {
			gate = o
		}
	}
	must.NotNil(t, gate)
	must.Eq(t, DiffTypeAdded, gate.Type)
	must.Len(t, 1, gate.Fields)
	must.Eq(t, "Approval", gate.Fields[0].Name)
	must.Eq(t, "true", gate.Fields[0].New)

	// The mark alone is no difference.
	marked := added.Copy()
	marked.Gated = true
	diff, err = added.Diff(marked, false)
	must.NoError(t, err)
	must.Eq(t, DiffTypeNone, diff.Type)
}

// Review finding M10: a gate that asks for no approval is no gate, on any
// job.
func TestJob_Validate_GateWithoutApproval(t *testing.T) {
	for _, gate := range []*JobGate{{}, {Approval: false}} {
		batch := gateTestJob()
		batch.Type = JobTypeBatch
		batch.Gate = gate
		must.NoError(t, batch.validateGate())
	}

	// The gate needs an update strategy in every task group.
	two := gateTestJob()
	other := two.TaskGroups[0].Copy()
	other.Name = "other"
	other.Update = nil
	two.TaskGroups = append(two.TaskGroups, other)
	must.ErrorContains(t, two.validateGate(), "update strategy")
}

// TestRunningVersion tests whose groups and counts hold: those of the current version,
// or of the one that runs while it waits for its approval.
func TestRunningVersion(t *testing.T) {
	ci.Parallel(t)

	const create = 10
	version := func(v uint64, gated bool, count int) *Job {
		return &Job{ID: "web", CreateIndex: create, Version: v, Gated: gated, TaskGroups: []*TaskGroup{{Name: "web", Count: count}}}
	}
	alloc := func(job *Job, desired string) *Allocation {
		return &Allocation{Job: job, TaskGroup: "web", DesiredStatus: desired}
	}
	deployment := func(v uint64, status, decision string) *Deployment {
		return &Deployment{JobCreateIndex: create, JobVersion: v, CreateIndex: 100 + v, Status: status, Gate: &DeploymentGate{Decision: decision}}
	}
	waits := deployment(2, DeploymentStatusPending, "")
	v0, v1, v2 := version(0, false, 6), version(1, true, 4), version(2, true, 2)
	run := AllocDesiredStatusRun
	other := version(0, false, 9)
	other.CreateIndex = 5
	stopped := version(2, true, 2)
	stopped.Stop = true

	for _, c := range []struct {
		name        string
		job         *Job
		versions    []*Job
		deployments []*Deployment
		allocs      []*Allocation
		version     uint64
		count       int
	}{
		{"not gated", version(2, false, 2), []*Job{v0}, nil, nil, 2, 2},
		{"stopped", stopped, []*Job{stopped, v0}, nil, nil, 2, 2},
		{"waits, the version before was never approved", v2, []*Job{v2, v1, v0}, []*Deployment{waits}, nil, 0, 6},
		{"waits, the version before was approved", v2, []*Job{v2, v1, v0},
			[]*Deployment{waits, deployment(1, DeploymentStatusSuccessful, DeploymentGateApproved)}, nil, 1, 4},
		{"no evaluation yet", v2, []*Job{v2, v0}, []*Deployment{deployment(1, DeploymentStatusCancelled, "")}, nil, 0, 6},
		{"approved", v2, []*Job{v2, v0}, []*Deployment{deployment(2, DeploymentStatusRunning, DeploymentGateApproved)}, nil, 2, 2},
		{"approved, and the deployment is gone", v2, []*Job{v2, v0}, nil, []*Allocation{alloc(v2, run)}, 2, 2},
		{"the version is not stored any more", v2, []*Job{v2, v1}, []*Deployment{waits, deployment(1, DeploymentStatusCancelled, "")},
			[]*Allocation{alloc(version(0, false, 3), run), alloc(v0, run), alloc(version(0, false, 8), AllocDesiredStatusStop), alloc(other, run)}, 0, 6},
		{"the first version", v2, []*Job{v2, other}, []*Deployment{waits}, []*Allocation{alloc(other, run)}, 2, 2},
	} {
		t.Run(c.name, func(t *testing.T) {
			got := RunningVersion(c.job, c.versions, c.deployments, c.allocs)
			must.Eq(t, c.version, got.Version)
			must.Eq(t, c.count, got.TaskGroups[0].Count)
		})
	}
	must.Eq(t, 6, v0.TaskGroups[0].Count)
}

// What became of the version of a deployment in a group, also after it has ended.
func TestDeployment_Rollout(t *testing.T) {
	ci.Parallel(t)
	plain, waits, promoted := &DeploymentState{}, &DeploymentState{DesiredCanaries: 1}, &DeploymentState{DesiredCanaries: 1, Promoted: true}
	gate := func(decision string) *DeploymentGate { return &DeploymentGate{Decision: decision} }
	for _, tc := range []struct {
		name                   string
		state                  *DeploymentState
		gate                   *DeploymentGate
		runs, failed, canceled GroupRollout
	}{
		{"no group", nil, nil, RolloutNone, RolloutNone, RolloutNone},
		{"no group, a gate", nil, gate(DeploymentGateApproved), RolloutWaits, RolloutWaits, RolloutWaits},
		{"no canaries", plain, nil, RolloutServes, RolloutFailed, RolloutServes},
		{"canaries", waits, nil, RolloutWaits, RolloutWaits, RolloutWaits},
		{"promoted", promoted, nil, RolloutServes, RolloutFailed, RolloutServes},
		{"gate waits", plain, gate(""), RolloutWaits, RolloutWaits, RolloutWaits},
		{"rejected", plain, gate(DeploymentGateRejected), RolloutWaits, RolloutWaits, RolloutWaits},
		{"approved", plain, gate(DeploymentGateApproved), RolloutServes, RolloutFailed, RolloutServes},
		{"approved, canaries", waits, gate(DeploymentGateApproved), RolloutWaits, RolloutWaits, RolloutWaits},
	} {
		d := &Deployment{Gate: tc.gate, TaskGroups: map[string]*DeploymentState{}}
		if tc.state != nil {
			d.TaskGroups["web"] = tc.state
		}
		for status, want := range map[string]GroupRollout{
			DeploymentStatusRunning: tc.runs, DeploymentStatusFailed: tc.failed, DeploymentStatusCancelled: tc.canceled,
		} {
			d.Status = status
			must.Eq(t, want, d.Rollout("web"), must.Sprint(tc.name, status))
			must.Eq(t, want == RolloutServes, d.Serves("web"), must.Sprint(tc.name, status))
		}
	}
}

// The newest version that an allocation has tells which one serves a group, but not that of a
// canary, one that is known to wait or to have failed, or one of a job that was registered again.
func TestPlacedVersions(t *testing.T) {
	ci.Parallel(t)
	version := func(v uint64) *Job {
		job := testJob()
		job.ID, job.CreateIndex, job.Version = "job", 10, v
		return job
	}
	alloc := func(group string, v uint64, change ...func(*Allocation)) *Allocation {
		a := &Allocation{TaskGroup: group, Job: version(v)}
		for _, c := range change {
			c(a)
		}
		return a
	}
	canary := func(a *Allocation) { a.DeploymentStatus = &AllocDeploymentStatus{Canary: true} }
	purged := func(a *Allocation) { a.Job.CreateIndex = 9 }
	stopped := func(a *Allocation) { a.DesiredStatus, a.ClientStatus = AllocDesiredStatusStop, AllocClientStatusLost }
	deployment := func(v uint64, state *DeploymentState, gate *DeploymentGate) *Deployment {
		return &Deployment{JobCreateIndex: 10, JobVersion: v, Gate: gate, TaskGroups: map[string]*DeploymentState{"web": state}}
	}
	failed := func(d *Deployment) *Deployment {
		d.Status = DeploymentStatusFailed
		return d
	}
	waits, promoted := &DeploymentState{DesiredCanaries: 1}, &DeploymentState{DesiredCanaries: 1, Promoted: true}

	for _, tc := range []struct {
		name        string
		allocs      []*Allocation
		deployments []*Deployment
		want        map[string]uint64
	}{
		{"nothing ran", nil, nil, map[string]uint64{}},
		{"the newest of each group", []*Allocation{alloc("web", 0), alloc("web", 2), alloc("web", 1), alloc("db", 1)}, nil, map[string]uint64{"web": 2, "db": 1}},
		{"version 0", []*Allocation{alloc("web", 0)}, nil, map[string]uint64{"web": 0}},
		{"one that was lost tells it too", []*Allocation{alloc("web", 1), alloc("web", 2, stopped)}, nil, map[string]uint64{"web": 2}},
		{"not the current one", []*Allocation{alloc("web", 5), alloc("web", 1)}, nil, map[string]uint64{"web": 1}},
		{"not a canary", []*Allocation{alloc("web", 3, canary), alloc("web", 1)}, nil, map[string]uint64{"web": 1}},
		{"not of a purged job", []*Allocation{alloc("web", 3, purged)}, nil, map[string]uint64{}},
		{"its canaries wait", []*Allocation{alloc("web", 3), alloc("web", 1)}, []*Deployment{deployment(3, waits, nil)}, map[string]uint64{"web": 1}},
		{"its canaries are promoted", []*Allocation{alloc("web", 3), alloc("web", 1)}, []*Deployment{deployment(3, promoted, nil)}, map[string]uint64{"web": 3}},
		{"promoted, and scaled since", []*Allocation{alloc("web", 3)}, []*Deployment{deployment(3, waits, nil), deployment(3, promoted, nil)}, map[string]uint64{"web": 3}},
		{"its deployment does not have the group", []*Allocation{alloc("db", 3)}, []*Deployment{deployment(3, waits, nil)}, map[string]uint64{"db": 3}},
		{"its rollout failed", []*Allocation{alloc("web", 3), alloc("web", 1)}, []*Deployment{failed(deployment(3, &DeploymentState{}, nil))}, map[string]uint64{"web": 1}},
		{"promoted, then failed", []*Allocation{alloc("web", 3), alloc("web", 1)}, []*Deployment{failed(deployment(3, promoted, nil))}, map[string]uint64{"web": 1}},
		{"a later deployment of it failed", []*Allocation{alloc("web", 3), alloc("web", 1)}, []*Deployment{deployment(3, promoted, nil), failed(deployment(3, promoted, nil))}, map[string]uint64{"web": 3}},
		{"it was rejected", []*Allocation{alloc("db", 3), alloc("db", 1)}, []*Deployment{deployment(3, promoted, &DeploymentGate{Decision: DeploymentGateRejected})}, map[string]uint64{"db": 1}},
		{"it was approved", []*Allocation{alloc("web", 3)}, []*Deployment{deployment(3, promoted, &DeploymentGate{Decision: DeploymentGateApproved})}, map[string]uint64{"web": 3}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := map[string]uint64{}
			for group, job := range PlacedVersions(version(5), tc.deployments, tc.allocs) {
				got[group] = job.Version
			}
			must.Eq(t, tc.want, got)
		})
	}
}
