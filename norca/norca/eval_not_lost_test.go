// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package norca

import (
	"fmt"
	"math/rand"
	"slices"
	"testing"
	"time"

	"github.com/shoenig/test/must"
	"github.com/shoenig/test/wait"

	"github.com/bacanoo-io/norca/norca/ci"
	"github.com/bacanoo-io/norca/norca/norca/mock"
	"github.com/bacanoo-io/norca/norca/norca/structs"
	"github.com/bacanoo-io/norca/norca/testutil"
)

// pauseBroker sets whether the operator has paused the broker. When it goes on, the broker
// and the tracker start from the state, as those of a new leader.
func (w *waitServer) pauseBroker(paused bool) {
	w.t.Helper()
	w.setConfig(func(c *structs.SchedulerConfiguration) { c.PauseEvalBroker = paused })
}

// TestWorker_ChangeOfAJobIsKept: a job is changed while the broker has an evaluation of it that
// waited for a node. Of the two the broker keeps the one of the change, whatever their priorities
// are: a new leader takes that one up. The other one may have ended in the state, or is a blocked
// one there, which does not know of the change.
func TestWorker_ChangeOfAJobIsKept(t *testing.T) {
	ci.Parallel(t)
	for name, newLeader := range map[string]bool{"same leader": false, "new leader": true} {
		t.Run(name, func(t *testing.T) {
			p := newStepServer(t)
			job := p.scaled(4)
			job.Priority = p.job.Priority - 10
			p.cancelWoken(func() { p.register(job) })
			must.NoError(t, cancelCancelableEvals(p.s))
			if newLeader {
				p.pauseBroker(true)
				p.pauseBroker(false)
			}
			must.Eq(t, job.Priority, p.next().Priority)
			p.everythingFits(4)
		})
	}
}

// TestWorker_ChangeOfAJobIsKept_Servers is the same with three servers, of which the leader ends.
func TestWorker_ChangeOfAJobIsKept_Servers(t *testing.T) {
	ci.Parallel(t)
	var servers []*Server
	for range 3 {
		s, cleanup := TestServer(t, func(c *Config) {
			c.NumSchedulers = 0
			c.BootstrapExpect = 3
			c.EvalNackInitialReenqueueDelay = 0
		})
		t.Cleanup(cleanup)
		servers = append(servers, s)
	}
	TestJoin(t, servers...)
	on := func(s *Server, job *structs.Job) *stepServer {
		w := newWorker(s.shutdownCtx, s, getSchedulerWorkerPoolArgsFromConfigLocked(s.config).Copy())
		return &stepServer{waitServer: &waitServer{t: t, s: s}, w: w, job: job}
	}
	first := waitForStableLeadership(t, servers)
	key := waitForActiveRootKey(t, first)
	for _, s := range servers { // the next leader signs the identities of what it places
		must.Wait(t, wait.InitialSuccess(
			wait.ErrorFunc(func() error { _, err := s.encrypter.GetKey(key.KeyID); return err }),
			wait.Timeout(20*time.Second), wait.Gap(10*time.Millisecond)))
	}
	p := on(first, stepJob())
	job := p.scaled(4)
	job.Priority = p.job.Priority - 10
	p.cancelWoken(func() { p.register(job) })
	must.NoError(t, cancelCancelableEvals(first))

	must.NoError(t, first.Shutdown())
	var next *Server
	must.Wait(t, wait.InitialSuccess(
		wait.BoolFunc(func() bool {
			i := slices.IndexFunc(servers, func(s *Server) bool { return s != first && s.IsLeader() && s.evalBroker.Enabled() })
			if i >= 0 {
				next = servers[i]
			}
			return i >= 0
		}),
		wait.Timeout(20*time.Second), wait.Gap(10*time.Millisecond)))
	p = on(next, p.job)
	must.Eq(t, job.Priority, p.next().Priority)
	p.everythingFits(4)
}

