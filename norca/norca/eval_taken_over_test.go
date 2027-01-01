// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package norca

import (
	"fmt"
	"testing"
	"time"

	"github.com/shoenig/test/must"
	"github.com/shoenig/test/wait"

	"github.com/bacanoo-io/norca/norca/ci"
	"github.com/bacanoo-io/norca/norca/helper/uuid"
	"github.com/bacanoo-io/norca/norca/norca/mock"
	"github.com/bacanoo-io/norca/norca/norca/state"
	"github.com/bacanoo-io/norca/norca/norca/structs"
	"github.com/bacanoo-io/norca/norca/testutil"
)

// stepServer is a server whose only worker goes on when the test says so. A node has room for
// one allocation of its job.
type stepServer struct {
	*waitServer
	w   *Worker
	job *structs.Job
}

func newStepServer(t *testing.T) *stepServer {
	s, cleanup := TestServer(t, func(c *Config) {
		c.NumSchedulers = 0
		c.EvalNackInitialReenqueueDelay = 0
	})
	t.Cleanup(cleanup)
	testutil.WaitForLeader(t, s.RPC)
	w := newWorker(s.shutdownCtx, s, getSchedulerWorkerPoolArgsFromConfigLocked(s.config).Copy())
	job := mock.MinJob()
	job.Priority = structs.JobDefaultPriority
	job.TaskGroups[0].Tasks[0].Resources.CPU = 3000
	return &stepServer{waitServer: &waitServer{t: t, s: s}, w: w, job: job}
}

// scaled returns the job with another count.
func (p *stepServer) scaled(count int) *structs.Job {
	job := p.job.Copy()
	job.TaskGroups[0].Count = count
	return job
}

// take gives the worker the next evaluation.
func (p *stepServer) take() (*structs.Evaluation, string) {
	p.t.Helper()
	eval, token, err := p.s.evalBroker.Dequeue([]string{structs.JobTypeService}, 10*time.Second)
	must.NoError(p.t, err)
	must.NotNil(p.t, eval)
	return eval, token
}

func (p *stepServer) snapshot() *state.StateSnapshot {
	p.t.Helper()
	snap, err := p.s.State().Snapshot()
	must.NoError(p.t, err)
	return snap
}

// process lets the scheduler work on the evaluation, with the state of now.
func (p *stepServer) process(eval *structs.Evaluation, token string) error {
	p.t.Helper()
	return p.w.invokeScheduler(p.snapshot(), eval, token)
}

// next takes an evaluation, and is done with it.
func (p *stepServer) next() *structs.Evaluation {
	p.t.Helper()
	eval, token := p.take()
	must.NoError(p.t, p.process(eval, token))
	must.NoError(p.t, p.s.evalBroker.Ack(eval.ID, token))
	return eval
}

func (p *stepServer) status(id string) string {
	p.t.Helper()
	eval, err := p.s.State().EvalByID(nil, id)
	must.NoError(p.t, err)
	must.NotNil(p.t, eval)
	return eval.Status
}

func (p *stepServer) placed() int {
	p.t.Helper()
	allocs, err := p.s.State().AllocsByJob(nil, p.job.Namespace, p.job.ID, true)
	must.NoError(p.t, err)
	n := 0
	for _, alloc := range allocs {
		if !alloc.TerminalStatus() {
			n++
		}
	}
	return n
}

// wokenAndCancelled returns the evaluation of work that waited for a node. A node came while
// another evaluation of the job was with the worker, and that one placed everything. So the state
// has cancelled the first one, and the worker has it now. meanwhile runs while the worker has the
// other one, which does not see it.
func (p *stepServer) wokenAndCancelled(meanwhile func()) (*structs.Evaluation, string) {
	p.t.Helper()
	testRegisterNode(p.t, p.s, mock.Node())
	p.register(p.scaled(2))
	p.next()
	p.blocked()
	waiting := p.s.blockedEvals.Evals()[0]

	p.register(p.scaled(1))
	other, token := p.take()
	testRegisterNode(p.t, p.s, mock.Node())
	must.Wait(p.t, wait.InitialSuccess(
		wait.BoolFunc(func() bool { return p.s.evalBroker.HasNext(p.job.Namespace, p.job.ID) }),
		wait.Timeout(10*time.Second), wait.Gap(5*time.Millisecond)))
	snap := p.snapshot()
	meanwhile()
	must.NoError(p.t, p.w.invokeScheduler(snap, other, token))
	must.NoError(p.t, p.s.evalBroker.Ack(other.ID, token))
	must.Eq(p.t, structs.EvalStatusCancelled, p.status(waiting.ID))

	eval, token := p.take()
	must.Eq(p.t, waiting.ID, eval.ID)
	return eval, token
}

