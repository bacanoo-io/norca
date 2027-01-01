// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package norca

import (
	"fmt"
	"testing"
	"time"

	"github.com/shoenig/test/must"

	"github.com/bacanoo-io/norca/norca/ci"
	"github.com/bacanoo-io/norca/norca/helper/uuid"
	"github.com/bacanoo-io/norca/norca/norca/mock"
	"github.com/bacanoo-io/norca/norca/norca/structs"
	"github.com/bacanoo-io/norca/norca/testutil"
)

// cronJob returns a periodic job that the validation accepts.
func cronJob(t *testing.T, spec string) *structs.Job {
	job := cronJobUnchecked(spec)
	must.NoError(t, job.Validate())
	return job
}

func cronJobUnchecked(spec string) *structs.Job {
	job := mock.PeriodicJob()
	job.Periodic = &structs.PeriodicConfig{Enabled: true, SpecType: structs.PeriodicSpecCron, Spec: spec}
	job.Canonicalize()
	return job
}

func registerLog(t *testing.T, job *structs.Job) []byte {
	buf, err := structs.Encode(structs.JobRegisterRequestType, &structs.JobRegisterRequest{
		Job: job, WriteRequest: structs.WriteRequest{Namespace: job.Namespace}})
	must.NoError(t, err)
	return buf
}

// TestFSM_PeriodicJob_SameOnAllServers: the leader, whose dispatcher is on, and
// a follower apply the entry of a job. Both must have the same state after it.
func TestFSM_PeriodicJob_SameOnAllServers(t *testing.T) {
	ci.Parallel(t)
	cases := []struct {
		name, spec string
		later      time.Duration // the follower applies the entry so much later
	}{
		// From December to January: the validation refuses it, the log may have it
		{"range over the end of the year", "0 0 * 12-1 *", 0},
		// As a server that starts again and reads its log
		{"later", "0 2 * * *", 1100 * time.Millisecond},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ci.Parallel(t)
			job := cronJobUnchecked(tc.spec)
			submitted := time.Now().Add(-time.Hour)
			job.SubmitTime = submitted.UnixNano()
			buf := registerLog(t, job)
			leader, follower := testFSM(t), testFSM(t)
			follower.periodicDispatcher.SetEnabled(false)
			must.Nil(t, leader.Apply(makeLog(buf)))
			time.Sleep(tc.later)
			must.Nil(t, follower.Apply(makeLog(buf)))

			launches := func(f *nomadFSM) (out []time.Time) {
				iter, err := f.State().PeriodicLaunches(nil)
				must.NoError(t, err)
				for raw := iter.Next(); raw != nil; raw = iter.Next() {
					out = append(out, raw.(*structs.PeriodicLaunch).Launch.Truncate(time.Second))
				}
				return out
			}
			must.Eq(t, []time.Time{submitted.Truncate(time.Second)}, launches(leader))
			must.Eq(t, launches(leader), launches(follower))

			// Both can stop it
			buf, err := structs.Encode(structs.JobDeregisterRequestType, &structs.JobDeregisterRequest{
				JobID: job.ID, WriteRequest: structs.WriteRequest{Namespace: job.Namespace}})
			must.NoError(t, err)
			for _, server := range []*nomadFSM{leader, follower} {
				must.Nil(t, server.Apply(makeLog(buf)))
				stopped, err := server.State().JobByID(nil, job.Namespace, job.ID)
				must.NoError(t, err)
				must.True(t, stopped.Stop)
			}
		})
	}
}

// TestFSM_PeriodicJob_TimeZoneOfASnapshot: a server that starts from a snapshot
// launches in the time zone of the job.
func TestFSM_PeriodicJob_TimeZoneOfASnapshot(t *testing.T) {
	ci.Parallel(t)
	fsm := testFSM(t)
	job := cronJob(t, "0 2 * * *")
	job.Periodic.TimeZone = "Asia/Tokyo"
	must.Nil(t, fsm.Apply(makeLog(registerLog(t, job))))
	out, err := testSnapshotRestore(t, fsm).State().JobByID(nil, job.Namespace, job.ID)
	must.NoError(t, err)
	must.Eq(t, "Asia/Tokyo", out.Periodic.GetLocation().String())
	// 2026-12-23 10:00 UTC is 19:00 in Tokyo; 02:00 there is 17:00 UTC
	next, err := out.Periodic.Next(time.Date(2026, 12, 23, 10, 0, 0, 0, time.UTC).In(out.Periodic.GetLocation()))
	must.NoError(t, err)
	must.Eq(t, time.Date(2026, 12, 23, 17, 0, 0, 0, time.UTC), next.UTC())
}

