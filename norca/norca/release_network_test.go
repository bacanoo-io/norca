// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package norca

import (
	"sync"
	"testing"

	msgpackrpc "github.com/hashicorp/net-rpc-msgpackrpc"
	"github.com/shoenig/test/must"

	"github.com/bacanoo-io/norca/norca/ci"
	"github.com/bacanoo-io/norca/norca/helper/pointer"
	"github.com/bacanoo-io/norca/norca/norca/mock"
	"github.com/bacanoo-io/norca/norca/norca/structs"
)

// testNetworkPack returns an admin network policy, a network policy and a
// service intention of the namespace "default": desc is the description of
// all three and source the source service of the intention.
func testNetworkPack(desc, source string) []*structs.ReleaseResource {
	return []*structs.ReleaseResource{
		{Type: structs.ReleaseResourceServiceIntention, ServiceIntention: &structs.ServiceIntention{
			Source: source, Destination: "db", Action: structs.ServiceIntentionActionAllow, Description: desc,
		}},
		{Type: structs.ReleaseResourceNetworkPolicy, NetworkPolicy: &structs.NetworkPolicy{
			Name: "db-from-web", Description: desc, Selector: map[string]string{"app": "db"},
			Ingress: []*structs.NetworkPolicyRule{{
				Peers: []*structs.NetworkPolicyPeer{{Selector: map[string]string{"app": "web"}}},
				Ports: []string{"5432/tcp"},
			}},
		}},
		{Type: structs.ReleaseResourceAdminNetworkPolicy, AdminNetworkPolicy: &structs.AdminNetworkPolicy{
			Name: "no-metadata", Description: desc, Priority: 10, Namespaces: []string{"*"},
			Egress: []*structs.NetworkPolicyRule{{
				Action: structs.NetworkPolicyActionDeny,
				Peers:  []*structs.NetworkPolicyPeer{{CIDR: []string{"169.254.169.254/32"}}},
			}},
		}},
	}
}

func (c *releaseTestClient) networkPolicy(name string) *structs.NetworkPolicy {
	c.t.Helper()
	p, err := c.srv.State().NetworkPolicyByName(nil, "default", name)
	must.NoError(c.t, err)
	return p
}

func (c *releaseTestClient) adminNetworkPolicy(name string) *structs.AdminNetworkPolicy {
	c.t.Helper()
	p, err := c.srv.State().AdminNetworkPolicyByName(nil, name)
	must.NoError(c.t, err)
	return p
}

func (c *releaseTestClient) intention(source string) *structs.ServiceIntention {
	c.t.Helper()
	i, err := c.srv.State().ServiceIntentionByKey(nil, "default", "db", "default", source)
	must.NoError(c.t, err)
	return i
}

func (c *releaseTestClient) write(method string, req any) {
	c.t.Helper()
	var resp structs.GenericResponse
	must.NoError(c.t, msgpackrpc.CallWithCodec(c.codec, method, req, &resp))
}

func (c *releaseTestClient) writeRequest() structs.WriteRequest {
	return structs.WriteRequest{Region: "global", Namespace: "default", AuthToken: c.token}
}