// TestEvalBroker_KeepsOneThatIsNeeded: of the evaluations of a job the broker keeps one that no
// other evaluation can have ended in the state, in any order and with any priorities. It forgets
// the others.
func TestEvalBroker_KeepsOneThatIsNeeded(t *testing.T) {
	ci.Parallel(t)
	pending := func(priority int, modify uint64) *structs.Evaluation {
		return &structs.Evaluation{Status: structs.EvalStatusPending, Priority: priority, CreateIndex: modify, ModifyIndex: modify}
	}
	woken := func(priority int, create, snapshot uint64) *structs.Evaluation {
		return &structs.Evaluation{Status: structs.EvalStatusBlocked, Priority: priority, CreateIndex: create, SnapshotIndex: snapshot, ModifyIndex: 1000 - create}
	}
	for name, c := range map[string]struct {
		evals []*structs.Evaluation
		kept  int
	}{
		"a pending one of low priority, and a woken one":   {[]*structs.Evaluation{woken(90, 20, 30), pending(10, 15)}, 1},
		"a newer woken one of the same priority":           {[]*structs.Evaluation{woken(50, 20, 30), pending(50, 15)}, 1},
		"the pending one of the highest priority":          {[]*structs.Evaluation{woken(90, 20, 30), pending(10, 25), pending(20, 15), pending(20, 14)}, 2},
		"two woken ones, the newer has the lower priority": {[]*structs.Evaluation{woken(90, 20, 30), woken(10, 31, 0)}, 1},
		"two woken ones, the older saw more":               {[]*structs.Evaluation{woken(10, 20, 35), woken(90, 31, 32)}, 0},
		"only a woken one":                                 {[]*structs.Evaluation{woken(50, 20, 30)}, 0},
	} {
		t.Run(name, func(t *testing.T) {
			for range 20 {
				b := testBroker(t, time.Minute)
				b.SetEnabled(true)
				first := pending(50, 1)
				ids := []string{"first"}
				all := []*structs.Evaluation{first}
				for _, n := range rand.Perm(len(c.evals)) {
					ids, all = append(ids, fmt.Sprint(n)), append(all, c.evals[n].Copy())
				}
				for i, e := range all {
					e.ID, e.JobID, e.Namespace, e.Type = ids[i], "job", "default", "service"
					b.Enqueue(e)
				}
				eval, token, err := b.Dequeue([]string{"service"}, time.Second)
				must.NoError(t, err)
				must.Eq(t, "first", eval.ID)
				must.NoError(t, b.Ack(eval.ID, token))
				must.Len(t, len(c.evals)-1, b.Cancelable(100))
				eval, token, err = b.Dequeue([]string{"service"}, time.Second)
				must.NoError(t, err)
				must.Eq(t, fmt.Sprint(c.kept), eval.ID)
				must.NoError(t, b.Ack(eval.ID, token))
				must.MapEmpty(t, b.evals)
				b.SetEnabled(false)
			}
		})
	}
}

