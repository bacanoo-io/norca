// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package norca

import (
	"sync/atomic"
	"testing"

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
		// while the term of this server goes on.
		"release changed by a new leader": func(t *testing.T, s *Server) {
			snap, err := s.State().Snapshot()
			must.NoError(t, err)

			obj, rel, err := releaseObject(snap, structs.DefaultNamespace, "db")
			must.NoError(t, err)
			must.NotNil(t, rel)

			rel.Status.Phase = structs.ReleasePhaseFailed
			_, err = s.releases.writeRelease(rel, obj.ModifyIndex)
			must.NoError(t, err)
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
