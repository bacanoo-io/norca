// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package norca

import (
	"context"
	"sync/atomic"
	"testing"

	"github.com/hashicorp/hcl/v2"
	"github.com/shoenig/test/must"

	"github.com/bacanoo-io/norca/norca/ci"
	"github.com/bacanoo-io/norca/norca/norca/structs"
	"github.com/bacanoo-io/norca/rigger"
)

// newInterruptTest returns a check test whose server, once armed, runs
// interrupt right before the release db writes a resource.
func newInterruptTest(t *testing.T, interrupt func(t *testing.T, s *Server)) (*checkTest, *atomic.Bool) {
	t.Helper()

	eng, err := rigger.New()
	must.NoError(t, err)

	st, diags := eng.LoadStack(t.Context(), checkStackFiles, "s")
	must.False(t, diags.HasErrors(), must.Sprint(diags))

	pkg, diags := st.Package()
	must.False(t, diags.HasErrors(), must.Sprint(diags))

	armed := &atomic.Bool{}

	var srv atomic.Pointer[Server]

	r := newRegistryTestWith(t, func(c *Config) {
		c.ReleaseFromRendered = releaseFromRenderedJSON
		c.releaseBeforeApply = func(release string, _ *structs.ReleaseResourceRef) {
			if release == structs.DefaultNamespace+"/db" && armed.CompareAndSwap(true, false) {
				interrupt(t, srv.Load())
			}
		}
	})
	srv.Store(r.s)

	return &checkTest{t: t, r: r, files: pkg.Archive}, armed
}

// An apply whose release write is interrupted by a leader change (the
// release answers 503, the operation was interrupted) ends Interrupted, not
// Failed: the deployer and the UI apply an interrupted stack again, and
// take a failed one for final. The record of the stack stays not applied,
// so a check answers send.
func TestRiggerOperation_LeaderChangeInterrupts(t *testing.T) {
	ci.Parallel(t)

	tests := map[string]func(t *testing.T, s *Server){
		// The leadership term of the releases ends and the next begins: a
		// leadership lost and won again between two checks of the
		// operation, as when a restarted leader makes an election. The
		// server stays the Raft leader throughout.
		"term ended": func(_ *testing.T, s *Server) {
			s.releases.setLeader(false)
			s.releases.setLeader(true)
		},
		// The release is changed under the operation, as a new leader marks
		// it failed (failInterrupted): its next write stops at its fence,
		// while the term of this server goes on. This runs in the release
		// operation, off the goroutine of the test.
		"release changed by a new leader": func(t *testing.T, s *Server) {
			snap, err := s.State().Snapshot()
			if err != nil {
				t.Errorf("snapshot: %v", err)
				return
			}

			obj, rel, err := releaseObject(snap, structs.DefaultNamespace, "db")
			if err != nil || rel == nil {
				t.Errorf("the release db: %v, %v", rel, err)
				return
			}

			rel.Status.Phase = structs.ReleasePhaseFailed
			if _, err := s.releases.writeRelease(rel, obj.ModifyIndex); err != nil {
				t.Errorf("the write of the release db: %v", err)
			}
		},
	}

	for name, interrupt := range tests {
		t.Run(name, func(t *testing.T) {
			ci.Parallel(t)

			c, armed := newInterruptTest(t, interrupt)

			armed.Store(true)

			op := c.runToEnd("Rigger.StackApply", "")
			must.False(t, armed.Load(), must.Sprint("the release db was not interrupted"))
			must.Eq(t, riggerOpInterrupted, op.Status.Phase, must.Sprint(op.Status.Error))
			must.StrContains(t, op.Status.Error, "apply the stack again")
			must.StrContains(t, op.Status.Error, "interrupted by a leader change")

			rec := c.record()
			must.NotNil(t, rec)
			must.False(t, rec.Succeeded)
			must.Eq(t, op.Name, rec.Operation)
			must.Eq(t, "send/failed", c.answer(""))
		})
	}
}

