// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package structs

import (
	"errors"
	"testing"

	"github.com/bacanoo-io/norca/norca/ci"
	"github.com/bacanoo-io/norca/norca/helper/pointer"
	"github.com/bacanoo-io/norca/norca/helper/uuid"
	"github.com/shoenig/test/must"
)

func TestDisruptionBudget_Validate(t *testing.T) {
	ci.Parallel(t)

	cases := []struct {
		name   string
		budget DisruptionBudget
		err    string
	}{
		{"min count", DisruptionBudget{MinHealthy: "4"}, ""},
		{"min percent", DisruptionBudget{MinHealthy: "50%"}, ""},
		{"max zero", DisruptionBudget{MaxUnavailable: "0"}, ""},
		{"max percent", DisruptionBudget{MaxUnavailable: "100%"}, ""},
		{"empty", DisruptionBudget{}, "must set min_healthy or max_unavailable"},
		{"both", DisruptionBudget{MinHealthy: "1", MaxUnavailable: "1"}, "cannot set both"},
		{"negative", DisruptionBudget{MinHealthy: "-1"}, "must not be negative"},
		{"over 100%", DisruptionBudget{MaxUnavailable: "101%"}, "must not exceed 100%"},
		{"garbage", DisruptionBudget{MinHealthy: "half"}, "not a count or a percentage"},
		{"fraction", DisruptionBudget{MinHealthy: "1.5"}, "not a count or a percentage"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			err := tc.budget.Validate()
			if tc.err == "" {
				must.NoError(t, err)
			} else {
				must.ErrorContains(t, err, tc.err)
			}
		})
	}
}

func TestDisruptionBudget_RequiredHealthy(t *testing.T) {
	ci.Parallel(t)

	cases := []struct {
		budget DisruptionBudget
		count  int
		exp    int
	}{
		{DisruptionBudget{MinHealthy: "4"}, 6, 4},
		{DisruptionBudget{MinHealthy: "8"}, 6, 8},
		{DisruptionBudget{MinHealthy: "50%"}, 5, 3}, // rounded up
		{DisruptionBudget{MinHealthy: "100%"}, 6, 6},
		{DisruptionBudget{MaxUnavailable: "2"}, 6, 4},
		{DisruptionBudget{MaxUnavailable: "10"}, 6, 0},
		{DisruptionBudget{MaxUnavailable: "25%"}, 6, 4}, // 1.5 rounded up to 2
		{DisruptionBudget{MaxUnavailable: "25%"}, 2, 1}, // 0.5 rounded up to 1
		{DisruptionBudget{MaxUnavailable: "0%"}, 6, 6},
	}
	for _, tc := range cases {
		must.Eq(t, tc.exp, tc.budget.RequiredHealthy(tc.count), must.Sprintf("%s count=%d", tc.budget.String(), tc.count))
	}
}

func TestTaskGroup_Validate_Disruption(t *testing.T) {
	ci.Parallel(t)

	tg := &TaskGroup{Disruption: &DisruptionBudget{MinHealthy: "1"}}

	must.NoError(t, tg.validateDisruption(&Job{Type: JobTypeService}))
	must.ErrorContains(t, tg.validateDisruption(&Job{Type: JobTypeBatch}), "does not allow disruption block")
	must.ErrorContains(t, tg.validateDisruption(&Job{Type: JobTypeSystem}), "does not allow disruption block")

	tg.Disruption.MaxUnavailable = "1"
	must.ErrorContains(t, tg.validateDisruption(&Job{Type: JobTypeService}), "cannot set both")
}

