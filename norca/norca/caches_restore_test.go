// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package norca

import (
	"bytes"
	"fmt"
	"io"
	"testing"

	"github.com/shoenig/test/must"

	"github.com/bacanoo-io/norca/norca/ci"
	"github.com/bacanoo-io/norca/norca/norca/mock"
	"github.com/bacanoo-io/norca/norca/norca/structs"
)

// A restore can bring other objects under the names and the indexes that the objects of before
// had. What a server keeps of the old ones in its memory must not stand for the new ones.

// snapshotWith returns a snapshot of a state with a token that has the policy "ops", with this
// access to the nodes. Name, index and token are always the same.
func snapshotWith(t *testing.T, access string) (snapshot []byte, token *structs.ACLToken) {
	t.Helper()
	fsm := testFSM(t)
	policy := &structs.ACLPolicy{Name: "ops", Rules: fmt.Sprintf("node { policy = %q }", access)}
	policy.SetHash()
	must.NoError(t, fsm.State().UpsertACLPolicies(structs.MsgTypeTestSetup, 1000, []*structs.ACLPolicy{policy}))
	token = mock.ACLToken()
	token.AccessorID, token.SecretID = "11111111-1111-1111-1111-111111111111", "22222222-2222-2222-2222-222222222222"
	token.Policies = []string{"ops"}
	token.SetHash()
	must.NoError(t, fsm.State().UpsertACLTokens(structs.MsgTypeTestSetup, 1001, []*structs.ACLToken{token}))

	snap, err := fsm.Snapshot()
	must.NoError(t, err)
	defer snap.Release()
	var buf bytes.Buffer
	must.NoError(t, snap.Persist(&MockSink{&buf, false}))
	return buf.Bytes(), token
}

func TestRestoredState_RightsOfToken(t *testing.T) {
	ci.Parallel(t)
	s, _, cleanup := TestACLServer(t, func(c *Config) { c.NumSchedulers = 0 })
	defer cleanup()

	for _, access := range []string{"write", "read", "write"} {
		snapshot, token := snapshotWith(t, access)
		before := busAuthOf(s.State())
		must.NoError(t, s.fsm.Restore(io.NopCloser(bytes.NewReader(snapshot))))
		must.True(t, before != busAuthOf(s.State()), must.Sprint("the connections of the bus are checked again"))

		rights, err := s.ResolveToken(token.SecretID)
		must.NoError(t, err)
		must.True(t, rights.AllowNodeRead())
		must.Eq(t, access == "write", rights.AllowNodeWrite(), must.Sprintf("restored with %s", access))
	}
}

func TestRestoredState_ObjectKind(t *testing.T) {
	ci.Parallel(t)
	registry, err := newObjectRegistry()
	must.NoError(t, err)
	kind := func(required string, rate float64) *structs.ObjectKind {
		return &structs.ObjectKind{
			Group: "g.example.com", Kind: "K", ModifyIndex: 10,
			Schema: fmt.Sprintf(`{"properties": {"spec": {"type": "object", "required": [%q]}}}`, required),
			Limits: &structs.ObjectKindLimits{WriteRate: rate, WriteBurst: 1},
		}
	}

	first, err := registry.schema(kind("a", 0.001))
	must.NoError(t, err)
	again, err := registry.schema(kind("a", 0.001))
	must.NoError(t, err)
	must.True(t, first == again)
	other, err := registry.schema(kind("b", 0.001))
	must.NoError(t, err)
	must.False(t, first == other)

	must.NoError(t, registry.eco.allowWrite(kind("a", 0.001), "x"))
	must.Error(t, registry.eco.allowWrite(kind("a", 0.001), "x"))
	must.NoError(t, registry.eco.allowWrite(kind("a", 1000), "x"), must.Sprint("the limit of the kind of before"))
}
