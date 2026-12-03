// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package agent

import (
	"testing"

	"github.com/bacanoo-io/norca/norca/api"
	"github.com/bacanoo-io/norca/norca/ci"
	"github.com/shoenig/test/must"
)

// A release request rendered with the API types carries its network
// policies, admin network policies and service intentions into the request
// of the servers.
func TestReleaseRequestFromRendered_NetworkKinds(t *testing.T) {
	ci.Parallel(t)

	rules := []*api.NetworkPolicyRule{{
		Name:  "web",
		Peers: []*api.NetworkPolicyPeer{{Namespace: "prod", Selector: map[string]string{"app": "web"}}},
		Ports: []string{"5432/tcp"},
	}}
	rendered := &api.ReleaseApplyRequest{
		Resources: []*api.ReleaseResource{
			{Type: api.ReleaseResourceAdminNetworkPolicy, AdminNetworkPolicy: &api.AdminNetworkPolicy{
				Name: "no-metadata", Priority: 10, Namespaces: []string{"*"}, Egress: rules,
			}},
			{Type: api.ReleaseResourceNetworkPolicy, NetworkPolicy: &api.NetworkPolicy{
				Name: "db", Namespace: "prod", Selector: map[string]string{"app": "db"}, Ingress: rules,
				DefaultDeny: []string{"egress"}, Enforcement: "best_effort",
			}},
			{Type: api.ReleaseResourceServiceIntention, ServiceIntention: &api.ServiceIntention{
				Namespace: "prod", SourceNamespace: "web", Source: "web", Destination: "db", Action: "allow",
				Description: "web to db",
			}},
		},
	}

	req, err := releaseRequestFromRendered("app", rendered, "default")
	must.NoError(t, err)
	must.Len(t, 3, req.Resources)

	admin := req.Resources[0].AdminNetworkPolicy
	must.NotNil(t, admin)
	must.Eq(t, "no-metadata", admin.Name)
	must.Eq(t, 10, admin.Priority)
	must.Eq(t, []string{"*"}, admin.Namespaces)
	must.Eq(t, "5432/tcp", admin.Egress[0].Ports[0])

	np := req.Resources[1].NetworkPolicy
	must.NotNil(t, np)
	must.Eq(t, "prod", np.Namespace)
	must.Eq(t, map[string]string{"app": "db"}, np.Selector)
	must.Eq(t, map[string]string{"app": "web"}, np.Ingress[0].Peers[0].Selector)
	must.Eq(t, []string{"egress"}, np.DefaultDeny)
	must.Eq(t, "best_effort", np.Enforcement)

	intention := req.Resources[2].ServiceIntention
	must.NotNil(t, intention)
	must.Eq(t, "web", intention.SourceNamespace)
	must.Eq(t, "db", intention.Destination)
	must.Eq(t, "allow", intention.Action)
	must.Eq(t, "web to db", intention.Description)
}
