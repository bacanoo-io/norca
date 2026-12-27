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

// A search and a list of the volumes in all namespaces show what lies in the
// namespaces that the token may read. The right in one of them is enough to ask.
func TestAllNamespaces_ShowsReadableOnly(t *testing.T) {
	ci.Parallel(t)
	s, _, cleanup := TestACLServer(t, func(c *Config) { c.NumSchedulers = 0 })
	defer cleanup()
	testutil.WaitForLeader(t, s.RPC)
	codec := rpcClient(t, s)
	store := s.fsm.State()

	// One object of each kind per namespace, with IDs of the same prefix.
	const prefix = "abcdabcd"
	must.NoError(t, store.UpsertNamespaces(1000, []*structs.Namespace{{Name: "mine"}, {Name: "other"}}))
	id := map[string]string{
		"mine":  prefix + "-0000-0000-0000-000000000001",
		"other": prefix + "-0000-0000-0000-000000000002",
	}
	index := uint64(1000)
	next := func() uint64 { index++; return index }
	for namespace, id := range id {
		job := mock.Job()
		job.Namespace, job.ID = namespace, id
		must.NoError(t, store.UpsertJob(structs.MsgTypeTestSetup, next(), nil, job))
		eval := mock.Eval()
		eval.Namespace, eval.ID, eval.JobID = namespace, id, job.ID
		must.NoError(t, store.UpsertEvals(structs.MsgTypeTestSetup, next(), []*structs.Evaluation{eval}))
		alloc := mock.Alloc()
		alloc.Namespace, alloc.ID, alloc.Job, alloc.JobID, alloc.EvalID = namespace, id, job, job.ID, eval.ID
		must.NoError(t, store.UpsertAllocs(structs.MsgTypeTestSetup, next(), []*structs.Allocation{alloc}))
		deployment := mock.Deployment()
		deployment.Namespace, deployment.ID, deployment.JobID = namespace, id, job.ID
		must.NoError(t, store.UpsertDeployment(next(), deployment))
		policy := mock.ScalingPolicy()
		policy.ID, policy.Target[structs.ScalingTargetNamespace] = id, namespace
		must.NoError(t, store.UpsertScalingPolicies(next(), []*structs.ScalingPolicy{policy}))
		must.NoError(t, store.UpsertCSIVolume(next(), []*structs.CSIVolume{{ID: id, Namespace: namespace, PluginID: "minnie"}}))
	}

	tokens := map[string]*structs.ACLToken{
		"the right in one namespace": mock.CreatePolicyAndToken(t, store, next(), "one", `namespace "mine" { policy = "read" }`),
		"a deny rule": mock.CreatePolicyAndToken(t, store, next(), "deny",
			`namespace "*" { policy = "read" } namespace "other" { policy = "deny" }`),
	}
	everything := mock.CreatePolicyAndToken(t, store, next(), "all", `namespace "*" { policy = "read" }`)
	query := func(token *structs.ACLToken) structs.QueryOptions {
		return structs.QueryOptions{Region: "global", Namespace: structs.AllNamespacesSentinel, AuthToken: token.SecretID}
	}
	volumes := func(token *structs.ACLToken) []string {
		var resp structs.CSIVolumeListResponse
		must.NoError(t, msgpackrpc.CallWithCodec(codec, "CSIVolume.List",
			&structs.CSIVolumeListRequest{QueryOptions: query(token)}, &resp))
		var ids []string
		for _, vol := range resp.Volumes {
			ids = append(ids, vol.ID)
		}
		return ids
	}
	search := func(token *structs.ACLToken, context structs.Context) []string {
		var resp structs.SearchResponse
		must.NoError(t, msgpackrpc.CallWithCodec(codec, "Search.PrefixSearch",
			&structs.SearchRequest{Prefix: prefix, Context: context, QueryOptions: query(token)}, &resp))
		return resp.Matches[context]
	}
	fuzzy := func(token *structs.ACLToken, context structs.Context) []string {
		var resp structs.FuzzySearchResponse
		must.NoError(t, msgpackrpc.CallWithCodec(codec, "Search.FuzzySearch",
			&structs.FuzzySearchRequest{Text: prefix, Context: context, QueryOptions: query(token)}, &resp))
		var ids []string
		for _, match := range resp.Matches[context] {
			ids = append(ids, match.ID)
		}
		return ids
	}

	both := []string{id["mine"], id["other"]}
	for name, token := range tokens {
		t.Run(name, func(t *testing.T) {
			must.Eq(t, []string{id["mine"]}, volumes(token))
			for _, context := range []structs.Context{structs.Jobs, structs.Evals, structs.Allocs, structs.Deployments,
				structs.Volumes} {
				must.Eq(t, []string{id["mine"]}, search(token, context), must.Sprint(context))
			}
			for _, context := range []structs.Context{structs.Evals, structs.Deployments, structs.Volumes} {
				must.Eq(t, []string{id["mine"]}, fuzzy(token, context), must.Sprint(context))
			}
		})
	}
	must.SliceContainsAll(t, both, volumes(everything))
	must.SliceContainsAll(t, both, search(everything, structs.Volumes))
	must.SliceContainsAll(t, both, search(everything, structs.Evals))
}
