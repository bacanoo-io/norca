// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package norca

import (
	"net/http"
	"testing"
	"time"

	"github.com/bacanoo-io/norca/norca/ci"
	"github.com/bacanoo-io/norca/norca/norca/mock"
	"github.com/bacanoo-io/norca/norca/norca/structs"
	"github.com/bacanoo-io/norca/norca/testutil"
	"github.com/shoenig/test/must"
)

// TestMTLSEndpoint_ActivateErrors checks the refusals of MTLS.ActivateCA:
// nothing prepared (400), a root_id that is not the prepared CA (409), and a
// token without management (permission denied, 403), which also may not
// prepare.
func TestMTLSEndpoint_ActivateErrors(t *testing.T) {
	ci.Parallel(t)

	srv, root, cleanup := TestACLServer(t, func(c *Config) {
		c.NumSchedulers = 0
		c.mtlsCAInterval = time.Hour
	})
	defer cleanup()
	testutil.WaitForLeader(t, srv.RPC)
	first := waitForMTLSRoot(t, srv)
	operator := mock.CreatePolicyAndToken(t, srv.State(), 1001, "operator-write", `operator { policy = "write" }`)

	activate := func(token, rootID string) (*structs.MTLSRotateResponse, error) {
		var reply structs.MTLSRotateResponse
		err := srv.RPC("MTLS.ActivateCA", &structs.MTLSActivateRequest{
			RootID: rootID, WriteRequest: structs.WriteRequest{Region: "global", AuthToken: token}}, &reply)
		return &reply, err
	}
	prepare := func(token string) (*structs.MTLSRotateResponse, error) {
		var reply structs.MTLSRotateResponse
		err := srv.RPC("MTLS.PrepareCA", &structs.MTLSPrepareRequest{
			WriteRequest: structs.WriteRequest{Region: "global", AuthToken: token}}, &reply)
		return &reply, err
	}

	_, err := activate(root.SecretID, "")
	code, msg, ok := structs.CodeFromRPCCodedErr(err)
	must.True(t, ok, must.Sprint(err))
	must.Eq(t, http.StatusBadRequest, code)
	must.Eq(t, "no prepared certificate authority", msg)

	_, err = prepare(operator.SecretID)
	must.EqError(t, err, structs.ErrPermissionDenied.Error())
	prepared, err := prepare(root.SecretID)
	must.NoError(t, err)

	_, err = activate(root.SecretID, first.ID)
	code, msg, ok = structs.CodeFromRPCCodedErr(err)
	must.True(t, ok, must.Sprint(err))
	must.Eq(t, http.StatusConflict, code)
	must.Eq(t, "the prepared certificate authority is "+prepared.RootID+", not "+first.ID, msg)

	_, err = activate(operator.SecretID, prepared.RootID)
	must.EqError(t, err, structs.ErrPermissionDenied.Error())

	// Nothing changed by the refusals.
	roots := mtlsRoots(t, srv)
	must.Eq(t, first.ID, roots.ActiveRootID)
	must.Len(t, 2, roots.Roots)

	reply, err := activate(root.SecretID, prepared.RootID)
	must.NoError(t, err)
	must.Eq(t, prepared.RootID, reply.RootID)
	must.Eq(t, prepared.RootID, mtlsRoots(t, srv).ActiveRootID)
}
