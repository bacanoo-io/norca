// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package structs

import (
	"testing"

	"github.com/shoenig/test/must"
)

// A node pool comes after the quotas and before the namespaces, which can
// name it in their node pool configuration, and so before the jobs that run
// in it.
func TestReleaseResourceTypeOrder_NodePool(t *testing.T) {
	must.Eq(t, "node-pool", ReleaseResourceNodePool)
	order := []string{
		ReleaseResourceQuota, ReleaseResourceNodePool, ReleaseResourceNamespace, ReleaseResourceACLPolicy,
		ReleaseResourceACLRole, ReleaseResourceACLAuthMethod, ReleaseResourceACLBindingRule,
		ReleaseResourceVariable, ReleaseResourceObjectKind, ReleaseResourceAdmissionPolicy,
		ReleaseResourceExternalService, ReleaseResourceObject, ReleaseResourceJob,
	}
	for i := 1; i < len(order); i++ {
		must.Less(t, ReleaseResourceTypeOrder(order[i]), ReleaseResourceTypeOrder(order[i-1]),
			must.Sprintf("%s must come before %s", order[i-1], order[i]))
	}
}

func TestReleaseResource_NodePool(t *testing.T) {
	pool := &ReleaseResource{Type: ReleaseResourceNodePool, NodePool: &NodePool{
		Name: "gpu", Meta: map[string]string{"tier": "gpu"}, Hash: []byte{1},
	}}
	must.NoError(t, pool.Validate())
	must.Eq(t, &ReleaseResourceRef{Type: ReleaseResourceNodePool, Name: "gpu"}, pool.Ref())

	cp := pool.Copy()
	cp.NodePool.Meta["tier"] = "cpu"
	cp.NodePool.Hash[0] = 2
	must.Eq(t, "gpu", pool.NodePool.Meta["tier"])
	must.Eq(t, []byte{1}, pool.NodePool.Hash)

	cases := []struct {
		name    string
		res     *ReleaseResource
		wantErr string
	}{
		{
			name:    "no name",
			res:     &ReleaseResource{Type: ReleaseResourceNodePool, NodePool: &NodePool{}},
			wantErr: "no payload or no name",
		},
		{
			name:    "the built-in pool all",
			res:     &ReleaseResource{Type: ReleaseResourceNodePool, NodePool: &NodePool{Name: NodePoolAll}},
			wantErr: `the node pool "all" is built in`,
		},
		{
			name:    "the built-in pool default",
			res:     &ReleaseResource{Type: ReleaseResourceNodePool, NodePool: &NodePool{Name: NodePoolDefault}},
			wantErr: `the node pool "default" is built in`,
		},
		{
			name: "two payloads",
			res: &ReleaseResource{Type: ReleaseResourceNodePool, NodePool: &NodePool{Name: "gpu"},
				Namespace: &Namespace{Name: "gpu"}},
			wantErr: "exactly one payload",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			must.ErrorContains(t, tc.res.Validate(), tc.wantErr)
		})
	}
}
