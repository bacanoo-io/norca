// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package norca

import (
	"testing"
	"time"

	"github.com/bacanoo-io/norca/norca/ci"
	"github.com/bacanoo-io/norca/norca/norca/mock"
	"github.com/bacanoo-io/norca/norca/norca/structs"
	"github.com/shoenig/test/must"
	"github.com/shoenig/test/wait"
)

// startLocalDeleteRegions starts the regions eu and us with federation blocks
// and waits until eu knows both regions in Serf, so that a delete check that
// asks the other regions would ask us.
func startLocalDeleteRegions(t *testing.T) (eu, us *Server) {
	t.Helper()
	servers := startFederationRegions(t, "eu", "eu", "us")
	eu, us = servers["eu"], servers["us"]
	must.Wait(t, wait.InitialSuccess(wait.BoolFunc(func() bool {
		return len(eu.Regions()) == 2
	}), wait.Timeout(10*time.Second), wait.Gap(20*time.Millisecond)))
	return eu, us
}

// nextStateIndex returns an index above every index of the server's state,
// for a write of a test straight to the state store.
func nextStateIndex(t *testing.T, s *Server) uint64 {
	t.Helper()
	index, err := s.State().LatestIndex()
	must.NoError(t, err)
	return index + 1
}

// In the regional mode a namespace delete is decided from the region's own
// jobs: the other regions are not asked, and their namespace of the same name
// stays.
func TestNamespaceDelete_FederationLocal(t *testing.T) {
	ci.Parallel(t)
	eu, us := startLocalDeleteRegions(t)

	// The caller's token is known in eu only: us would refuse it.
	token := mock.ACLManagementToken()
	must.NoError(t, eu.State().UpsertACLTokens(structs.MsgTypeTestSetup,
		nextStateIndex(t, eu), []*structs.ACLToken{token}))

	for _, s := range []*Server{eu, us} {
		ns := mock.Namespace()
		ns.Name = "team"
		must.NoError(t, s.State().UpsertNamespaces(nextStateIndex(t, s), []*structs.Namespace{ns}))
	}

	deleteTeam := func() error {
		req := &structs.NamespaceDeleteRequest{
			Namespaces:   []string{"team"},
			WriteRequest: structs.WriteRequest{Region: "eu", AuthToken: token.SecretID},
		}
		var resp structs.GenericResponse
		return eu.RPC("Namespace.DeleteNamespaces", req, &resp)
	}

	// A job of eu's team that is not dead refuses the delete.
	job := mock.Job()
	job.Namespace = "team"
	must.NoError(t, eu.State().UpsertJob(structs.MsgTypeTestSetup, nextStateIndex(t, eu), nil, job))
	must.ErrorContains(t, deleteTeam(), `namespace "team" has non-terminal jobs in regions: [eu]`)

	// Without it the delete succeeds without asking us, and us keeps its team.
	must.NoError(t, eu.State().DeleteJob(nextStateIndex(t, eu), job.Namespace, job.ID))
	must.NoError(t, deleteTeam())

	got, err := eu.State().NamespaceByName(nil, "team")
	must.NoError(t, err)
	must.Nil(t, got)
	got, err = us.State().NamespaceByName(nil, "team")
	must.NoError(t, err)
	must.NotNil(t, got)
}