// everythingFits lets nodes come for the count, and asserts that the work that waits is placed.
func (p *stepServer) everythingFits(count int) {
	p.t.Helper()
	p.blocked()
	for range count {
		testRegisterNode(p.t, p.s, mock.Node())
	}
	p.next()
	must.Eq(p.t, count, p.placed())
	must.Zero(p.t, p.s.blockedEvals.Stats().TotalBlocked)
}

// TestWorker_CancelledEvalIsDone: an evaluation that was cancelled while it was at the broker
// cannot place what a later change of the job asks for. The evaluation of that change is next, so
// the worker is done with the cancelled one, which stays cancelled, and the work is not forgotten.
func TestWorker_CancelledEvalIsDone(t *testing.T) {
	ci.Parallel(t)
	for name, change := range map[string]func(*structs.Job){
		"it waits for the same": func(*structs.Job) {},
		// The worker writes the evaluation first then
		"it waits for more": func(job *structs.Job) {
			more := job.TaskGroups[0].Copy()
			more.Name, more.Count = "more", 1
			job.TaskGroups = append(job.TaskGroups, more)
		},
	} {
		t.Run(name, func(t *testing.T) {
			p := newStepServer(t)
			eval, token := p.wokenAndCancelled(func() {})
			job := p.scaled(4)
			change(job)
			p.register(job)

			must.NoError(t, p.process(eval, token))
			must.Eq(t, structs.EvalStatusCancelled, p.status(eval.ID))
			must.Zero(t, p.s.blockedEvals.Stats().TotalBlocked)
			must.NoError(t, p.s.evalBroker.Ack(eval.ID, token))

			must.NotEq(t, eval.ID, p.next().ID)
			p.everythingFits(3 + len(job.TaskGroups))
		})
	}
}

// TestWorker_CancelledEvalIsNeeded: no other evaluation of the job is next, so the cancelled one
// is not given up. It comes again until one is there.
func TestWorker_CancelledEvalIsNeeded(t *testing.T) {
	ci.Parallel(t)

	t.Run("the next one comes late", func(t *testing.T) {
		p := newStepServer(t)
		eval, token := p.wokenAndCancelled(func() {})
		p.apply(structs.JobRegisterRequestType, &structs.JobRegisterRequest{
			Job: p.scaled(4), WriteRequest: structs.WriteRequest{Namespace: p.job.Namespace}})
		must.ErrorContains(t, p.process(eval, token), "evaluation not blocked")
		must.NoError(t, p.s.evalBroker.Nack(eval.ID, token))

		again, token := p.take()
		must.Eq(t, eval.ID, again.ID)
		p.register(p.scaled(4))
		must.NoError(t, p.process(again, token))
		must.NoError(t, p.s.evalBroker.Ack(again.ID, token))
		p.next()
		p.everythingFits(4)
	})

	// Of those that wait the broker keeps the one with the highest priority. The other one is
	// still pending in the state then, but nobody works on it.
	t.Run("the next one was dropped", func(t *testing.T) {
		p := newStepServer(t)
		var dropped string
		eval, token := p.wokenAndCancelled(func() {
			job := p.scaled(4)
			job.Priority = p.job.Priority - 10
			resp := &structs.JobRegisterResponse{}
			must.NoError(t, p.s.RPC("Job.Register", &structs.JobRegisterRequest{Job: job,
				WriteRequest: structs.WriteRequest{Region: "global", Namespace: job.Namespace}}, resp))
			dropped = resp.EvalID
		})
		must.False(t, p.s.evalBroker.HasNext(p.job.Namespace, p.job.ID))
		must.Eq(t, structs.EvalStatusPending, p.status(dropped))
		must.ErrorContains(t, p.process(eval, token), "evaluation not blocked")
	})
}