// TestLeader_PeriodicDispatcher_Restore_NotMissed: a new leader launches a job
// that missed a launch while there was no leader, once however many it missed. It
// must not launch one that missed none.
func TestLeader_PeriodicDispatcher_Restore_NotMissed(t *testing.T) {
	ci.Parallel(t)
	const hourly = "0 * * * *"
	// Half a year away. With a fixed day the test fails in the hours after it.
	yearly := fmt.Sprintf("0 0 1 %d *", (int(time.Now().UTC().Month())+5)%12+1)
	register := func(s *Server, job *structs.Job) {
		job.SubmitTime = time.Now().UnixNano()
		_, _, err := s.raftApply(structs.JobRegisterRequestType, &structs.JobRegisterRequest{
			Job: job.Copy(), WriteRequest: structs.WriteRequest{Namespace: job.Namespace}})
		must.NoError(t, err)
	}
	// runs starts an instance of the job, which ends with the function it returns
	runs := func(s *Server, job *structs.Job) func() {
		child := job.Copy()
		child.ID, child.ParentID, child.Periodic = job.ID+structs.PeriodicLaunchSuffix+"1", job.ID, nil
		eval := mock.Eval()
		eval.JobID = child.ID
		must.NoError(t, s.State().UpsertJob(structs.MsgTypeTestSetup, 1001, nil, child))
		must.NoError(t, s.State().UpsertEvals(structs.MsgTypeTestSetup, 1002, []*structs.Evaluation{eval}))
		return func() {
			done := eval.Copy()
			done.Status = structs.EvalStatusComplete
			must.NoError(t, s.State().UpsertEvals(structs.MsgTypeTestSetup, 1003, []*structs.Evaluation{done}))
		}
	}
	cases := []struct {
		name, spec string
		// after runs after the last launch, three hours ago
		after func(*Server, *structs.Job)
		want  int // launches of the new leader
	}{
		{"missed three", hourly, func(*Server, *structs.Job) {}, 1},
		{"next launch later", yearly, func(*Server, *structs.Job) {}, 0},
		{"stopped, and started now", hourly, func(s *Server, job *structs.Job) {
			_, _, err := s.raftApply(structs.JobDeregisterRequestType, &structs.JobDeregisterRequest{
				JobID: job.ID, WriteRequest: structs.WriteRequest{Namespace: job.Namespace}})
			must.NoError(t, err)
			register(s, job)
		}, 0},
		{"another schedule since now", yearly, func(s *Server, job *structs.Job) {
			job.Periodic.Spec = hourly
			register(s, job)
		}, 0},
		{"changed, but not its schedule", hourly, func(s *Server, job *structs.Job) {
			job.Priority = 70
			register(s, job)
		}, 1},
		{"skipped, as the last one still ran", hourly, func(s *Server, job *structs.Job) {
			end := runs(s, job)
			for _, hours := range []time.Duration{2, 1, 0} {
				s.periodicDispatcher.dispatch(job, time.Now().Add(-hours*time.Hour).Truncate(time.Hour))
			}
			end()
		}, 0},
		{"skipped by the leader before", hourly, func(s *Server, job *structs.Job) {
			end := runs(s, job)
			s.periodicDispatcher.SetEnabled(false)
			s.periodicDispatcher.SetEnabled(true)
			must.NoError(t, s.restorePeriodicDispatcher())
			end()
		}, 0},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			s1, cleanup := TestServer(t, func(c *Config) { c.NumSchedulers = 0 })
			defer cleanup()
			testutil.WaitForLeader(t, s1.RPC)
			job := cronJob(t, tc.spec)
			job.Periodic.ProhibitOverlap = true
			register(s1, job)
			must.NoError(t, s1.State().UpsertPeriodicLaunch(1000, &structs.PeriodicLaunch{
				ID: job.ID, Namespace: job.Namespace, Launch: time.Now().Add(-3 * time.Hour).Truncate(time.Hour)}))
			tc.after(s1, job)

			children := func() (n int) {
				iter, err := s1.State().JobsByIDPrefix(nil, job.Namespace, job.ID+structs.PeriodicLaunchSuffix)
				must.NoError(t, err)
				for raw := iter.Next(); raw != nil; raw = iter.Next() {
					n++
				}
				return n
			}
			before := children()
			s1.periodicDispatcher.SetEnabled(false)
			s1.periodicDispatcher.SetEnabled(true)
			must.NoError(t, s1.restorePeriodicDispatcher())
			must.Eq(t, tc.want, children()-before)
		})
	}
}

