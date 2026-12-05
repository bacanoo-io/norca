// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package deploymentwatcher

import (
	"fmt"
	"slices"
	"testing"
	"time"

	"github.com/bacanoo-io/norca/norca/ci"
	"github.com/bacanoo-io/norca/norca/norca/mock"
	"github.com/bacanoo-io/norca/norca/norca/structs"
	"github.com/bacanoo-io/norca/norca/testutil"
	"github.com/shoenig/test/must"
	mocker "github.com/stretchr/testify/mock"
)

// gateJobVersions stores versions 0..n-1 of a gated job (each a spec
// change), marks the versions in stable as stable while they are current,
// and returns the current version. Only the current version carries the
// mark: the versions before it were approved.
func gateJobVersions(t *testing.T, m *mockBackend, n int, stable ...uint64) *structs.Job {
	t.Helper()
	j := mock.Job()
	j.Gate = &structs.JobGate{Approval: true}
	for i := range n {
		v := j.Copy()
		v.Meta = map[string]string{"version": fmt.Sprint(i)}
		v.Gated = i == n-1
		must.NoError(t, m.state.UpsertJob(structs.MsgTypeTestSetup, m.nextIndex(), nil, v))
		if slices.Contains(stable, uint64(i)) {
			must.NoError(t, m.state.UpdateJobStability(m.nextIndex(), j.Namespace, j.ID, uint64(i), true))
		}
	}
	cur, err := m.state.JobByID(nil, j.Namespace, j.ID)
	must.NoError(t, err)
	must.Eq(t, uint64(n-1), cur.Version)
	return cur
}

// gatedDeployment stores a deployment of the current version of job that
// waits for approval.
func gatedDeployment(t *testing.T, m *mockBackend, job *structs.Job) *structs.Deployment {
	t.Helper()
	d := structs.NewDeployment(job, 50)
	d.Status = structs.DeploymentStatusPending
	d.StatusDescription = structs.DeploymentStatusDescriptionWaitingForApproval
	d.Gate = &structs.DeploymentGate{WaitingSince: time.Now().UnixNano()}
	d.TaskGroups["web"] = &structs.DeploymentState{DesiredTotal: 10, ProgressDeadline: 10 * time.Minute}
	must.NoError(t, m.state.UpsertDeployment(m.nextIndex(), d))
	return d
}

// TestWatcher_RunDeployment_Gate checks the approval: a deployment that
// waits for approval moves to running with the decision recorded and an
// evaluation; a second call is a no-op; a deployment without a gate and a
// finished one are refused.
func TestWatcher_RunDeployment_Gate(t *testing.T) {
	ci.Parallel(t)
	w, m := defaultTestDeploymentWatcher(t)
	m.On("UpdateDeploymentStatus", mocker.Anything).Return(nil)

	job := gateJobVersions(t, m, 1)
	d := gatedDeployment(t, m, job)

	ungated := structs.NewDeployment(job, 50)
	ungated.Status = structs.DeploymentStatusPending
	must.NoError(t, m.state.UpsertDeployment(m.nextIndex(), ungated))

	w.SetEnabled(true, m.state)
	t.Cleanup(func() { w.SetEnabled(false, nil) })

	var resp structs.DeploymentUpdateResponse
	err := w.RunDeployment(&structs.DeploymentRunRequest{DeploymentID: ungated.ID}, "accessor", &resp)
	must.ErrorContains(t, err, "has no approval gate")

	before := time.Now().UnixNano()
	must.NoError(t, w.RunDeployment(&structs.DeploymentRunRequest{DeploymentID: d.ID}, "accessor", &resp))
	must.NotEq(t, "", resp.EvalID)

	cur, err := m.state.DeploymentByID(nil, d.ID)
	must.NoError(t, err)
	must.Eq(t, structs.DeploymentStatusRunning, cur.Status)
	must.Eq(t, structs.DeploymentStatusDescriptionRunning, cur.StatusDescription)
	must.Eq(t, structs.DeploymentGateApproved, cur.Gate.Decision)
	must.Eq(t, "accessor", cur.Gate.DecidedBy)
	must.GreaterEq(t, before, cur.Gate.DecidedAt)
	must.Eq(t, d.Gate.WaitingSince, cur.Gate.WaitingSince)
	eval, err := m.state.EvalByID(nil, resp.EvalID)
	must.NoError(t, err)
	must.NotNil(t, eval)
	must.Eq(t, d.ID, eval.DeploymentID)

	// Again: a no-op without an evaluation.
	var again structs.DeploymentUpdateResponse
	must.NoError(t, w.RunDeployment(&structs.DeploymentRunRequest{DeploymentID: d.ID}, "other", &again))
	must.Eq(t, "", again.EvalID)
	cur2, err := m.state.DeploymentByID(nil, d.ID)
	must.NoError(t, err)
	must.Eq(t, cur.ModifyIndex, cur2.ModifyIndex)
	must.Eq(t, "accessor", cur2.Gate.DecidedBy)

	// A finished gated deployment is refused.
	must.NoError(t, m.state.UpdateDeploymentStatus(structs.MsgTypeTestSetup, m.nextIndex(), &structs.DeploymentStatusUpdateRequest{
		DeploymentUpdate: &structs.DeploymentStatusUpdate{DeploymentID: d.ID, Status: structs.DeploymentStatusSuccessful},
	}))
	err = w.RunDeployment(&structs.DeploymentRunRequest{DeploymentID: d.ID}, "accessor", &resp)
	must.Error(t, err)
}

