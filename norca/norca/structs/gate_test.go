// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package structs

import (
	"slices"
	"testing"

	"github.com/bacanoo-io/norca/norca/ci"
	"github.com/bacanoo-io/norca/norca/helper/pointer"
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

// After a failed rollout the counts are those of the version that serves, as the places are.
func TestRunningVersion_FailedRollout(t *testing.T) {
	ci.Parallel(t)
	const create = 10
	version := func(v uint64, count int) *Job {
		return &Job{ID: "web", CreateIndex: create, Version: v, TaskGroups: []*TaskGroup{
			{Name: "web", Count: count, Update: &UpdateStrategy{MaxParallel: 1}}, {Name: "other", Count: 9}}}
	}
	deployment := func(v uint64, status string, change ...func(*DeploymentState)) *Deployment {
		s := &DeploymentState{}
		for _, f := range change {
			f(s)
		}
		return &Deployment{JobCreateIndex: create, JobVersion: v, CreateIndex: 100 + v, Status: status, TaskGroups: map[string]*DeploymentState{"web": s}}
	}
	promoted := func(s *DeploymentState) { s.DesiredCanaries, s.Promoted = 1, true }
	const failed, successful = DeploymentStatusFailed, DeploymentStatusSuccessful
	again := deployment(1, failed)
	again.CreateIndex = 200
	stable := version(1, 8)
	stable.Stable = true

	for _, c := range []struct {
		name        string
		job         *Job
		before      []*Job
		deployments []*Deployment
		count       int
	}{
		{"failed", version(1, 8), []*Job{version(0, 4)}, []*Deployment{deployment(0, successful), deployment(1, failed)}, 4},
		{"failed after the promotion", version(1, 8), []*Job{version(0, 4)}, []*Deployment{deployment(0, successful), deployment(1, failed, promoted)}, 4},
		{"the deployment of the version before is gone", version(1, 8), []*Job{version(0, 4)}, []*Deployment{deployment(1, failed)}, 4},
		{"the version before was replaced", version(1, 8), []*Job{version(0, 4)}, []*Deployment{deployment(0, DeploymentStatusCancelled), deployment(1, failed)}, 4},
		{"two failed", version(2, 8), []*Job{version(1, 6), version(0, 4)}, []*Deployment{deployment(0, successful), deployment(1, failed), deployment(2, failed)}, 4},
		{"scaled up since", version(1, 8), []*Job{version(0, 4)}, []*Deployment{deployment(1, failed, func(s *DeploymentState) { s.ScaleAdded = 1 })}, 5},
		{"a lower count", version(1, 2), []*Job{version(0, 4)}, []*Deployment{deployment(1, failed)}, 2},
		{"runs", version(1, 8), []*Job{version(0, 4)}, []*Deployment{deployment(1, DeploymentStatusRunning)}, 8},
		{"cancelled", version(1, 8), []*Job{version(0, 4)}, []*Deployment{deployment(1, DeploymentStatusCancelled)}, 8},
		{"served by a deployment before", version(1, 8), []*Job{version(0, 4)}, []*Deployment{deployment(1, successful), again}, 8},
		{"served, and that deployment is gone", stable, []*Job{version(0, 4)}, []*Deployment{again}, 8},
		{"the first version", version(0, 8), nil, []*Deployment{deployment(0, failed)}, 8},
		{"no version is known to have served", version(1, 8), []*Job{version(0, 4)}, []*Deployment{deployment(0, failed), deployment(1, failed)}, 8},
	} {
		t.Run(c.name, func(t *testing.T) {
			got := RunningVersion(c.job, append([]*Job{c.job}, c.before...), c.deployments, nil)
			must.Eq(t, c.job.Version, got.Version)
			must.Eq(t, c.count, got.TaskGroups[0].Count)
			must.Eq(t, 9, got.TaskGroups[1].Count)
			must.True(t, c.job.RunsOlderGroups())
		})
	}
}

// What the failed version added and what works counts too: the group has these places, and one of
// them that is on its way elsewhere is missing.
func TestRunningVersion_FailedRolloutPlaces(t *testing.T) {
	ci.Parallel(t)
	version := func(v uint64, count int) *Job {
		return &Job{ID: "web", Version: v, TaskGroups: []*TaskGroup{{Name: "web", Count: count, Update: &UpdateStrategy{MaxParallel: 1}}}}
	}
	v0, v1 := version(0, 3), version(1, 10)
	allocs := func(n int, job *Job, change func(*Allocation)) []*Allocation {
		var out []*Allocation
		for range n {
			a := &Allocation{Job: job, TaskGroup: "web", DesiredStatus: AllocDesiredStatusRun, ClientStatus: AllocClientStatusRunning,
				DeploymentStatus: &AllocDeploymentStatus{Healthy: pointer.Of(true)}}
			change(a)
			out = append(out, a)
		}
		return out
	}
	works := func(*Allocation) {}
	unhealthy := func(a *Allocation) { a.DeploymentStatus.Healthy = pointer.Of(false) }
	starts := func(a *Allocation) { a.DeploymentStatus = nil }
	stopped := func(a *Allocation) { a.DesiredStatus = AllocDesiredStatusStop }
	otherGroup := func(a *Allocation) { a.TaskGroup = "other" }
	for _, c := range []struct {
		name   string
		allocs []*Allocation
		count  int
	}{
		{"the new ones do not work", slices.Concat(allocs(3, v0, works), allocs(4, v1, unhealthy)), 3},
		{"some of them work", slices.Concat(allocs(3, v0, works), allocs(4, v1, works), allocs(1, v1, unhealthy)), 7},
		{"one starts elsewhere", slices.Concat(allocs(2, v0, works), allocs(1, v0, starts), allocs(4, v1, works)), 7},
		{"an old one is unhealthy", slices.Concat(allocs(2, v0, works), allocs(1, v0, unhealthy), allocs(1, v1, works)), 4},
		{"fewer than the version before", allocs(1, v0, works), 3},
		{"stopped ones and another group", slices.Concat(allocs(3, v0, works), allocs(4, v1, stopped), allocs(4, v1, otherGroup)), 3},
		{"all places", slices.Concat(allocs(3, v0, works), allocs(7, v1, works)), 10},
	} {
		t.Run(c.name, func(t *testing.T) {
			d := &Deployment{JobVersion: 1, Status: DeploymentStatusFailed, TaskGroups: map[string]*DeploymentState{"web": {}}}
			got := RunningVersion(v1, []*Job{v1, v0}, []*Deployment{d}, c.allocs)
			must.Eq(t, c.count, got.TaskGroups[0].Count)
		})
	}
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