// TestPeriodicDispatch_StaleLaunch: the timer of a launch ends, and before the
// dispatcher takes its lock the job is changed or stopped.
func TestPeriodicDispatch_StaleLaunch(t *testing.T) {
	ci.Parallel(t)
	launch := time.Now().Add(time.Hour).Truncate(time.Second)

	t.Run("stopped", func(t *testing.T) {
		p, m := testPeriodicDispatcher(t)
		job := testPeriodicJob(launch)
		must.NoError(t, p.Add(job))
		must.NoError(t, p.Remove(job.Namespace, job.ID))
		p.dispatch(job, launch)
		must.Len(t, 0, m.dispatchedJobs(job), must.Sprint("launches of a stopped job"))
	})
	t.Run("changed", func(t *testing.T) {
		p, m := testPeriodicDispatcher(t)
		job := testPeriodicJob(launch, launch.Add(time.Hour))
		must.NoError(t, p.Add(job))
		changed := job.Copy()
		changed.Priority = 77
		must.NoError(t, p.Add(changed))
		p.dispatch(job, launch)
		next, at := p.nextLaunch()
		must.Eq(t, 77, next.Priority, must.Sprint("the next launch has the version from before the change"))
		must.Eq(t, launch.Add(time.Hour).Unix(), at.Unix())
		launched := m.dispatchedJobs(job)
		must.Len(t, 1, launched)
		must.Eq(t, 77, launched[0].Priority)
	})
	t.Run("another schedule", func(t *testing.T) {
		p, m := testPeriodicDispatcher(t)
		job := testPeriodicJob(launch)
		must.NoError(t, p.Add(job))
		later := launch.Add(time.Hour)
		changed := testPeriodicJob(later)
		changed.ID = job.ID
		must.NoError(t, p.Add(changed))
		p.dispatch(job, launch)
		must.Len(t, 0, m.dispatchedJobs(job))
		_, at := p.nextLaunch()
		must.Eq(t, later.Unix(), at.Unix())
	})
}

// TestPeriodicDispatch_TwoLaunchesOfOneSecond: a forced launch creates a new
// instance, also in the second of another one.
func TestPeriodicDispatch_TwoLaunchesOfOneSecond(t *testing.T) {
	ci.Parallel(t)
	p, _ := testPeriodicDispatcher(t)
	job, other := testPeriodicJob(time.Now().Add(time.Hour)), testPeriodicJob(time.Now().Add(time.Hour))
	second := time.Now().Truncate(time.Second)
	for _, tc := range []struct {
		job    *structs.Job
		launch time.Time
		want   time.Duration
	}{
		{job, second, 0},
		{job, second.Add(500 * time.Millisecond), time.Second},
		{job, second, 2 * time.Second},
		{job, second.Add(time.Second), 3 * time.Second},
		{other, second, 0},
		{job, second.Add(time.Hour), time.Hour},
		{job, second.Add(-time.Hour), -time.Hour},
	} {
		derived, err := p.deriveJob(tc.job, tc.launch)
		must.NoError(t, err)
		launched, err := p.LaunchTime(derived.ID)
		must.NoError(t, err)
		must.Eq(t, tc.want, launched.Sub(second))
	}
}

// TestServer_RunningChildren_Allocations: with prohibit_overlap a launch waits
// for the instances before it as long as one of their tasks can run.
func TestServer_RunningChildren_Allocations(t *testing.T) {
	ci.Parallel(t)
	s1, cleanup := TestServer(t, func(c *Config) { c.NumSchedulers = 0 })
	defer cleanup()
	testutil.WaitForLeader(t, s1.RPC)

	cases := []struct {
		desired, client string
		want            bool
	}{
		{structs.AllocDesiredStatusRun, structs.AllocClientStatusPending, true},
		{structs.AllocDesiredStatusRun, structs.AllocClientStatusRunning, true},
		{structs.AllocDesiredStatusRun, structs.AllocClientStatusUnknown, true},
		{structs.AllocDesiredStatusRun, structs.AllocClientStatusComplete, false},
		{structs.AllocDesiredStatusRun, structs.AllocClientStatusFailed, false},
		{structs.AllocDesiredStatusStop, structs.AllocClientStatusComplete, false},
		{structs.AllocDesiredStatusStop, structs.AllocClientStatusLost, false},
		// Its tasks have until kill_timeout
		{structs.AllocDesiredStatusStop, structs.AllocClientStatusRunning, true},
	}
	index := uint64(1000)
	for _, tc := range cases {
		t.Run(tc.desired+" "+tc.client, func(t *testing.T) {
			job := cronJob(t, "0 2 * * *")
			job.ID = "cron-" + uuid.Short()
			child := job.Copy()
			child.ID, child.ParentID, child.Periodic = job.ID+structs.PeriodicLaunchSuffix+"1", job.ID, nil
			eval := mock.Eval()
			eval.JobID, eval.Status = child.ID, structs.EvalStatusComplete
			alloc := mock.Alloc()
			alloc.Job, alloc.JobID, alloc.EvalID = child, child.ID, eval.ID
			alloc.DesiredStatus, alloc.ClientStatus = tc.desired, tc.client
			index += 4
			must.NoError(t, s1.State().UpsertJob(structs.MsgTypeTestSetup, index, nil, job))
			must.NoError(t, s1.State().UpsertJob(structs.MsgTypeTestSetup, index+1, nil, child))
			must.NoError(t, s1.State().UpsertEvals(structs.MsgTypeTestSetup, index+2, []*structs.Evaluation{eval}))
			must.NoError(t, s1.State().UpsertAllocs(structs.MsgTypeTestSetup, index+3, []*structs.Allocation{alloc}))
			running, err := s1.RunningChildren(job)
			must.NoError(t, err)
			must.Eq(t, tc.want, running)
		})
	}
}
