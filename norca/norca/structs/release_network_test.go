// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package structs

import (
	"testing"

	"github.com/shoenig/test/must"
)

// The network policies and the service intentions of a release are applied
// after the ACL kinds and before the Variables, so they exist before the
// jobs they restrict start.
func TestReleaseResourceTypeOrder_NetworkKinds(t *testing.T) {
	must.Eq(t, "admin-network-policy", ReleaseResourceAdminNetworkPolicy)
	must.Eq(t, "network-policy", ReleaseResourceNetworkPolicy)
	must.Eq(t, "service-intention", ReleaseResourceServiceIntention)
	order := []string{
		ReleaseResourceQuota, ReleaseResourceNodePool, ReleaseResourceNamespace, ReleaseResourceACLPolicy,
		ReleaseResourceACLRole, ReleaseResourceACLAuthMethod, ReleaseResourceACLBindingRule,
		ReleaseResourceAdminNetworkPolicy, ReleaseResourceNetworkPolicy, ReleaseResourceServiceIntention,
		ReleaseResourceVariable, ReleaseResourceObjectKind, ReleaseResourceAdmissionPolicy,
		ReleaseResourceExternalService, ReleaseResourceObject, ReleaseResourceJob,
	}
	for i := 1; i < len(order); i++ {
		must.Less(t, ReleaseResourceTypeOrder(order[i]), ReleaseResourceTypeOrder(order[i-1]),
			must.Sprintf("%s must come before %s", order[i-1], order[i]))
	}
}

// A network policy is named by its namespace and name, an admin network
// policy by its name, and an intention, which has no name, by its key: the
// namespace, the source namespace (the namespace when it has none), the
// source and the destination.
func TestReleaseResource_RefOfNetworkKinds(t *testing.T) {
	np := &ReleaseResource{Type: ReleaseResourceNetworkPolicy, NetworkPolicy: &NetworkPolicy{Name: "db", Namespace: "prod"}}
	must.Eq(t, &ReleaseResourceRef{Type: ReleaseResourceNetworkPolicy, Namespace: "prod", Name: "db"}, np.Ref())

	admin := &ReleaseResource{Type: ReleaseResourceAdminNetworkPolicy, AdminNetworkPolicy: &AdminNetworkPolicy{Name: "metadata"}}
	must.Eq(t, &ReleaseResourceRef{Type: ReleaseResourceAdminNetworkPolicy, Name: "metadata"}, admin.Ref())

	intention := &ReleaseResource{Type: ReleaseResourceServiceIntention, ServiceIntention: &ServiceIntention{
		Namespace: "prod", Source: "web", Destination: "db", Action: "allow", Description: "web to db",
	}}
	must.Eq(t, &ReleaseResourceRef{Type: ReleaseResourceServiceIntention, Namespace: "prod", Name: "prod/web/db"}, intention.Ref())
	intention.ServiceIntention.SourceNamespace = "*"
	must.Eq(t, "*/web/db", intention.Ref().Name)

	// The action and the description are not part of the identity.
	other := intention.Copy()
	other.ServiceIntention.Action, other.ServiceIntention.Description = "deny", "changed"
	must.Eq(t, intention.Ref(), other.Ref())
}

func TestReleaseResource_ValidateNetworkKinds(t *testing.T) {
	cases := []struct {
		name    string
		res     *ReleaseResource
		wantErr string
	}{
		{
			name: "network policy",
			res:  &ReleaseResource{Type: ReleaseResourceNetworkPolicy, NetworkPolicy: &NetworkPolicy{Name: "db"}},
		},
		{
			name:    "network policy without a name",
			res:     &ReleaseResource{Type: ReleaseResourceNetworkPolicy, NetworkPolicy: &NetworkPolicy{}},
			wantErr: "no payload or no name",
		},
		{
			name: "admin network policy",
			res:  &ReleaseResource{Type: ReleaseResourceAdminNetworkPolicy, AdminNetworkPolicy: &AdminNetworkPolicy{Name: "x"}},
		},
		{
			name:    "admin network policy without a name",
			res:     &ReleaseResource{Type: ReleaseResourceAdminNetworkPolicy, AdminNetworkPolicy: &AdminNetworkPolicy{}},
			wantErr: "no payload or no name",
		},
		{
			name: "intention",
			res: &ReleaseResource{Type: ReleaseResourceServiceIntention, ServiceIntention: &ServiceIntention{
				Source: "web", Destination: "db",
			}},
		},
		{
			name: "intention without a source",
			res: &ReleaseResource{Type: ReleaseResourceServiceIntention, ServiceIntention: &ServiceIntention{
				Destination: "db",
			}},
			wantErr: "no source or no destination",
		},
		{
			name: "intention without a destination",
			res: &ReleaseResource{Type: ReleaseResourceServiceIntention, ServiceIntention: &ServiceIntention{
				Source: "web",
			}},
			wantErr: "no source or no destination",
		},
		{
			name: "two payloads",
			res: &ReleaseResource{Type: ReleaseResourceNetworkPolicy, NetworkPolicy: &NetworkPolicy{Name: "db"},
				AdminNetworkPolicy: &AdminNetworkPolicy{Name: "db"}},
			wantErr: "exactly one payload",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			err := tc.res.Validate()
			if tc.wantErr == "" {
				must.NoError(t, err)
				return
			}
			must.ErrorContains(t, err, tc.wantErr)
		})
	}
}

// A copy of a network policy shares nothing with it.
func TestReleaseResource_CopyNetworkPolicy(t *testing.T) {
	res := &ReleaseResource{Type: ReleaseResourceNetworkPolicy, NetworkPolicy: &NetworkPolicy{
		Name: "db", Selector: map[string]string{"app": "db"},
		Ingress: []*NetworkPolicyRule{{Ports: []string{"5432/tcp"}}},
	}}
	cp := res.Copy()
	cp.NetworkPolicy.Selector["app"] = "x"
	cp.NetworkPolicy.Ingress[0].Ports[0] = "1/tcp"
	must.Eq(t, "db", res.NetworkPolicy.Selector["app"])
	must.Eq(t, "5432/tcp", res.NetworkPolicy.Ingress[0].Ports[0])
}
