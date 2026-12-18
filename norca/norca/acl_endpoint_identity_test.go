// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package norca

import (
	"testing"

	msgpackrpc "github.com/hashicorp/net-rpc-msgpackrpc"
	"github.com/shoenig/test/must"

	"github.com/bacanoo-io/norca/norca/ci"
	"github.com/bacanoo-io/norca/norca/norca/mock"
	"github.com/bacanoo-io/norca/norca/norca/structs"
	"github.com/bacanoo-io/norca/norca/testutil"
)

// TestACL_Policies_WorkloadIdentity asserts that a workload identity lists
// and reads the policies bound to the job of its allocation, and no other.
func TestACL_Policies_WorkloadIdentity(t *testing.T) {
	ci.Parallel(t)

	s, _, cleanup := TestACLServer(t, nil)
	defer cleanup()
	codec := rpcClient(t, s)
	testutil.WaitForLeader(t, s.RPC)

	store := s.fsm.State()
	alloc := mock.Alloc()
	alloc.ClientStatus = structs.AllocClientStatusRunning
	must.NoError(t, store.UpsertAllocs(structs.MsgTypeTestSetup, 1000, []*structs.Allocation{alloc}))
	idToken, _, err := s.encrypter.SignClaims(alloc.ToTaskIdentityClaims(nil, "web"))
	must.NoError(t, err)

	bound := mock.ACLPolicy()
	bound.Name = "job-policy"
	bound.JobACL = &structs.JobACL{Namespace: alloc.Namespace, JobID: alloc.JobID}
	bound.SetHash()
	other := mock.ACLPolicy()
	other.Name = "other-policy"
	must.NoError(t, store.UpsertACLPolicies(structs.MsgTypeTestSetup, 1001, []*structs.ACLPolicy{bound, other}))

	listReq := &structs.ACLPolicyListRequest{QueryOptions: structs.QueryOptions{
		Region: "global", AuthToken: idToken}}
	var listResp structs.ACLPolicyListResponse
	must.NoError(t, msgpackrpc.CallWithCodec(codec, "ACL.ListPolicies", listReq, &listResp))
	must.Len(t, 1, listResp.Policies)
	must.Eq(t, bound.Name, listResp.Policies[0].Name)

	getReq := &structs.ACLPolicySpecificRequest{Name: bound.Name, QueryOptions: structs.QueryOptions{
		Region: "global", AuthToken: idToken}}
	var getResp structs.SingleACLPolicyResponse
	must.NoError(t, msgpackrpc.CallWithCodec(codec, "ACL.GetPolicy", getReq, &getResp))
	must.NotNil(t, getResp.Policy)
	must.Eq(t, bound.Name, getResp.Policy.Name)

	getReq.Name = other.Name
	err = msgpackrpc.CallWithCodec(codec, "ACL.GetPolicy", getReq, &getResp)
	must.EqError(t, err, structs.ErrPermissionDenied.Error())
}