func TestTaskGroup_Disruption_CopyDiff(t *testing.T) {
	ci.Parallel(t)

	tg := &TaskGroup{Name: "web", Disruption: &DisruptionBudget{MinHealthy: "4"}}
	c := tg.Copy()
	c.Disruption.MinHealthy = "3"
	must.Eq(t, "4", tg.Disruption.MinHealthy)

	diff, err := tg.Diff(c, false)
	must.NoError(t, err)
	must.Eq(t, DiffTypeEdited, diff.Type)
	must.Len(t, 1, diff.Objects)
	must.Eq(t, "Disruption", diff.Objects[0].Name)
	must.Eq(t, "MinHealthy", diff.Objects[0].Fields[0].Name)
	must.Eq(t, "4", diff.Objects[0].Fields[0].Old)
	must.Eq(t, "3", diff.Objects[0].Fields[0].New)

	c.Disruption = nil
	diff, err = tg.Diff(c, false)
	must.NoError(t, err)
	must.Eq(t, DiffTypeDeleted, diff.Objects[0].Type)
}

func disruptionTestAlloc(tg string, healthy bool) *Allocation {
	return &Allocation{
		ID:            uuid.Generate(),
		TaskGroup:     tg,
		DesiredStatus: AllocDesiredStatusRun,
		ClientStatus:  AllocClientStatusRunning,
		DeploymentStatus: &AllocDeploymentStatus{
			Healthy: pointer.Of(healthy),
		},
	}
}

func TestAllocation_HealthyForDisruption(t *testing.T) {
	ci.Parallel(t)

	a := disruptionTestAlloc("web", true)
	must.True(t, a.HealthyForDisruption())

	b := a.Copy()
	b.DeploymentStatus.Healthy = nil
	must.False(t, b.HealthyForDisruption())

	b = a.Copy()
	b.ClientStatus = AllocClientStatusPending
	must.False(t, b.HealthyForDisruption())

	b = a.Copy()
	b.DesiredStatus = AllocDesiredStatusStop
	must.False(t, b.HealthyForDisruption())

	b = a.Copy()
	b.DesiredTransition.Migrate = pointer.Of(true)
	must.False(t, b.HealthyForDisruption(), must.Sprint("an alloc marked for migration is a pending disruption"))

	b = a.Copy()
	b.DeploymentStatus.Canary = true
	must.False(t, b.HealthyForDisruption(), must.Sprint("a canary is not part of the count"))
}

func TestNewDisruptionStatus(t *testing.T) {
	ci.Parallel(t)

	tg := &TaskGroup{Name: "web", Count: 6, Disruption: &DisruptionBudget{MinHealthy: "4"}}
	must.Nil(t, NewDisruptionStatus(&TaskGroup{Name: "web", Count: 6}, nil, nil, nil))

	var allocs []*Allocation
	for i := 0; i < 5; i++ {
		allocs = append(allocs, disruptionTestAlloc("web", true))
	}
	allocs = append(allocs, disruptionTestAlloc("web", false))
	// allocs of other groups are ignored
	allocs = append(allocs, disruptionTestAlloc("other", true))

	s := NewDisruptionStatus(tg, allocs, nil, nil)
	must.Eq(t, &DisruptionStatus{
		TaskGroup:          "web",
		MinHealthy:         "4",
		DesiredCount:       6,
		RequiredHealthy:    4,
		Healthy:            5,
		DisruptionsAllowed: 1,
	}, s)

	// The unhealthy alloc comes first, then one healthy alloc
	got := s.Disruptable(allocs[:6])
	must.Len(t, 2, got)
	must.Eq(t, allocs[5].ID, got[0].ID)
	must.Eq(t, allocs[0].ID, got[1].ID)

	// With healthy below the requirement nothing may be disrupted, not even
	// unhealthy allocations
	allocs[0].DeploymentStatus.Healthy = pointer.Of(false)
	allocs[1].DeploymentStatus.Healthy = pointer.Of(false)
	s = NewDisruptionStatus(tg, allocs, nil, nil)
	must.Eq(t, 3, s.Healthy)
	must.Eq(t, 0, s.DisruptionsAllowed)
	must.SliceEmpty(t, s.Disruptable(allocs[:6]))
	must.True(t, errors.Is(s.Error(), ErrDisruptionBudgetExceeded))
}