// A release creates, updates, records and deletes network policies, admin
// network policies and service intentions.
func TestRelease_NetworkKinds(t *testing.T) {
	ci.Parallel(t)
	c, cleanup := newReleaseTestClient(t)
	defer cleanup()

	install, err := c.apply("default", "net", &structs.ReleaseApplyRequest{
		Pack: &structs.ReleasePack{Name: "net"}, Resources: testNetworkPack("v1", "web"),
	})
	must.NoError(t, err)
	must.Eq(t, map[string]string{
		"admin-network-policy no-metadata": structs.ReleaseChangeCreate,
		"network-policy db-from-web":       structs.ReleaseChangeCreate,
		"service-intention default/web/db": structs.ReleaseChangeCreate,
	}, changeActions(install))
	np := c.networkPolicy("db-from-web")
	must.NotNil(t, np)
	must.Eq(t, structs.NetworkPolicyEnforcementRequired, np.Enforcement)
	must.Eq(t, "v1", c.adminNetworkPolicy("no-metadata").Description)
	must.Eq(t, structs.ServiceIntentionActionAllow, c.intention("web").Action)

	refs := map[string]*structs.ReleaseResourceRef{}
	for _, ref := range c.get("default", "net").Status.Resources {
		refs[ref.Type] = ref
	}
	must.Eq(t, "default", refs[structs.ReleaseResourceNetworkPolicy].Namespace)
	must.Eq(t, "", refs[structs.ReleaseResourceAdminNetworkPolicy].Namespace)
	must.Eq(t, "default", refs[structs.ReleaseResourceServiceIntention].Namespace)
	must.Eq(t, "default/web/db", refs[structs.ReleaseResourceServiceIntention].Name)
	must.False(t, c.drift("default", "net").Drifted)

	// The same pack again changes nothing; a new description updates each
	// in place, the action of the intention too.
	again, err := c.apply("default", "net", &structs.ReleaseApplyRequest{
		Pack: &structs.ReleasePack{Name: "net"}, Resources: testNetworkPack("v1", "web"),
	})
	must.NoError(t, err)
	for key, action := range changeActions(again) {
		must.Eq(t, structs.ReleaseChangeUnchanged, action, must.Sprint(key))
	}
	upgrade := testNetworkPack("v2", "web")
	upgrade[0].ServiceIntention.Action = structs.ServiceIntentionActionDeny
	resp, err := c.apply("default", "net", &structs.ReleaseApplyRequest{Pack: &structs.ReleasePack{Name: "net"}, Resources: upgrade})
	must.NoError(t, err)
	for key, action := range changeActions(resp) {
		must.Eq(t, structs.ReleaseChangeUpdate, action, must.Sprint(key))
	}
	must.Eq(t, "v2", c.networkPolicy("db-from-web").Description)
	must.Eq(t, "v2", c.adminNetworkPolicy("no-metadata").Description)
	must.Eq(t, structs.ServiceIntentionActionDeny, c.intention("web").Action)
	must.Eq(t, "v2", c.intention("web").Description)

	// Changed by hand: drift.
	byHand := c.networkPolicy("db-from-web").Copy()
	byHand.Description = "by hand"
	c.write("NetworkPolicy.UpsertNetworkPolicies", &structs.NetworkPolicyUpsertRequest{
		NetworkPolicies: []*structs.NetworkPolicy{byHand}, WriteRequest: c.writeRequest(),
	})
	c.write("ServiceIntention.Delete", &structs.ServiceIntentionDeleteRequest{
		Intentions: []*structs.ServiceIntention{c.intention("web")}, WriteRequest: c.writeRequest(),
	})
	drift := c.drift("default", "net")
	must.True(t, drift.Drifted)
	reasons := map[string]string{}
	for _, d := range drift.Resources {
		reasons[d.Type] = d.Reason
	}
	must.Eq(t, map[string]string{
		structs.ReleaseResourceNetworkPolicy:    "modified",
		structs.ReleaseResourceServiceIntention: "missing",
	}, reasons)

	// Uninstalled: all gone.
	_, err = c.uninstall("default", "net", structs.ReleasePropagationBackground)
	must.NoError(t, err)
	must.Nil(t, c.networkPolicy("db-from-web"))
	must.Nil(t, c.adminNetworkPolicy("no-metadata"))
	must.Nil(t, c.intention("web"))
}

// An intention is its key: a new source is a new intention, which the
// release creates before it deletes the old one.
func TestRelease_ServiceIntentionKeyChange(t *testing.T) {
	ci.Parallel(t)
	var mu sync.Mutex
	var seenAtDelete []string
	var c *releaseTestClient
	c, cleanup := newReleaseTestClientConfig(t, func(cfg *Config) {
		cfg.releaseBeforeDelete = func(_ string, ref *structs.ReleaseResourceRef) {
			if ref.Type != structs.ReleaseResourceServiceIntention {
				return
			}
			intentions, err := c.srv.State().ServiceIntentions(nil, "default")
			if err != nil {
				return
			}
			mu.Lock()
			defer mu.Unlock()
			for _, i := range intentions {
				seenAtDelete = append(seenAtDelete, i.Source)
			}
		}
	})
	defer cleanup()

	_, err := c.apply("default", "net", &structs.ReleaseApplyRequest{
		Pack: &structs.ReleasePack{Name: "net"}, Resources: testNetworkPack("v1", "web")[:1],
	})
	must.NoError(t, err)

	resp, err := c.apply("default", "net", &structs.ReleaseApplyRequest{
		Pack: &structs.ReleasePack{Name: "net"}, Resources: testNetworkPack("v1", "api")[:1],
	})
	must.NoError(t, err)
	must.Eq(t, map[string]string{
		"service-intention default/api/db": structs.ReleaseChangeCreate,
		"service-intention default/web/db": structs.ReleaseChangeDelete,
	}, changeActions(resp))
	mu.Lock()
	must.SliceContainsAll(t, []string{"web", "api"}, seenAtDelete, must.Sprint("the old intention was deleted before the new one was created"))
	mu.Unlock()
	must.Nil(t, c.intention("web"))
	must.NotNil(t, c.intention("api"))
}

