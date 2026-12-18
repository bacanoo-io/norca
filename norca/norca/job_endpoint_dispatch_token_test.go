// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package norca

import (
	"errors"
	"testing"

	"github.com/hashicorp/raft"
	"github.com/shoenig/test/must"

	"github.com/bacanoo-io/norca/norca/ci"
	"github.com/bacanoo-io/norca/norca/norca/mock"
	"github.com/bacanoo-io/norca/norca/norca/state"
	"github.com/bacanoo-io/norca/norca/norca/structs"
)

// dispatchFamily is a parameterized job and the dispatched children the
// tests below put into a state store.
type dispatchFamily struct {
	parent *structs.Job
}

func newDispatchFamily() dispatchFamily {
	p := mock.BatchJob()
	p.ParameterizedJob = &structs.ParameterizedJobConfig{}
	return dispatchFamily{parent: p}
}

// child returns a dispatched job of the family; suffix keeps the IDs apart.
func (f dispatchFamily) child(suffix, token string) *structs.Job {
	c := f.parent.Copy()
	c.ID = f.parent.ID + "/dispatch-" + suffix
	c.ParentID = f.parent.ID
	c.ParameterizedJob = nil
	c.Dispatched = true
	c.DispatchIdempotencyToken = token
	return c
}

// storeWith returns a state store that holds the given jobs.
func storeWith(t *testing.T, jobs ...*structs.Job) *state.StateStore {
	t.Helper()
	store := state.TestStateStore(t)
	for i, j := range jobs {
		must.NoError(t, store.UpsertJob(structs.MsgTypeTestSetup, uint64(100+i), nil, j))
	}
	return store
}

func TestDispatchedWithToken(t *testing.T) {
	ci.Parallel(t)

	fam := newDispatchFamily()
	// a parameterized job whose ID begins with the ID of fam.parent, so its
	// children come back from the same ID prefix lookup
	cousin := newDispatchFamily()
	cousin.parent.ID = fam.parent.ID + "-nightly"

	withToken := fam.child("a", "tok-1")
	store := storeWith(t,
		fam.parent, withToken, fam.child("b", ""),
		cousin.parent, cousin.child("c", "tok-2"))

	for _, tc := range []struct {
		name      string
		namespace string
		parentID  string
		token     string
		wantID    string
	}{
		{name: "child that holds the token", namespace: fam.parent.Namespace, parentID: fam.parent.ID, token: "tok-1", wantID: withToken.ID},
		{name: "token nobody holds", namespace: fam.parent.Namespace, parentID: fam.parent.ID, token: "tok-9"},
		{name: "token of a child of a job with a longer ID", namespace: fam.parent.Namespace, parentID: fam.parent.ID, token: "tok-2"},
		{name: "same parent ID in another namespace", namespace: "elsewhere", parentID: fam.parent.ID, token: "tok-1"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, err := dispatchedWithToken(store, nil, tc.namespace, tc.parentID, tc.token)
			must.NoError(t, err)
			if tc.wantID == "" {
				must.Nil(t, got)
				return
			}
			must.NotNil(t, got)
			must.Eq(t, tc.wantID, got.ID)
		})
	}
}

func TestCheckDispatchToken(t *testing.T) {
	ci.Parallel(t)

	fam := newDispatchFamily()
	holder := fam.child("first", "shared")
	store := storeWith(t, fam.parent, holder)

	notDispatched := fam.child("x", "shared")
	notDispatched.Dispatched = false
	orphan := fam.child("y", "shared")
	orphan.ParentID = ""

	for _, tc := range []struct {
		name    string
		job     *structs.Job
		takenBy string // ID of the job the error names; "" for no error
	}{
		{name: "second child with the held token", job: fam.child("second", "shared"), takenBy: holder.ID},
		{name: "child with another token", job: fam.child("second", "own")},
		{name: "child without a token", job: fam.child("second", "")},
		{name: "the holder written again", job: holder.Copy()},
		{name: "job that is not dispatched", job: notDispatched},
		{name: "dispatched job without a parent", job: orphan},
	} {
		t.Run(tc.name, func(t *testing.T) {
			err := checkDispatchToken(store, tc.job)
			if tc.takenBy == "" {
				must.NoError(t, err)
				return
			}
			var taken *dispatchTokenTakenError
			must.True(t, errors.As(err, &taken))
			must.Eq(t, tc.takenBy, taken.job.ID)
			must.StrContains(t, err.Error(), tc.takenBy)
		})
	}
}