// TestWatcher_RejectDeployment_Targets checks where a rejection returns the
// job to: the latest stable version older than the rejected one, else the
// version before it; a rejected first version stops the job. The version it
// returns to carries no mark, and the deployment records the decision.
func TestWatcher_RejectDeployment_Targets(t *testing.T) {
	ci.Parallel(t)

	cases := []struct {
		name     string
		versions int
		stable   []uint64
		want     uint64 // the version whose spec the job returns to
		stopped  bool
	}{
		{name: "stable predecessor", versions: 3, stable: []uint64{0}, want: 0},
		{name: "plain predecessor", versions: 3, want: 1},
		{name: "first version", versions: 1, stopped: true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			w, m := defaultTestDeploymentWatcher(t)
			m.On("UpdateDeploymentStatus", mocker.Anything).Return(nil)

			job := gateJobVersions(t, m, tc.versions, tc.stable...)
			d := gatedDeployment(t, m, job)

			w.SetEnabled(true, m.state)
			t.Cleanup(func() { w.SetEnabled(false, nil) })

			var resp structs.DeploymentUpdateResponse
			must.NoError(t, w.FailDeployment(&structs.DeploymentFailRequest{DeploymentID: d.ID}, "accessor", &resp))
			must.NotEq(t, "", resp.EvalID)

			cur, err := m.state.DeploymentByID(nil, d.ID)
			must.NoError(t, err)
			must.Eq(t, structs.DeploymentStatusFailed, cur.Status)
			must.Eq(t, structs.DeploymentStatusDescriptionRejected, cur.StatusDescription)
			must.Eq(t, structs.DeploymentGateRejected, cur.Gate.Decision)
			must.Eq(t, "accessor", cur.Gate.DecidedBy)
			must.Positive(t, cur.Gate.DecidedAt)

			after, err := m.state.JobByID(nil, job.Namespace, job.ID)
			must.NoError(t, err)
			must.Eq(t, job.Version+1, after.Version, must.Sprint("the job returns as a new version"))
			must.False(t, after.Gated)
			if tc.stopped {
				must.True(t, after.Stop)
				must.Nil(t, resp.RevertedJobVersion)
				return
			}
			must.False(t, after.Stop)
			must.Eq(t, fmt.Sprint(tc.want), after.Meta["version"])
			must.NotNil(t, resp.RevertedJobVersion)
			must.Eq(t, tc.want, *resp.RevertedJobVersion)
		})
	}
}

// TestWatcher_RejectDeployment_Raced checks that a decision applies only to
// a deployment that still waits for approval: a rejection after an
// approval fails in the state store.
func TestWatcher_RejectDeployment_Raced(t *testing.T) {
	ci.Parallel(t)
	_, m := defaultTestDeploymentWatcher(t)

	job := gateJobVersions(t, m, 2)
	d := gatedDeployment(t, m, job)
	approve := &structs.DeploymentStatusUpdate{
		DeploymentID: d.ID, Status: structs.DeploymentStatusRunning,
		Gate: &structs.DeploymentGate{WaitingSince: d.Gate.WaitingSince, Decision: structs.DeploymentGateApproved},
	}
	must.NoError(t, m.state.UpdateDeploymentStatus(structs.MsgTypeTestSetup, m.nextIndex(),
		&structs.DeploymentStatusUpdateRequest{DeploymentUpdate: approve}))

	reject := &structs.DeploymentStatusUpdate{
		DeploymentID: d.ID, Status: structs.DeploymentStatusFailed,
		Gate: &structs.DeploymentGate{WaitingSince: d.Gate.WaitingSince, Decision: structs.DeploymentGateRejected},
	}
	err := m.state.UpdateDeploymentStatus(structs.MsgTypeTestSetup, m.nextIndex(),
		&structs.DeploymentStatusUpdateRequest{DeploymentUpdate: reject})
	must.ErrorContains(t, err, "no longer waits for approval")
}