// What exists already becomes the release's when the request takes it
// over, updated in place, and the apply is refused without; what another
// release owns is not taken unless the request takes it over either.
func TestRelease_NetworkKindsAdoptedAndOwned(t *testing.T) {
	ci.Parallel(t)
	c, cleanup := newReleaseTestClient(t)
	defer cleanup()

	pack := testNetworkPack("v1", "web")
	byHand := testNetworkPack("by hand", "web")
	c.write("ServiceIntention.Upsert", &structs.ServiceIntentionUpsertRequest{
		Intentions: []*structs.ServiceIntention{byHand[0].ServiceIntention}, WriteRequest: c.writeRequest(),
	})
	c.write("NetworkPolicy.UpsertNetworkPolicies", &structs.NetworkPolicyUpsertRequest{
		NetworkPolicies: []*structs.NetworkPolicy{byHand[1].NetworkPolicy}, WriteRequest: c.writeRequest(),
	})
	c.write("NetworkPolicy.UpsertAdminNetworkPolicies", &structs.AdminNetworkPolicyUpsertRequest{
		AdminNetworkPolicies: []*structs.AdminNetworkPolicy{byHand[2].AdminNetworkPolicy}, WriteRequest: c.writeRequest(),
	})
	created := c.networkPolicy("db-from-web").CreateIndex

	_, err := c.apply("default", "first", &structs.ReleaseApplyRequest{Pack: &structs.ReleasePack{Name: "net"}, Resources: pack})
	must.ErrorContains(t, err, "no release owns it")
	resp, err := c.apply("default", "first", &structs.ReleaseApplyRequest{Pack: &structs.ReleasePack{Name: "net"}, Resources: pack, TakeOwnership: true})
	must.NoError(t, err)
	for key, action := range changeActions(resp) {
		must.Eq(t, structs.ReleaseChangeUpdate, action, must.Sprint(key))
	}
	must.Eq(t, "v1", c.intention("web").Description)
	must.Eq(t, created, c.networkPolicy("db-from-web").CreateIndex)
	must.Len(t, 3, c.get("default", "first").Status.Resources)

	for _, res := range testNetworkPack("v1", "web") {
		_, err = c.apply("default", "second", &structs.ReleaseApplyRequest{
			Pack: &structs.ReleasePack{Name: "other"}, Resources: []*structs.ReleaseResource{res},
		})
		must.ErrorContains(t, err, "belong to other releases", must.Sprint(res.Type))
	}
	_, err = c.apply("default", "second", &structs.ReleaseApplyRequest{
		Pack: &structs.ReleasePack{Name: "other"}, Resources: testNetworkPack("v1", "web"), TakeOwnership: true,
	})
	must.NoError(t, err)
	must.Len(t, 0, c.get("default", "first").Status.Resources)
	must.Len(t, 3, c.get("default", "second").Status.Resources)
}

