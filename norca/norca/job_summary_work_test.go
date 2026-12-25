// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package norca

import (
	"fmt"
	"sync/atomic"
	"testing"
	"time"

	"github.com/shoenig/test/must"

	"github.com/bacanoo-io/norca/norca/ci"
	"github.com/bacanoo-io/norca/norca/norca/mock"
	"github.com/bacanoo-io/norca/norca/norca/structs"
	"github.com/bacanoo-io/norca/norca/testutil"
)

// summaryJob is a batch job on a server that places nothing, with one allocation for each index.
type summaryJob struct {
	srv    *Server
	job    *structs.Job
	allocs []*structs.Allocation
	index  uint64
}

// serverTB lets a benchmark start a server too.
type serverTB struct{ testing.TB }

func (serverTB) Parallel() {}

func newSummaryJob(tb testing.TB, count int, client string) *summaryJob {
	srv, cleanup := TestServer(serverTB{tb}, func(c *Config) { c.NumSchedulers = 0 })
	tb.Cleanup(cleanup)
	testutil.WaitForLeader(tb, srv.RPC)
	s := &summaryJob{srv: srv, job: mock.BatchJob(), index: 1000}
	s.job.TaskGroups[0].Count = count
	must.NoError(tb, srv.State().UpsertJob(structs.MsgTypeTestSetup, s.next(), nil, s.job))
	s.allocs = make([]*structs.Allocation, count)
	for i := range s.allocs {
		a := mock.BatchAlloc()
		a.Job, a.JobID, a.TaskGroup = s.job, s.job.ID, "web"
		a.Name = structs.AllocName(s.job.ID, "web", uint(i))
		a.ClientStatus = client
		if client == structs.AllocClientStatusComplete {
			a.TaskStates = endedWith(0)
		}
		s.allocs[i] = a
	}
	must.NoError(tb, srv.State().UpsertAllocs(structs.MsgTypeTestSetup, s.next(), s.allocs))
	return s
}

func (s *summaryJob) next() uint64 { return atomic.AddUint64(&s.index, 1) }

func endedWith(exit int) map[string]*structs.TaskState {
	return map[string]*structs.TaskState{"web": {State: structs.TaskStateDead, Failed: exit != 0, StartedAt: time.Now(), FinishedAt: time.Now(),
		Events: []*structs.TaskEvent{structs.NewTaskEvent(structs.TaskStarted), structs.NewTaskEvent(structs.TaskTerminated).SetExitCode(exit)}}}
}

func (s *summaryJob) summary(tb testing.TB, after uint64, wait time.Duration) *structs.JobSummaryResponse {
	var resp structs.JobSummaryResponse
	must.NoError(tb, s.srv.RPC("Job.Summary", &structs.JobSummaryRequest{JobID: s.job.ID, QueryOptions: structs.QueryOptions{
		Region: "global", Namespace: s.job.Namespace, MinQueryIndex: after, MaxQueryTime: wait}}, &resp))
	return &resp
}

func (s *summaryJob) report(tb testing.TB, a *structs.Allocation, client string, states map[string]*structs.TaskState) {
	up := a.Copy()
	up.ClientStatus, up.TaskStates = client, states
	must.NoError(tb, s.srv.State().UpdateAllocsFromClient(structs.MsgTypeTestSetup, s.next(), []*structs.Allocation{up}))
}

// A client that waits for the summary of a batch job is not woken by what moves no number.
func TestJobEndpoint_Summary_WakesForNumbersOnly(t *testing.T) {
	ci.Parallel(t)
	s := newSummaryJob(t, 1000, structs.AllocClientStatusRunning)
	first := s.summary(t, 0, 0)
	var answers atomic.Int64
	done := make(chan struct{})
	go func() {
		defer close(done)
		for seen := first.Index; ; {
			resp := s.summary(t, seen, 2*time.Second)
			if resp.Index <= seen {
				return
			}
			answers.Add(1)
			seen = resp.Index
		}
	}()
	for i := range 50 {
		s.report(t, s.allocs[i], structs.AllocClientStatusRunning, map[string]*structs.TaskState{"web": {State: structs.TaskStateRunning,
			StartedAt: time.Now(), Events: []*structs.TaskEvent{structs.NewTaskEvent(structs.TaskStarted)}}})
		time.Sleep(20 * time.Millisecond)
	}
	<-done
	t.Logf("answers: %d", answers.Load())
	must.Zero(t, answers.Load())

	// An end is a number, also when the server counted before
	go func() {
		time.Sleep(50 * time.Millisecond)
		s.report(t, s.allocs[7], structs.AllocClientStatusComplete, endedWith(0))
	}()
	resp := s.summary(t, first.Index, 20*time.Second)
	must.Greater(t, first.Index, resp.Index)
	must.Eq(t, structs.TaskGroupWork{Desired: 1000, Done: 1}, resp.JobSummary.Work["web"])
}

func BenchmarkJobEndpoint_Summary(b *testing.B) {
	for _, count := range []int{100, 1000, 10000} {
		s := newSummaryJob(b, count, structs.AllocClientStatusComplete)
		b.Run(fmt.Sprintf("asked again/%d", count), func(b *testing.B) {
			b.ReportAllocs()
			for b.Loop() {
				s.summary(b, 0, 0)
			}
		})
		b.Run(fmt.Sprintf("after a report/%d", count), func(b *testing.B) {
			b.ReportAllocs()
			for b.Loop() {
				b.StopTimer()
				s.report(b, s.allocs[0], structs.AllocClientStatusComplete, endedWith(0))
				b.StartTimer()
				s.summary(b, 0, 0)
			}
		})
	}
}