// The parts of the decision of an interruption, each alone: the loss the
// server saw, the term that ended with no release write in flight (no
// release said so), a release write that said so; and none.
func TestRiggerOperation_InterruptedBy(t *testing.T) {
	ci.Parallel(t)

	open := make(chan struct{})
	closed := make(chan struct{})
	close(closed)

	ended, end := context.WithCancel(context.Background())
	end()

	going, stop := context.WithCancel(context.Background())
	t.Cleanup(stop)

	tests := []struct {
		name           string
		lost           <-chan struct{}
		term           context.Context
		releaseStopped bool
		want           bool
	}{
		{name: "lost", lost: closed, term: going, want: true},
		{name: "term ended", lost: open, term: ended, want: true},
		{name: "release write stopped", lost: open, term: going, releaseStopped: true, want: true},
		{name: "none", lost: open, term: going},
		{name: "no term", lost: open},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			must.Eq(t, tc.want, riggerOperationInterrupted(tc.lost, tc.term, tc.releaseStopped))
		})
	}
}

// A release write stopped by a leader change is found in any diagnostic of
// an apply, in its summary or its detail, not only in the first error the
// text of the diagnostics keeps.
func TestRiggerOperation_DiagsInterrupted(t *testing.T) {
	ci.Parallel(t)

	other := &hcl.Diagnostic{Severity: hcl.DiagError, Summary: "Apply stopped", Detail: "release default/app: invalid"}
	stopped := "release default/db: RPC Error:: 503,release \"db\": " + errReleaseInterrupted.Error()

	must.False(t, riggerDiagsInterrupted(hcl.Diagnostics{other}))
	must.True(t, riggerDiagsInterrupted(hcl.Diagnostics{other, {Severity: hcl.DiagError, Summary: "Apply stopped", Detail: stopped}}))
	must.True(t, riggerDiagsInterrupted(hcl.Diagnostics{other, {Severity: hcl.DiagError, Summary: stopped}}))
	must.StrNotContains(t, diagsText(hcl.Diagnostics{other, {Severity: hcl.DiagError, Summary: stopped}}), errReleaseInterrupted.Error(),
		must.Sprint("the text keeps the first error only: the check reads each diagnostic"))
}

// The end of an operation that the new leader marked Interrupted meanwhile
// does not overwrite it: the late end writes nothing, neither its phase
// nor the record of the stack.
func TestRiggerOperation_LateEndKeepsInterrupted(t *testing.T) {
	ci.Parallel(t)

	r := riggerOpTest(t)

	const name = "shop-late-end"

	op := r.runningOperation(name)

	_, obj, err := r.s.riggerOperation(op.Namespace, name)
	must.NoError(t, err)

	// The new leader's operator marks it, as it does an operation no
	// server runs.
	must.NoError(t, r.s.finishRiggerOperation(op.Namespace, name, func(st *RiggerOperationStatus) {
		st.Phase, st.Error = riggerOpInterrupted, "the server that ran it is no longer the leader"
	}, riggerRecordNotApplied(op)))

	_, marked, err := r.s.riggerOperation(op.Namespace, name)
	must.NoError(t, err)

	applied := &structs.RiggerStackRecord{PackageDigest: "sha256:p", ValuesHash: "sha256:v", EvaluationDigest: "sha256:e"}
	r.s.writeRiggerOperationEnd(op, obj, riggerOperationEnd{applied: applied})

	phase, got := r.operationPhase(name)
	must.Eq(t, riggerOpInterrupted, phase)
	must.Eq(t, "the server that ran it is no longer the leader", got.Status.Error)

	_, now, err := r.s.riggerOperation(op.Namespace, name)
	must.NoError(t, err)
	must.Eq(t, marked.ModifyIndex, now.ModifyIndex, must.Sprint("the late end wrote the operation"))

	rec, err := r.s.State().RiggerStackRecord(nil, op.Namespace, "shop")
	must.NoError(t, err)
	must.NotNil(t, rec)
	must.False(t, rec.Succeeded)
}

// A server without a leadership term of the releases (elected, its term not
// begun yet) does not start an operation: it answers 503, retry.
func TestRiggerOperation_StartNeedsTerm(t *testing.T) {
	ci.Parallel(t)

	c := newCheckTest(t)
	c.run("Rigger.StackApply", "")

	c.r.s.releases.setLeader(false)
	t.Cleanup(func() { c.r.s.releases.setLeader(true) })

	var resp RiggerOperationResponse

	err := c.r.s.RPC("Rigger.StackApply", &RiggerStackRequest{
		Files:        c.files,
		WriteRequest: structs.WriteRequest{Region: "global", Namespace: structs.DefaultNamespace, AuthToken: c.r.token},
	}, &resp)
	must.ErrorContains(t, err, "503")
	must.ErrorContains(t, err, releaseNotLeaderMessage)
}
