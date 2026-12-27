// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package norca

import (
	"testing"
	"time"

	"github.com/shoenig/test/must"

	"github.com/bacanoo-io/norca/norca/ci"
	"github.com/bacanoo-io/norca/norca/helper/uuid"
	"github.com/bacanoo-io/norca/norca/norca/mock"
	"github.com/bacanoo-io/norca/norca/norca/structs"
	"github.com/bacanoo-io/norca/norca/testutil"
)

// An open event stream loses the rights that its token loses, whatever they came
// from.
func TestEventStream_RightsTakenAway(t *testing.T) {
	ci.Parallel(t)
	s, _, cleanup := TestACLServer(t, func(c *Config) { c.NumSchedulers = 0 })
	defer cleanup()
	testutil.WaitForLeader(t, s.RPC)
	store := s.State()
	index := uint64(1000)
	next := func() uint64 { index++; return index }

	policy := func(rules string) *structs.ACLPolicy {
		p := &structs.ACLPolicy{Name: "read-jobs", Rules: rules}
		p.SetHash()
		return p
	}
	const readJobs = `namespace "default" { policy = "read" }`
	role := &structs.ACLRole{ID: uuid.Generate(), Name: "readers", Policies: []*structs.ACLRolePolicyLink{{Name: "read-jobs"}}}
	role.SetHash()
	put := func(id string) {
		job := mock.Job()
		job.ID = id
		must.NoError(t, store.UpsertJob(structs.JobRegisterRequestType, next(), nil, job))
	}

	takeAway := map[string]func(token *structs.ACLToken){
		"the role is deleted": func(*structs.ACLToken) {
			must.NoError(t, store.DeleteACLRolesByID(structs.ACLRolesDeleteByIDRequestType, next(), []string{role.ID}))
		},
		"the policy loses the right": func(*structs.ACLToken) {
			must.NoError(t, store.UpsertACLPolicies(structs.ACLPolicyUpsertRequestType, next(),
				[]*structs.ACLPolicy{policy(`node { policy = "read" }`)}))
		},
		"the token loses the role": func(token *structs.ACLToken) {
			token = token.Copy()
			token.Roles = nil
			token.Policies = []string{"nothing"}
			must.NoError(t, store.UpsertACLTokens(structs.ACLTokenUpsertRequestType, next(), []*structs.ACLToken{token}))
		},
		"the token is deleted": func(token *structs.ACLToken) {
			must.NoError(t, store.DeleteACLTokens(structs.ACLTokenDeleteRequestType, next(), []string{token.AccessorID}))
		},
	}
	for name, take := range takeAway {
		t.Run(name, func(t *testing.T) {
			must.NoError(t, store.UpsertACLPolicies(structs.ACLPolicyUpsertRequestType, next(), []*structs.ACLPolicy{policy(readJobs)}))
			must.NoError(t, store.UpsertACLRoles(structs.ACLRolesUpsertRequestType, next(), []*structs.ACLRole{role.Copy()}, false))
			token := &structs.ACLToken{AccessorID: uuid.Generate(), SecretID: uuid.Generate(), Type: structs.ACLClientToken,
				Roles: []*structs.ACLTokenRoleLink{{ID: role.ID}}, CreateTime: time.Now()}
			token.SetHash()
			must.NoError(t, store.UpsertACLTokens(structs.ACLTokenUpsertRequestType, next(), []*structs.ACLToken{token}))

			before, after := uuid.Generate(), uuid.Generate()
			msgs := testEventStream(t, s, token.SecretID, map[structs.Topic][]string{structs.TopicJob: {before, after}})
			put(before)
			msg := nextEventMsg(t, msgs)
			must.Nil(t, msg.Error)
			must.StrContains(t, string(msg.Event.Data), before)

			take(token)
			put(after)
			for msg = nextEventMsg(t, msgs); msg.Error == nil; msg = nextEventMsg(t, msgs) {
				must.StrNotContains(t, string(msg.Event.Data), after)
			}
			must.StrContains(t, msg.Error.Error(), "subscription closed")
		})
	}
}