// A plan checks each kind as its endpoint does.
func TestRelease_PlanValidatesNetworkKinds(t *testing.T) {
	ci.Parallel(t)
	c, cleanup := newReleaseTestClient(t)
	defer cleanup()

	resp, err := c.apply("default", "net", &structs.ReleaseApplyRequest{
		Pack: &structs.ReleasePack{Name: "net"}, DryRun: true,
		Resources: []*structs.ReleaseResource{
			{Type: structs.ReleaseResourceNetworkPolicy, NetworkPolicy: &structs.NetworkPolicy{Name: "empty"}},
			{Type: structs.ReleaseResourceAdminNetworkPolicy, AdminNetworkPolicy: &structs.AdminNetworkPolicy{
				Name: "far", Priority: -1, Egress: []*structs.NetworkPolicyRule{{Action: structs.NetworkPolicyActionDeny}},
			}},
			{Type: structs.ReleaseResourceServiceIntention, ServiceIntention: &structs.ServiceIntention{
				Source: "web", Destination: "db", Action: "maybe",
			}},
		},
	})
	must.NoError(t, err)
	errs := map[string]string{}
	for _, ch := range resp.Changes {
		errs[ch.Type] = ch.Error
	}
	must.StrContains(t, errs[structs.ReleaseResourceNetworkPolicy], "at least one ingress or egress rule")
	must.StrContains(t, errs[structs.ReleaseResourceAdminNetworkPolicy], "priority must be between")
	must.StrContains(t, errs[structs.ReleaseResourceServiceIntention], `action must be "allow" or "deny"`)
}

// The kinds need what their endpoints check, not a management token: the
// network policy capabilities of the namespace, write-intention, and
// operator write for an admin network policy.
func TestRelease_NetworkKindsACL(t *testing.T) {
	ci.Parallel(t)
	c, cleanup := newReleaseTestClient(t)
	defer cleanup()
	store := c.srv.State()

	const namespace = `namespace "default" {
  capabilities = ["write-network-policy", "read-network-policy", "write-intention", "read-job"]
  object "rigger.norca.io/Release" { capabilities = ["read", "write"] }
}
`
	team := mock.CreatePolicyAndToken(t, store, 1000, "net-team", namespace)
	operator := mock.CreatePolicyAndToken(t, store, 1002, "net-operator", namespace+`operator { policy = "write" }`)
	apply := func(token string, resources []*structs.ReleaseResource) error {
		_, err := c.applyAs(token, "default", "net", &structs.ReleaseApplyRequest{
			Pack: &structs.ReleasePack{Name: "net"}, Atomic: pointer.Of(false), Resources: resources,
		})
		return err
	}

	pack := testNetworkPack("v1", "web")
	must.NoError(t, apply(team.SecretID, pack[:2]))
	must.NotNil(t, c.networkPolicy("db-from-web"))
	must.NotNil(t, c.intention("web"))

	must.ErrorContains(t, apply(team.SecretID, pack), "Permission denied")
	must.Nil(t, c.adminNetworkPolicy("no-metadata"))
	must.NoError(t, apply(operator.SecretID, pack))
	must.NotNil(t, c.adminNetworkPolicy("no-metadata"))
}

// A network policy is written with check-and-set, as its endpoint has one;
// admin network policies and intentions are not.
func TestRelease_ApplyResourceAtNetworkKinds(t *testing.T) {
	ci.Parallel(t)
	c, cleanup := newReleaseTestClient(t)
	defer cleanup()
	op, cancel, err := c.srv.releases.newOp(nil, c.token, "default", "net", 0)
	must.NoError(t, err)
	defer cancel()

	policy := func(desc string) *structs.ReleaseResource {
		res := testNetworkPack(desc, "web")[1]
		res.NetworkPolicy.Namespace = "default"
		return res
	}
	var absent uint64
	written, err := op.applyResourceAt(policy("v1"), &absent)
	must.NoError(t, err)
	stored := c.networkPolicy("db-from-web")
	must.Eq(t, stored.ModifyIndex, written.index)
	_, err = op.applyResourceAt(policy("v2"), &absent)
	must.ErrorIs(t, err, errReleaseResourceChanged)
	_, err = op.applyResourceAt(policy("v2"), &stored.ModifyIndex)
	must.NoError(t, err)
	must.Eq(t, "v2", c.networkPolicy("db-from-web").Description)

	_, err = op.applyResourceAt(testNetworkPack("v1", "web")[2], &absent)
	must.ErrorContains(t, err, "check-and-set")
	_, err = op.applyResourceAt(testNetworkPack("v1", "web")[0], &absent)
	must.ErrorContains(t, err, "check-and-set")
}