func TestNewDisruptionStatus_DeploymentReserve(t *testing.T) {
	ci.Parallel(t)

	// The group runs 6 allocations, the first ones of the older version.
	for _, c := range []struct {
		name       string
		older      int
		change     func(d *Deployment, allocs []*Allocation)
		reserved   int
		disruption int
	}{
		{"between two steps", 4, nil, 2, 1},
		{"a step in flight", 4, func(_ *Deployment, allocs []*Allocation) {
			allocs[4].DeploymentStatus.Healthy, allocs[5].DeploymentStatus.Healthy = nil, nil
		}, 0, 1},
		{"one in flight", 4, func(_ *Deployment, allocs []*Allocation) { allocs[5].DeploymentStatus.Healthy = nil }, 1, 1},
		{"one is left", 1, nil, 1, 2},
		{"nothing is left", 0, nil, 0, 3},
		{"what is left moves already", 1, func(_ *Deployment, allocs []*Allocation) {
			allocs[0].DesiredTransition.Migrate = pointer.Of(true)
		}, 0, 2},
		{"what is left is not healthy", 1, func(_ *Deployment, allocs []*Allocation) {
			allocs[0].DeploymentStatus.Healthy = pointer.Of(false)
		}, 0, 2},
		{"replacements of moved ones were placed too", 2, func(d *Deployment, _ []*Allocation) {
			d.TaskGroups["web"].PlacedAllocs, d.TaskGroups["web"].HealthyAllocs = 9, 9
		}, 2, 1},
		{"a placed one was lost before it had a health", 4, func(d *Deployment, _ []*Allocation) {
			d.TaskGroups["web"].PlacedAllocs = 4
		}, 2, 1},
		{"canaries wait for the promotion", 6, func(d *Deployment, _ []*Allocation) {
			d.TaskGroups["web"].DesiredCanaries = 1
		}, 0, 3},
		{"promoted", 5, func(d *Deployment, _ []*Allocation) {
			d.TaskGroups["web"].DesiredCanaries, d.TaskGroups["web"].Promoted = 1, true
		}, 2, 1},
		{"paused", 4, func(d *Deployment, _ []*Allocation) { d.Status = DeploymentStatusPaused }, 0, 3},
		{"successful", 4, func(d *Deployment, _ []*Allocation) { d.Status = DeploymentStatusSuccessful }, 0, 3},
		{"failed", 4, func(d *Deployment, _ []*Allocation) { d.Status = DeploymentStatusFailed }, 0, 3},
	} {
		t.Run(c.name, func(t *testing.T) {
			tg := &TaskGroup{
				Name:       "web",
				Count:      6,
				Disruption: &DisruptionBudget{MinHealthy: "3"},
				Update:     &UpdateStrategy{MaxParallel: 2},
			}
			d := &Deployment{
				ID:         "d",
				JobVersion: 1,
				Status:     DeploymentStatusRunning,
				TaskGroups: map[string]*DeploymentState{
					"web": {DesiredTotal: 6, PlacedAllocs: 6 - c.older, HealthyAllocs: 6 - c.older},
				},
			}
			var allocs []*Allocation
			for i := range 6 {
				a := disruptionTestAlloc("web", true)
				a.Job = &Job{Version: 0}
				if i >= c.older {
					a.Job, a.DeploymentID = &Job{Version: 1}, d.ID
				}
				allocs = append(allocs, a)
			}
			if c.change != nil {
				c.change(d, allocs)
			}
			s := NewDisruptionStatus(tg, allocs, d, nil)
			must.Eq(t, c.reserved, s.DeploymentReserved)
			must.Eq(t, c.disruption, s.DisruptionsAllowed)
		})
	}
}