// TestLeader_CancelsWhatTheStateHas: the evaluations that the broker does not need any more are
// cancelled in the state. Those of the core scheduler are not there, and one that has ended keeps
// how it ended. Neither holds up the others.
func TestLeader_CancelsWhatTheStateHas(t *testing.T) {
	ci.Parallel(t)
	s, cleanup := TestServer(t, func(c *Config) {
		c.NumSchedulers = 0
		c.EvalReapCancelableInterval = time.Hour
	})
	t.Cleanup(cleanup)
	testutil.WaitForLeader(t, s.RPC)
	w := &waitServer{t: t, s: s}

	// drop gives the broker three evaluations of a job. It works on the first one, and then
	// one of the others is enough.
	drop := func(evals []*structs.Evaluation) {
		t.Helper()
		for _, e := range evals {
			s.evalBroker.Enqueue(e)
		}
		eval, token, err := s.evalBroker.Dequeue([]string{evals[0].Type}, 10*time.Second)
		must.NoError(t, err)
		must.Eq(t, evals[0].ID, eval.ID)
		must.NoError(t, s.evalBroker.Ack(eval.ID, token))
	}
	var core, ordinary []*structs.Evaluation
	for range 3 {
		core = append(core, s.coreJobEval(structs.CoreJobEvalGC, 1))
		eval := mock.Eval()
		eval.JobID = "job"
		w.apply(structs.EvalUpdateRequestType, &structs.EvalUpdateRequest{Evals: []*structs.Evaluation{eval}})
		ordinary = append(ordinary, eval)
	}
	ended := mock.Eval()
	ended.Status, ended.StatusDescription = structs.EvalStatusComplete, "the end"
	w.apply(structs.EvalUpdateRequestType, &structs.EvalUpdateRequest{Evals: []*structs.Evaluation{ended}})
	before := ended.Copy()
	before.Status = structs.EvalStatusBlocked
	s.evalBroker.l.Lock()
	s.evalBroker.cancelable = append(s.evalBroker.cancelable, before)
	s.evalBroker.l.Unlock()

	drop(core)
	drop(ordinary)
	must.NoError(t, cancelCancelableEvals(s))
	status := func(id string) string {
		eval, err := s.State().EvalByID(nil, id)
		must.NoError(t, err)
		if eval == nil {
			return "not there"
		}
		return eval.Status + " " + eval.StatusDescription
	}
	must.Eq(t, "canceled canceled after more recent eval was processed", status(ordinary[1].ID))
	must.Eq(t, "complete the end", status(ended.ID))
	for _, e := range core {
		must.Eq(t, "not there", status(e.ID))
	}
}

// TestLeader_ReapFailedEval_AfterPause: a pause of the broker does not end the work on the
// evaluations that failed too often. Such a one holds up each later evaluation of its job.
func TestLeader_ReapFailedEval_AfterPause(t *testing.T) {
	ci.Parallel(t)
	for name, before := range map[string]bool{"paused later": false, "paused before it leads": true} {
		t.Run(name, func(t *testing.T) {
			s, cleanup := TestServer(t, func(c *Config) {
				c.NumSchedulers = 0
				c.EvalDeliveryLimit = 1
				c.DefaultSchedulerConfig.PauseEvalBroker = before
			})
			t.Cleanup(cleanup)
			testutil.WaitForLeader(t, s.RPC)
			w := &waitServer{t: t, s: s}
			w.pauseBroker(true)
			time.Sleep(1500 * time.Millisecond) // the leader looks at least once in a second
			w.pauseBroker(false)

			job := mock.MinJob()
			w.register(job)
			eval, token, err := s.evalBroker.Dequeue([]string{job.Type}, 10*time.Second)
			must.NoError(t, err)
			must.NotNil(t, eval)
			must.NoError(t, s.evalBroker.Nack(eval.ID, token))
			must.Wait(t, wait.InitialSuccess(
				wait.BoolFunc(func() bool {
					got, err := s.State().EvalByID(nil, eval.ID)
					must.NoError(t, err)
					return got.Status == structs.EvalStatusFailed
				}),
				wait.Timeout(10*time.Second), wait.Gap(10*time.Millisecond)))
		})
	}
}

// TestLeader_ReapFailedEval_EndsWithTheLeadership: the loop ends when the leadership does, also
// if the broker is paused.
func TestLeader_ReapFailedEval_EndsWithTheLeadership(t *testing.T) {
	ci.Parallel(t)
	for name, paused := range map[string]bool{"goes on": false, "paused": true} {
		t.Run(name, func(t *testing.T) {
			s, cleanup := TestServer(t, func(c *Config) { c.NumSchedulers = 0 })
			t.Cleanup(cleanup)
			testutil.WaitForLeader(t, s.RPC)
			(&waitServer{t: t, s: s}).pauseBroker(paused)

			stop, ended := make(chan struct{}), make(chan struct{})
			go func() {
				defer close(ended)
				s.reapFailedEvaluations(stop)
			}()
			select {
			case <-ended:
				t.Fatal("the loop ended before the leadership")
			case <-time.After(100 * time.Millisecond):
			}
			close(stop)
			select {
			case <-ended:
			case <-time.After(20 * time.Second):
				t.Fatal("the loop goes on after the leadership")
			}
		})
	}
}