// TestWatcher_GatedDeployment_NoProgressDeadline checks that the progress
// deadline does not run while a deployment waits for approval.
func TestWatcher_GatedDeployment_NoProgressDeadline(t *testing.T) {
	ci.Parallel(t)
	w, m := testDeploymentWatcher(t, 1000.0, 1*time.Millisecond)
	m.On("UpdateDeploymentStatus", mocker.Anything).Return(nil).Maybe()

	job := gateJobVersions(t, m, 2)
	d := structs.NewDeployment(job, 50)
	d.Status = structs.DeploymentStatusPending
	d.Gate = &structs.DeploymentGate{WaitingSince: time.Now().UnixNano()}
	d.TaskGroups["web"] = &structs.DeploymentState{
		DesiredTotal:      10,
		ProgressDeadline:  50 * time.Millisecond,
		RequireProgressBy: time.Now().Add(50 * time.Millisecond),
	}
	must.NoError(t, m.state.UpsertDeployment(m.nextIndex(), d))

	w.SetEnabled(true, m.state)
	t.Cleanup(func() { w.SetEnabled(false, nil) })
	testutil.WaitForResult(func() (bool, error) { return watchersCount(w) == 1, nil },
		func(error) { t.Fatal("the deployment is not watched") })

	time.Sleep(500 * time.Millisecond)
	cur, err := m.state.DeploymentByID(nil, d.ID)
	must.NoError(t, err)
	must.Eq(t, structs.DeploymentStatusPending, cur.Status)
	m.AssertNotCalled(t, "UpdateDeploymentStatus", mocker.Anything)
}

// TestWatcher_GatedDeployment_LeaderChange checks that a deployment that
// waits for approval is left alone when the watcher starts again, as on a
// new leader, and can be approved afterwards.
func TestWatcher_GatedDeployment_LeaderChange(t *testing.T) {
	ci.Parallel(t)
	w, m := defaultTestDeploymentWatcher(t)
	m.On("UpdateDeploymentStatus", mocker.Anything).Return(nil)

	job := gateJobVersions(t, m, 2)
	d := gatedDeployment(t, m, job)

	w.SetEnabled(true, m.state)
	testutil.WaitForResult(func() (bool, error) { return watchersCount(w) == 1, nil },
		func(error) { t.Fatal("the deployment is not watched") })
	w.SetEnabled(false, nil)
	w.SetEnabled(true, m.state)
	t.Cleanup(func() { w.SetEnabled(false, nil) })
	testutil.WaitForResult(func() (bool, error) { return watchersCount(w) == 1, nil },
		func(error) { t.Fatal("the deployment is not watched again") })

	cur, err := m.state.DeploymentByID(nil, d.ID)
	must.NoError(t, err)
	must.Eq(t, structs.DeploymentStatusPending, cur.Status)
	must.Eq(t, "", cur.Gate.Decision)
	m.AssertNotCalled(t, "UpdateDeploymentStatus", mocker.Anything)

	var resp structs.DeploymentUpdateResponse
	must.NoError(t, w.RunDeployment(&structs.DeploymentRunRequest{DeploymentID: d.ID}, "", &resp))
	cur, err = m.state.DeploymentByID(nil, d.ID)
	must.NoError(t, err)
	must.Eq(t, structs.DeploymentStatusRunning, cur.Status)
}