// TestFSM_DispatchTokenOnApply plays two job register entries into the FSM
// as two dispatches that both passed the endpoint's check would write them.
// The entry applied second must not make a job when the first took its token.
func TestFSM_DispatchTokenOnApply(t *testing.T) {
	ci.Parallel(t)

	for _, tc := range []struct {
		name             string
		firstToken       string
		secondToken      string
		secondIsRejected bool
	}{
		{name: "one token for both", firstToken: "dup", secondToken: "dup", secondIsRejected: true},
		{name: "a token each", firstToken: "one", secondToken: "two"},
		{name: "no tokens", firstToken: "", secondToken: ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fsm := testFSM(t)
			fam := newDispatchFamily()
			first := fam.child("1", tc.firstToken)
			second := fam.child("2", tc.secondToken)

			entry := func(idx uint64, job *structs.Job) *raft.Log {
				data, err := structs.Encode(structs.JobRegisterRequestType, &structs.JobRegisterRequest{
					Job:          job,
					WriteRequest: structs.WriteRequest{Namespace: job.Namespace},
				})
				must.NoError(t, err)
				return &raft.Log{Index: idx, Term: 1, Type: raft.LogCommand, Data: data}
			}

			must.Nil(t, fsm.Apply(entry(20, first)))
			result := fsm.Apply(entry(21, second))

			stored, err := fsm.State().JobByID(nil, second.Namespace, second.ID)
			must.NoError(t, err)
			if !tc.secondIsRejected {
				must.Nil(t, result)
				must.NotNil(t, stored)
				return
			}
			must.Nil(t, stored)
			resultErr, isErr := result.(error)
			must.True(t, isErr)
			var taken *dispatchTokenTakenError
			must.True(t, errors.As(resultErr, &taken))
			must.Eq(t, first.ID, taken.job.ID)
		})
	}
}

// TestJobDispatch_OneEntry checks through the endpoint that a dispatch writes
// its job and its evaluation in one Raft entry: both carry the same create
// index.
func TestJobDispatch_OneEntry(t *testing.T) {
	ci.Parallel(t)

	srv, stop := TestServer(t, func(c *Config) { c.NumSchedulers = 0 })
	t.Cleanup(stop)
	waitForStableLeadership(t, []*Server{srv})

	fam := newDispatchFamily()
	_, _, err := srv.raftApply(structs.JobRegisterRequestType, &structs.JobRegisterRequest{
		Job:          fam.parent,
		WriteRequest: structs.WriteRequest{Namespace: fam.parent.Namespace},
	})
	must.NoError(t, err)

	var out structs.JobDispatchResponse
	must.NoError(t, NewJobEndpoints(srv, nil).Dispatch(&structs.JobDispatchRequest{
		JobID:        fam.parent.ID,
		WriteRequest: structs.WriteRequest{Region: srv.Region(), Namespace: fam.parent.Namespace},
	}, &out))

	child, err := srv.State().JobByID(nil, fam.parent.Namespace, out.DispatchedJobID)
	must.NoError(t, err)
	must.NotNil(t, child)
	evals, err := srv.State().EvalsByJob(nil, fam.parent.Namespace, child.ID)
	must.NoError(t, err)
	must.Len(t, 1, evals)
	must.Eq(t, child.CreateIndex, evals[0].CreateIndex)
	must.Eq(t, out.EvalID, evals[0].ID)
}