// TestEvalEndpoint_TakenOver: only an evaluation that ended well or was cancelled is taken over, and
// only by one of its own job that is next.
func TestEvalEndpoint_TakenOver(t *testing.T) {
	ci.Parallel(t)
	s, cleanup := TestServer(t, func(c *Config) { c.NumSchedulers = 0 })
	t.Cleanup(cleanup)
	testutil.WaitForLeader(t, s.RPC)

	next := func(*structs.Evaluation) {}
	none := func(e *structs.Evaluation) { e.ID = "" }
	otherJob := func(e *structs.Evaluation) { e.JobID += "-other" }
	otherNamespace := func(e *structs.Evaluation) { e.Namespace += "-other" }
	later := func(e *structs.Evaluation) { e.WaitUntil = time.Now().Add(time.Hour) }
	const notBlocked = "evaluation not blocked"

	for i, c := range []struct {
		name    string
		stored  string
		other   func(*structs.Evaluation)
		err     string
		tracked int
	}{
		{"cancelled, one is next", structs.EvalStatusCancelled, next, "", 0},
		{"complete, one is next", structs.EvalStatusComplete, next, "", 0},
		{"failed, one is next", structs.EvalStatusFailed, next, notBlocked, 0},
		{"pending, one is next", structs.EvalStatusPending, next, notBlocked, 0},
		{"cancelled, none is next", structs.EvalStatusCancelled, none, notBlocked, 0},
		{"complete, none is next", structs.EvalStatusComplete, none, notBlocked, 0},
		{"cancelled, one of another job", structs.EvalStatusCancelled, otherJob, notBlocked, 0},
		{"cancelled, one of another namespace", structs.EvalStatusCancelled, otherNamespace, notBlocked, 0},
		{"cancelled, one for later", structs.EvalStatusCancelled, later, notBlocked, 0},
		{"blocked, one is next", structs.EvalStatusBlocked, next, "", 1},
	} {
		t.Run(c.name, func(t *testing.T) {
			queue := fmt.Sprint("queue", i) // each case has its own
			eval := mock.Eval()
			eval.Type, eval.Status = queue, structs.EvalStatusBlocked
			s.evalBroker.Enqueue(eval)
			out, token, err := s.evalBroker.Dequeue([]string{queue}, 10*time.Second)
			must.NoError(t, err)
			must.Eq(t, eval.ID, out.ID)

			other := eval.Copy()
			other.ID, other.Status = uuid.Generate(), structs.EvalStatusPending
			if c.other(other); other.ID != "" {
				s.evalBroker.Enqueue(other)
			}
			stored := eval.Copy()
			stored.Status = c.stored
			must.NoError(t, s.State().UpsertEvals(structs.MsgTypeTestSetup, 1000+uint64(i), []*structs.Evaluation{stored}))

			before := s.blockedEvals.Stats().TotalBlocked
			req := &structs.EvalUpdateRequest{Evals: []*structs.Evaluation{eval.Copy()}, EvalToken: "another",
				WriteRequest: structs.WriteRequest{Region: "global"}}
			must.ErrorContains(t, s.RPC("Eval.Reblock", req, &structs.GenericResponse{}), ErrTokenMismatch.Error())
			req.EvalToken = token
			err = s.RPC("Eval.Reblock", req, &structs.GenericResponse{})
			if c.err == "" {
				must.NoError(t, err)
			} else {
				must.ErrorContains(t, err, c.err)
			}
			must.Eq(t, before+c.tracked, s.blockedEvals.Stats().TotalBlocked)

			// The worker may write how it ended in any case
			req.Evals[0] = eval.Copy()
			req.Evals[0].Status = structs.EvalStatusComplete
			req.Evals[0].StatusDescription = "the end"
			must.NoError(t, s.RPC("Eval.Update", req, &structs.GenericResponse{}))
			got, err := s.State().EvalByID(nil, eval.ID)
			must.NoError(t, err)
			must.Eq(t, "the end", got.StatusDescription)
		})
	}
}