// TestWatcher_AutoRevert_NotGated checks that the version an automatic
// revert brings back carries no mark, although the stable version it is
// made from was gated and still has the gate in its spec.
func TestWatcher_AutoRevert_NotGated(t *testing.T) {
	ci.Parallel(t)
	w, m := defaultTestDeploymentWatcher(t)
	m.On("UpdateDeploymentStatus", mocker.Anything).Return(nil)

	job := gateJobVersions(t, m, 2, 0)
	d := structs.NewDeployment(job, 50)
	d.Gate = &structs.DeploymentGate{WaitingSince: time.Now().UnixNano(), Decision: structs.DeploymentGateApproved}
	d.TaskGroups["web"] = &structs.DeploymentState{DesiredTotal: 10, AutoRevert: true}
	must.NoError(t, m.state.UpsertDeployment(m.nextIndex(), d))

	w.SetEnabled(true, m.state)
	t.Cleanup(func() { w.SetEnabled(false, nil) })

	var resp structs.DeploymentUpdateResponse
	must.NoError(t, w.FailDeployment(&structs.DeploymentFailRequest{DeploymentID: d.ID}, "", &resp))
	must.NotNil(t, resp.RevertedJobVersion)

	cur, err := m.state.DeploymentByID(nil, d.ID)
	must.NoError(t, err)
	must.Eq(t, structs.DeploymentStatusFailed, cur.Status)
	must.Eq(t, structs.DeploymentGateApproved, cur.Gate.Decision, must.Sprint("a failure after the approval keeps the decision"))

	after, err := m.state.JobByID(nil, job.Namespace, job.ID)
	must.NoError(t, err)
	must.Eq(t, "0", after.Meta["version"])
	must.True(t, after.HasApprovalGate())
	must.False(t, after.Gated)
}

// Review finding M5: when the version before the rejected one stopped the
// job, the job stays stopped, though an older version is stable.
func TestWatcher_RejectDeployment_AfterStop(t *testing.T) {
	ci.Parallel(t)
	w, m := defaultTestDeploymentWatcher(t)
	m.On("UpdateDeploymentStatus", mocker.Anything).Return(nil)

	job := gateJobVersions(t, m, 1, 0)
	stopped := job.Copy()
	stopped.Stop = true
	stopped.Stable = false
	must.NoError(t, m.state.UpsertJob(structs.MsgTypeTestSetup, m.nextIndex(), nil, stopped))
	again := job.Copy()
	again.Stop = false
	again.Meta = map[string]string{"version": "2"}
	again.Gated = true
	again.Stable = false
	must.NoError(t, m.state.UpsertJob(structs.MsgTypeTestSetup, m.nextIndex(), nil, again))
	cur, err := m.state.JobByID(nil, job.Namespace, job.ID)
	must.NoError(t, err)
	must.Eq(t, uint64(2), cur.Version)
	d := gatedDeployment(t, m, cur)

	w.SetEnabled(true, m.state)
	t.Cleanup(func() { w.SetEnabled(false, nil) })

	var resp structs.DeploymentUpdateResponse
	must.NoError(t, w.FailDeployment(&structs.DeploymentFailRequest{DeploymentID: d.ID}, "", &resp))
	after, err := m.state.JobByID(nil, job.Namespace, job.ID)
	must.NoError(t, err)
	must.Eq(t, uint64(3), after.Version)
	must.True(t, after.Stop, must.Sprint("the job returns to the stopped version"))
	must.False(t, after.Gated)
}

// unapprovedStableVersions stores version 0 (approved, stable), version 1
// (never approved, marked stable by hand) and version 2, current, with the
// given mark, and returns version 2.
func unapprovedStableVersions(t *testing.T, m *mockBackend, current func(*structs.Job)) *structs.Job {
	t.Helper()
	j := mock.Job()
	j.Gate = &structs.JobGate{Approval: true}
	j.TaskGroups[0].Update = structs.DefaultUpdateStrategy.Copy()
	j.TaskGroups[0].Update.AutoRevert = true
	for i, gated := range []bool{false, true} {
		v := j.Copy()
		v.Meta = map[string]string{"version": fmt.Sprint(i)}
		v.Gated = gated
		must.NoError(t, m.state.UpsertJob(structs.MsgTypeTestSetup, m.nextIndex(), nil, v))
		must.NoError(t, m.state.UpdateJobStability(m.nextIndex(), j.Namespace, j.ID, uint64(i), true))
	}
	v2 := j.Copy()
	v2.Meta = map[string]string{"version": "2"}
	current(v2)
	must.NoError(t, m.state.UpsertJob(structs.MsgTypeTestSetup, m.nextIndex(), nil, v2))
	cur, err := m.state.JobByID(nil, j.Namespace, j.ID)
	must.NoError(t, err)
	must.Eq(t, uint64(2), cur.Version)
	return cur
}