// TestNewDisruptionStatus_Starting tests the room for the first step of a deployment that
// does not exist yet, and when it is kept.
func TestNewDisruptionStatus_Starting(t *testing.T) {
	ci.Parallel(t)
	open := func(e *Evaluation) {}
	for name, c := range map[string]struct {
		change   func(job *Job, d *Deployment)
		eval     func(e *Evaluation)
		reserved int
	}{
		"open evaluation":     {eval: open, reserved: 2},
		"no evaluation":       {},
		"complete evaluation": {eval: func(e *Evaluation) { e.Status = EvalStatusComplete }},
		"blocked evaluation":  {eval: func(e *Evaluation) { e.Status = EvalStatusBlocked }},
		"of another job":      {eval: func(e *Evaluation) { e.JobID = "web-2" }},
		"has its deployment":  {eval: open, change: func(_ *Job, d *Deployment) { d.JobVersion = 1 }},
		"canaries first":      {eval: open, change: func(j *Job, _ *Deployment) { j.TaskGroups[0].Update.Canary = 1 }},
		"no rolling update":   {eval: open, change: func(j *Job, _ *Deployment) { j.TaskGroups[0].Update = nil }},
		"group removed":       {eval: open, change: func(j *Job, _ *Deployment) { j.TaskGroups[0].Name = "other" }},
		"stopped":             {eval: open, change: func(j *Job, _ *Deployment) { j.Stop = true }},
		"approval gate":       {eval: open, change: func(j *Job, _ *Deployment) { j.Gated = true }},
		"nothing older":       {eval: open, change: func(j *Job, d *Deployment) { j.Version, d.JobVersion = 0, 9 }},
		"larger max_parallel": {eval: open, change: func(j *Job, _ *Deployment) { j.TaskGroups[0].Update.MaxParallel = 9 }, reserved: 6},
	} {
		t.Run(name, func(t *testing.T) {
			tg := &TaskGroup{Name: "web", Count: 6, Disruption: &DisruptionBudget{MinHealthy: "3"}, Update: &UpdateStrategy{MaxParallel: 2}}
			job := &Job{Namespace: "default", ID: "web", Type: JobTypeService, Version: 1, TaskGroups: []*TaskGroup{tg.Copy()}}
			d := &Deployment{ID: "d", Status: DeploymentStatusSuccessful}
			var allocs []*Allocation
			for range 6 {
				a := disruptionTestAlloc("web", true)
				a.Job = &Job{Version: 0}
				allocs = append(allocs, a)
			}
			var evals []*Evaluation
			if c.eval != nil {
				e := &Evaluation{Namespace: "default", JobID: "web", Status: EvalStatusPending}
				c.eval(e)
				evals = append(evals, e)
			}
			if c.change != nil {
				c.change(job, d)
			}
			var starting *Job
			if job.StartsDeployment(d, evals) {
				starting = job
			}
			s := NewDisruptionStatus(tg, allocs, d, starting)
			must.Eq(t, c.reserved, s.DeploymentReserved)
			must.Eq(t, max(0, 3-c.reserved), s.DisruptionsAllowed)
		})
	}
}

// TestDisruption_MsgpackRoundTrip asserts the generated codec carries the new
// fields.
func TestDisruption_MsgpackRoundTrip(t *testing.T) {
	ci.Parallel(t)

	tg := &TaskGroup{Name: "web", Disruption: &DisruptionBudget{MaxUnavailable: "25%"}}
	buf, err := Encode(JobRegisterRequestType, tg)
	must.NoError(t, err)
	var out TaskGroup
	must.NoError(t, Decode(buf[1:], &out))
	must.Eq(t, tg.Disruption, out.Disruption)

	move := &AllocMoveTarget{NodeID: "n", Datacenter: "d", JobCreateIndex: 1, JobModifyIndex: 2, JobVersion: 3}
	req := &AllocEvictRequest{AllocID: "a", NoShutdownDelay: true, Eval: &Evaluation{ID: "e"}, Move: move}
	buf, err = Encode(AllocEvictRequestType, req)
	must.NoError(t, err)
	must.Eq(t, byte(AllocEvictRequestType), buf[0])
	var outReq AllocEvictRequest
	must.NoError(t, Decode(buf[1:], &outReq))
	must.Eq(t, "a", outReq.AllocID)
	must.True(t, outReq.NoShutdownDelay)
	must.Eq(t, "e", outReq.Eval.ID)
	must.Eq(t, move, outReq.Move)
}