// Re-review finding I2: a version that still carries the mark was never
// approved; a rejection does not return the job to it, also when it was
// marked stable by hand.
func TestWatcher_RejectDeployment_SkipsUnapproved(t *testing.T) {
	ci.Parallel(t)
	w, m := defaultTestDeploymentWatcher(t)
	m.On("UpdateDeploymentStatus", mocker.Anything).Return(nil)

	cur := unapprovedStableVersions(t, m, func(j *structs.Job) { j.Gated = true })
	d := gatedDeployment(t, m, cur)

	w.SetEnabled(true, m.state)
	t.Cleanup(func() { w.SetEnabled(false, nil) })

	var resp structs.DeploymentUpdateResponse
	must.NoError(t, w.FailDeployment(&structs.DeploymentFailRequest{DeploymentID: d.ID}, "", &resp))
	after, err := m.state.JobByID(nil, cur.Namespace, cur.ID)
	must.NoError(t, err)
	must.Eq(t, "0", after.Meta["version"], must.Sprint("not the unapproved version 1"))
}

// Re-review finding I2: an automatic revert does not go to a version that
// was never approved.
func TestWatcher_AutoRevert_SkipsUnapproved(t *testing.T) {
	ci.Parallel(t)
	w, m := defaultTestDeploymentWatcher(t)
	m.On("UpdateDeploymentStatus", mocker.Anything).Return(nil)

	cur := unapprovedStableVersions(t, m, func(*structs.Job) {})
	d := structs.NewDeployment(cur, 50)
	d.TaskGroups["web"] = &structs.DeploymentState{DesiredTotal: 10, AutoRevert: true}
	must.NoError(t, m.state.UpsertDeployment(m.nextIndex(), d))

	w.SetEnabled(true, m.state)
	t.Cleanup(func() { w.SetEnabled(false, nil) })

	var resp structs.DeploymentUpdateResponse
	must.NoError(t, w.FailDeployment(&structs.DeploymentFailRequest{DeploymentID: d.ID}, "", &resp))
	after, err := m.state.JobByID(nil, cur.Namespace, cur.ID)
	must.NoError(t, err)
	must.Eq(t, "0", after.Meta["version"], must.Sprint("not the unapproved version 1"))
}

// Re-review finding N8: when a newer version won the race against a
// rejection, the reply claims no revert.
func TestWatcher_RejectDeployment_RaceNoRevertClaimed(t *testing.T) {
	ci.Parallel(t)
	w, m := defaultTestDeploymentWatcher(t)

	job := gateJobVersions(t, m, 2, 0)
	d := gatedDeployment(t, m, job)

	// A newer version is registered between the read of the rejection and
	// its write.
	m.On("UpdateDeploymentStatus", mocker.Anything).Return(nil).Run(func(mocker.Arguments) {
		newer := job.Copy()
		newer.Meta = map[string]string{"version": "newer"}
		must.NoError(t, m.state.UpsertJob(structs.MsgTypeTestSetup, m.nextIndex(), nil, newer))
	})

	w.SetEnabled(true, m.state)
	t.Cleanup(func() { w.SetEnabled(false, nil) })

	var resp structs.DeploymentUpdateResponse
	must.NoError(t, w.FailDeployment(&structs.DeploymentFailRequest{DeploymentID: d.ID}, "", &resp))
	must.Nil(t, resp.RevertedJobVersion)
	after, err := m.state.JobByID(nil, job.Namespace, job.ID)
	must.NoError(t, err)
	must.Eq(t, "newer", after.Meta["version"])
}

// Re-review finding R4: the reply of a rejection says that the job was
// returned to its previous version as the write itself applied it; a write
// to the job right after it does not take that back.
func TestWatcher_RejectDeployment_RevertClaimedDespiteLaterWrite(t *testing.T) {
	ci.Parallel(t)
	w, m := defaultTestDeploymentWatcher(t)
	m.On("UpdateDeploymentStatus", mocker.Anything).Return(nil)

	job := gateJobVersions(t, m, 2, 0)
	d := gatedDeployment(t, m, job)
	m.afterStatusUpdate = func() {
		cur, err := m.state.JobByID(nil, job.Namespace, job.ID)
		must.NoError(t, err)
		next := cur.Copy()
		next.Meta = map[string]string{"version": "after"}
		must.NoError(t, m.state.UpsertJob(structs.MsgTypeTestSetup, m.nextIndex(), nil, next))
	}

	w.SetEnabled(true, m.state)
	t.Cleanup(func() { w.SetEnabled(false, nil) })

	var resp structs.DeploymentUpdateResponse
	must.NoError(t, w.FailDeployment(&structs.DeploymentFailRequest{DeploymentID: d.ID}, "", &resp))
	must.NotNil(t, resp.RevertedJobVersion, must.Sprint("the revert was applied"))
	must.Eq(t, uint64(0), *resp.RevertedJobVersion)
}
