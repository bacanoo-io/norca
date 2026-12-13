// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package norca

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"encoding/pem"
	"fmt"
	"maps"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/bacanoo-io/norca/norca/ci"
	"github.com/bacanoo-io/norca/norca/norca/mock"
	"github.com/bacanoo-io/norca/norca/norca/stream"
	"github.com/bacanoo-io/norca/norca/norca/structs"
	msgpackrpc "github.com/hashicorp/net-rpc-msgpackrpc"
	"github.com/shoenig/test/must"
	"github.com/shoenig/test/wait"
)

// namespaceResources are the resources of a release that writes the
// namespaces names, with the description desc.
func namespaceResources(desc string, names ...string) []*structs.ReleaseResource {
	out := make([]*structs.ReleaseResource, 0, len(names))
	for _, name := range names {
		out = append(out, &structs.ReleaseResource{
			Type: structs.ReleaseResourceNamespace, Namespace: &structs.Namespace{Name: name, Description: desc},
		})
	}
	return out
}

// unownedChanges are the resources a dry run marks as live and owned by no
// release, as "<type>/<name>".
func unownedChanges(changes []*structs.ReleaseResourceChange) []string {
	var out []string
	for _, c := range changes {
		if c.Unowned {
			out = append(out, c.Type+"/"+c.Name)
		}
	}
	return out
}

// A federation run takes no live resource that no release and no tenant
// owns unless it is asked to (TakeOwnership, the adopt of its binding); its
// dry run marks such a resource. Without Federation a release takes it as
// before.
func TestReleaseApply_FederationRefusesUnowned(t *testing.T) {
	ci.Parallel(t)
	c, cleanup := newReleaseTestClient(t)
	defer cleanup()

	// team is made by hand, fresh does not exist.
	must.NoError(t, c.srv.State().UpsertNamespaces(900, []*structs.Namespace{
		{Name: "team", Description: "by hand"}, {Name: "solo", Description: "by hand"},
	}))
	namespaceDesc := func(name string) string {
		ns, err := c.srv.State().NamespaceByName(nil, name)
		must.NoError(t, err)
		must.NotNil(t, ns)
		return ns.Description
	}
	owned := func(rel *structs.Release) []string {
		var out []string
		for _, ref := range rel.Status.Resources {
			out = append(out, ref.Type+"/"+ref.Name)
		}
		return out
	}
	federation := func(takeOwnership, dryRun bool) (*structs.ReleaseApplyResponse, error) {
		return c.apply("default", "fed", &structs.ReleaseApplyRequest{
			Pack:          &structs.ReleasePack{Name: "fed"},
			Resources:     namespaceResources("of the federation", "team", "fresh"),
			Federation:    true,
			TakeOwnership: takeOwnership,
			DryRun:        dryRun,
		})
	}

	// Without adopt: a conflict that names team only, and nothing written.
	_, err := federation(false, false)
	must.Eq(t, 409, errCode(t, err))
	must.ErrorContains(t, err, "namespace/team")
	must.StrNotContains(t, err.Error(), "fresh")
	must.Nil(t, c.get("default", "fed"))
	must.Eq(t, "by hand", namespaceDesc("team"))
	fresh, err := c.srv.State().NamespaceByName(nil, "fresh")
	must.NoError(t, err)
	must.Nil(t, fresh)

	// The plan, which asks as a take-over would, shows team as taken.
	resp, err := federation(true, true)
	must.NoError(t, err)
	must.Eq(t, []string{"namespace/team"}, unownedChanges(resp.Changes))

	// With adopt the release takes team; then it is the release's own.
	_, err = federation(true, false)
	must.NoError(t, err)
	must.SliceContainsAll(t, []string{"namespace/team", "namespace/fresh"}, owned(c.get("default", "fed")))
	must.Eq(t, "of the federation", namespaceDesc("team"))
	_, err = federation(false, false)
	must.NoError(t, err)
	resp, err = federation(false, true)
	must.NoError(t, err)
	must.SliceEmpty(t, unownedChanges(resp.Changes))

	// Without Federation a release takes it as before, and its plan marks
	// nothing.
	plain := &structs.ReleaseApplyRequest{Pack: &structs.ReleasePack{Name: "plain"}, Resources: namespaceResources("plain", "solo")}
	plain.DryRun = true
	resp, err = c.apply("default", "plain", plain)
	must.NoError(t, err)
	must.SliceEmpty(t, unownedChanges(resp.Changes))
	plain.DryRun = false
	_, err = c.apply("default", "plain", plain)
	must.NoError(t, err)
	must.Eq(t, []string{"namespace/solo"}, owned(c.get("default", "plain")))
	must.Eq(t, "plain", namespaceDesc("solo"))

	// A resource of another release and one of a tenant are no unowned
	// ones: a federation run gets their own conflicts.
	waitTenantKind(t, c.srv)
	tc := &certTest{t: t, s: c.srv, token: c.token}
	_, err = tc.apply("", structs.TenantKind, "t-fed", map[string]any{"namespace": map[string]any{"name": "tenant-ns"}})
	must.NoError(t, err)
	waitTenant(tc, "t-fed", "ready", tenantReady)
	for _, tt := range []struct{ name, namespace, want string }{
		{name: "another release's", namespace: "solo", want: "belong to other releases"},
		{name: "a tenant's", namespace: "tenant-ns", want: `belongs to the tenant "t-fed"`},
	} {
		_, err = c.apply("default", "fed-other", &structs.ReleaseApplyRequest{
			Pack:       &structs.ReleasePack{Name: "fed-other"},
			Resources:  namespaceResources("of the federation", tt.namespace),
			Federation: true,
		})
		must.Eq(t, 409, errCode(t, err), must.Sprint(tt.name))
		must.ErrorContains(t, err, tt.want, must.Sprint(tt.name))
		must.StrNotContains(t, err.Error(), "no release owns", must.Sprint(tt.name))
	}
}

// The dry run of a federation run does not tell whether a Variables entry
// the token may only write exists, as its plan does not: it marks nothing.
// The apply refuses the entry that exists and no release owns.
func TestReleaseApply_FederationWriteOnlyVariable(t *testing.T) {
	ci.Parallel(t)
	c, cleanup := newReleaseTestClient(t)
	defer cleanup()
	store := c.srv.State()
	must.NoError(t, store.UpsertNamespaces(900, []*structs.Namespace{{Name: "a"}}))
	writeOnly := mock.CreatePolicyAndToken(t, store, 1000, "a-write-only", `
namespace "a" {
  policy = "write"
  object "rigger.norca.io/Release" { capabilities = ["read", "write"] }
  variables {
    path "*" { capabilities = ["write"] }
  }
}`)

	// An entry of that path exists, written by hand.
	var varReply structs.VariablesApplyResponse
	must.NoError(t, msgpackrpc.CallWithCodec(c.codec, "Variables.Apply", &structs.VariablesApplyRequest{
		Op: structs.VarOpSet,
		Var: &structs.VariableDecrypted{
			VariableMetadata: structs.VariableMetadata{Namespace: "a", Path: "config/app"},
			Items:            map[string]string{"k": "by hand"},
		},
		WriteRequest: structs.WriteRequest{Region: "global", Namespace: "a", AuthToken: c.token},
	}, &varReply))

	apply := func(dryRun bool) (*structs.ReleaseApplyResponse, error) {
		return c.applyAs(writeOnly.SecretID, "a", "vars", &structs.ReleaseApplyRequest{
			Pack: &structs.ReleasePack{Name: "vars"}, Federation: true, DryRun: dryRun,
			Resources: []*structs.ReleaseResource{{Type: structs.ReleaseResourceVariable, Variable: &structs.VariableDecrypted{
				VariableMetadata: structs.VariableMetadata{Path: "config/app"},
				Items:            map[string]string{"k": "of the federation"},
			}}},
		})
	}

	resp, err := apply(true)
	must.NoError(t, err)
	must.SliceEmpty(t, unownedChanges(resp.Changes))

	_, err = apply(false)
	must.Eq(t, 409, errCode(t, err))
	must.ErrorContains(t, err, "variable/a/config/app")
}

// The plan of a federation run tells a token that may write a resource and
// not read it nothing of a deletion the release does not hold yet: it shows
// it as deleted, and the apply decides. Once the release holds the resource,
// which its status says to who reads the release, the plan of that token
// shows the hold too, so a run that only holds is seen to change nothing.
func TestReleaseApply_FederationHoldShownWithoutRead(t *testing.T) {
	ci.Parallel(t)
	c, cleanup := newReleaseTestClient(t)
	defer cleanup()
	writeOnly := mock.CreatePolicyAndToken(t, c.srv.State(), 1000, "pool-write-only", `
namespace "default" {
  policy = "write"
  object "rigger.norca.io/Release" { capabilities = ["read", "write"] }
}
node_pool "pool-wo" { capabilities = ["write", "delete"] }`)

	pool := &structs.ReleaseResource{Type: structs.ReleaseResourceNodePool, NodePool: &structs.NodePool{Name: "pool-wo"}}
	_, err := c.apply("default", "rel-wo", &structs.ReleaseApplyRequest{
		Pack: &structs.ReleasePack{Name: "wo"}, Resources: []*structs.ReleaseResource{pool}, Federation: true,
	})
	must.NoError(t, err)

	remove := func(dryRun bool) *structs.ReleaseApplyResponse {
		resp, err := c.applyAs(writeOnly.SecretID, "default", "rel-wo", &structs.ReleaseApplyRequest{
			Pack: &structs.ReleasePack{Name: "wo"}, Federation: true, DryRun: dryRun,
		})
		must.NoError(t, err)
		return resp
	}
	key := structs.ReleaseResourceNodePool + "/pool-wo"

	// Not held yet: the plan does not say that the pool exists.
	must.MapEmpty(t, heldChanges(remove(true).Changes))

	// The apply holds it, and the status of the release says so.
	remove(false)
	must.Eq(t, map[string]string{key: releaseHeldNodePool}, heldResources(c.get("default", "rel-wo")))

	// Now the plan shows the hold.
	must.Eq(t, map[string]string{key: structs.ReleaseChangeDelete + ": " + releaseHeldNodePool}, heldChanges(remove(true).Changes))
}

// A resource that changed while a federation run deleted it is left as it
// is, and the release keeps it, marked held with that reason: the release is
// not empty, so the run that removes the release keeps its record, and the
// next run deletes the resource as it is then. Without the mark the resource
// would stay with no release that owns it.
func TestReleaseApply_FederationKeepsResourceChangedAtDelete(t *testing.T) {
	ci.Parallel(t)
	var (
		c       *releaseTestClient
		changes atomic.Bool
	)
	// Written on the server itself, not over the connection of c: the
	// apply that runs the hook has a call under way on it.
	setVariable := func(value string) {
		var reply structs.VariablesApplyResponse
		if err := c.srv.RPC("Variables.Apply", &structs.VariablesApplyRequest{
			Op: structs.VarOpSet,
			Var: &structs.VariableDecrypted{
				VariableMetadata: structs.VariableMetadata{Namespace: "default", Path: "config/cv"},
				Items:            map[string]string{"k": value},
			},
			WriteRequest: structs.WriteRequest{Region: "global", Namespace: "default", AuthToken: c.token},
		}, &reply); err != nil {
			t.Errorf("writing the Variable by hand: %v", err)
		}
	}
	c, cleanup := newReleaseTestClientConfig(t, func(cfg *Config) {
		cfg.releaseBeforeDelete = func(rel string, ref *structs.ReleaseResourceRef) {
			if rel == "default/cv" && ref.Type == structs.ReleaseResourceVariable && changes.Load() {
				setVariable("by hand")
			}
		}
	})
	defer cleanup()
	liveVariable := func() bool {
		v, err := c.srv.State().GetVariable(nil, "default", "config/cv")
		must.NoError(t, err)
		return v != nil
	}
	run := func(resources ...*structs.ReleaseResource) {
		_, err := c.apply("default", "cv", &structs.ReleaseApplyRequest{
			Pack: &structs.ReleasePack{Name: "cv"}, Resources: resources, Federation: true,
		})
		must.NoError(t, err)
	}

	run(&structs.ReleaseResource{Type: structs.ReleaseResourceVariable, Variable: &structs.VariableDecrypted{
		VariableMetadata: structs.VariableMetadata{Path: "config/cv"},
		Items:            map[string]string{"k": "of the release"},
	}})
	must.True(t, liveVariable())

	// It changes while the run deletes it: kept, and held by the release.
	changes.Store(true)
	run()
	must.True(t, liveVariable())
	must.Eq(t, map[string]string{structs.ReleaseResourceVariable + "/config/cv": releaseHeldChanged}, heldResources(c.get("default", "cv")))

	// The next run deletes it, and the release holds nothing.
	changes.Store(false)
	run()
	must.False(t, liveVariable())
	must.MapEmpty(t, heldResources(c.get("default", "cv")))
}

// guardedResources are the resources of a release whose removal stops work,
// the namespace ns-<suffix>, the node pool pool-<suffix> and the NodeGroup
// group-<suffix> with the bounds max, and one whose removal does not, the
// ACL policy policy-<suffix>; and the quota quota-<suffix> the namespace
// names, which is held with it.
func guardedResources(suffix string, max int) []*structs.ReleaseResource {
	return []*structs.ReleaseResource{
		{Type: structs.ReleaseResourceNamespace, Namespace: &structs.Namespace{Name: "ns-" + suffix, Quota: "quota-" + suffix}},
		{Type: structs.ReleaseResourceNodePool, NodePool: &structs.NodePool{Name: "pool-" + suffix}},
		{Type: structs.ReleaseResourceObject, Object: guardedNodeGroup(suffix, max)},
		{Type: structs.ReleaseResourceACLPolicy, ACLPolicy: &structs.ACLPolicy{
			Name: "policy-" + suffix, Rules: `namespace "default" { policy = "read" }`,
		}},
		releaseQuota("quota-" + suffix),
	}
}

// guardedNodeGroup is the NodeGroup group-<suffix> of guardedResources, of an
// external autoscaler, which nothing in the servers scales.
func guardedNodeGroup(suffix string, max int) *structs.CustomObject {
	return nodeGroupObject("group-"+suffix, map[string]any{
		"pool": "pool-" + suffix, "datacenter": "dc1", "max": max, "engine": "external",
	})
}

// guardedNames are the names of the resources of guardedResources, as
// "<type>/<name>".
type guardedNames struct {
	ns, pool, group, policy, quota string
}

// guardedKeys are the names of the resources of guardedResources of suffix.
func guardedKeys(suffix string) guardedNames {
	keys := make([]string, 0, 5)
	for _, res := range guardedResources(suffix, 1) {
		ref := res.Ref()
		keys = append(keys, ref.Type+"/"+ref.Name)
	}
	return guardedNames{ns: keys[0], pool: keys[1], group: keys[2], policy: keys[3], quota: keys[4]}
}

// heldResources are the resources the status of a release marks held, with
// their reasons, by "<type>/<name>".
func heldResources(rel *structs.Release) map[string]string {
	out := map[string]string{}
	for _, ref := range rel.Status.Resources {
		if ref.Held {
			out[ref.Type+"/"+ref.Name] = ref.HeldReason
		}
	}
	return out
}

// heldChanges are the changes marked held, as "<action>: <reason>" by
// "<type>/<name>".
func heldChanges(changes []*structs.ReleaseResourceChange) map[string]string {
	out := map[string]string{}
	for _, c := range changes {
		if c.Held {
			out[c.Type+"/"+c.Name] = c.Action + ": " + c.HeldReason
		}
	}
	return out
}

// A federation run holds the deletions that stop work: of a namespace, of a
// node pool, of an object whose deletion takes more than the object with it
// (a NodeGroup drains its nodes), and a change that lowers the bounds of a
// NodeGroup below its size. The resource stays live and the release keeps it
// marked held, with the reason; its plan shows it as held. A run with
// PruneGuarded makes the change, and a run that is no federation run makes
// it as before. The rest of the revision is applied, and the release is
// written with its events as always.
func TestReleaseApply_FederationHoldsGuarded(t *testing.T) {
	ci.Parallel(t)
	c, cleanup := newReleaseTestClient(t)
	defer cleanup()
	store := c.srv.State()
	must.Wait(t, wait.InitialSuccess(wait.BoolFunc(func() bool {
		kind, err := store.ObjectKindByName(nil, structs.NodeScalingGroup, structs.NodeGroupKind)
		return err == nil && kind != nil
	}), wait.Timeout(10*time.Second), wait.Gap(50*time.Millisecond)))

	group := func(suffix string) *structs.CustomObject {
		obj, err := store.CustomObjectByName(nil, structs.NodeScalingGroup, structs.NodeGroupKind, "", "group-"+suffix)
		must.NoError(t, err)
		return obj
	}
	// live says which of the namespace, the node pool, the NodeGroup, the
	// policy and the quota of suffix exist, as "<type>/<name>".
	live := func(suffix string) []string {
		k := guardedKeys(suffix)
		var out []string
		if n, err := store.NamespaceByName(nil, "ns-"+suffix); err == nil && n != nil {
			out = append(out, k.ns)
		}
		if c.nodePool("pool-"+suffix) != nil {
			out = append(out, k.pool)
		}
		if obj := group(suffix); obj != nil {
			out = append(out, k.group)
		}
		if p, err := store.ACLPolicyByName(nil, "policy-"+suffix); err == nil && p != nil {
			out = append(out, k.policy)
		}
		if q, err := store.QuotaSpecByName(nil, "quota-"+suffix); err == nil && q != nil {
			out = append(out, k.quota)
		}
		return out
	}
	// install applies the guarded resources of suffix as the release
	// rel-<suffix>, and gives its NodeGroup the size 3, as its operator
	// would.
	install := func(suffix string, federation bool) {
		_, err := c.apply("default", "rel-"+suffix, &structs.ReleaseApplyRequest{
			Pack: &structs.ReleasePack{Name: "guarded"}, Resources: guardedResources(suffix, 5), Federation: federation,
		})
		must.NoError(t, err)
		var resp structs.CustomObjectWriteResponse
		must.NoError(t, msgpackrpc.CallWithCodec(c.codec, "CustomObject.UpdateStatus", &structs.CustomObjectStatusRequest{
			Group: structs.NodeScalingGroup, Kind: structs.NodeGroupKind, Name: "group-" + suffix,
			Status:       map[string]any{"replicas": 3},
			WriteRequest: structs.WriteRequest{Region: "global", AuthToken: c.token},
		}, &resp))
	}
	run := func(suffix string, federation, pruneGuarded, dryRun bool, resources ...*structs.ReleaseResource) (*structs.ReleaseApplyResponse, error) {
		return c.apply("default", "rel-"+suffix, &structs.ReleaseApplyRequest{
			Pack: &structs.ReleasePack{Name: "guarded"}, Resources: resources,
			Federation: federation, PruneGuarded: pruneGuarded, DryRun: dryRun,
		})
	}

	// The second revision drops all five resources.
	tests := []struct {
		name                     string
		federation, pruneGuarded bool
		held                     bool
	}{
		{name: "a federation run holds them", federation: true, held: true},
		{name: "a federation run with prune guarded deletes them", federation: true, pruneGuarded: true},
		{name: "a run that is no federation run deletes them"},
	}
	for i, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			suffix := fmt.Sprint(i)
			k := guardedKeys(suffix)
			install(suffix, tt.federation)
			want := map[string]string{
				k.ns:    "namespace",
				k.pool:  "node pool",
				k.group: "deleting it stops work",
				k.quota: "namespace",
			}
			if !tt.held {
				want = map[string]string{}
			}

			plan, err := run(suffix, tt.federation, tt.pruneGuarded, true)
			must.NoError(t, err)
			planned := map[string]string{}
			for key, reason := range want {
				planned[key] = structs.ReleaseChangeDelete + ": " + reason
			}
			must.Eq(t, planned, heldChanges(plan.Changes))
			must.Eq(t, structs.ReleaseChangeDelete, changeActions(plan)[structs.ReleaseResourceACLPolicy+" policy-"+suffix])

			resp, err := run(suffix, tt.federation, tt.pruneGuarded, false)
			must.NoError(t, err)
			must.Eq(t, planned, heldChanges(resp.Changes))
			rel := c.get("default", "rel-"+suffix)
			must.Eq(t, want, heldResources(rel))
			must.Len(t, len(want), rel.Status.Resources)
			if tt.held {
				must.Eq(t, []string{k.ns, k.pool, k.group, k.quota}, live(suffix))
			} else {
				must.SliceEmpty(t, live(suffix))
			}
		})
	}

	// The release that holds them: its events, a change of the bounds of its
	// NodeGroup, and PruneGuarded.
	const suffix = "0"
	k := guardedKeys(suffix)
	broker, err := store.EventBroker()
	must.NoError(t, err)
	sub, err := broker.Subscribe(&stream.SubscribeRequest{
		Topics:    map[structs.Topic][]string{structs.TopicCustomObject: {structs.ReleaseKindRef + "/rel-" + suffix}},
		Namespace: "default",
	})
	must.NoError(t, err)
	t.Cleanup(sub.Unsubscribe)

	// The same revision again holds them again, and the release is written
	// with the event of every write of it.
	_, err = run(suffix, true, false, false)
	must.NoError(t, err)
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	for seen := false; !seen; {
		events, err := sub.Next(ctx)
		must.NoError(t, err)
		for _, ev := range events.Events {
			payload, ok := ev.Payload.(*structs.CustomObjectEvent)
			if !ok || ev.Key != structs.ReleaseKindRef+"/rel-"+suffix {
				continue
			}
			rel, err := structs.ReleaseFromObject(payload.Object)
			must.NoError(t, err)
			seen = seen || rel.Status.Phase == structs.ReleasePhaseDeployed && len(heldResources(rel)) == 4
		}
	}

	// A revision that lowers the max of the NodeGroup below its size holds
	// that change: the NodeGroup keeps its max.
	bounds := "lowers the bounds of the NodeGroup below its size"
	lowered := &structs.ReleaseResource{Type: structs.ReleaseResourceObject, Object: guardedNodeGroup(suffix, 2)}
	plan, err := run(suffix, true, false, true, lowered)
	must.NoError(t, err)
	must.Eq(t, map[string]string{
		k.ns:    structs.ReleaseChangeDelete + ": namespace",
		k.pool:  structs.ReleaseChangeDelete + ": node pool",
		k.group: structs.ReleaseChangeUpdate + ": " + bounds,
		k.quota: structs.ReleaseChangeDelete + ": namespace",
	}, heldChanges(plan.Changes))
	_, err = run(suffix, true, false, false, lowered)
	must.NoError(t, err)
	must.Eq(t, map[string]string{k.ns: "namespace", k.pool: "node pool", k.group: bounds, k.quota: "namespace"},
		heldResources(c.get("default", "rel-"+suffix)))
	maxOf := func() float64 {
		n, ok := objectNumber(group(suffix).Spec["max"])
		must.True(t, ok)
		return n
	}
	must.Eq(t, 5, maxOf())

	// A max that stays at or above the size is applied.
	_, err = run(suffix, true, false, false, &structs.ReleaseResource{Type: structs.ReleaseResourceObject, Object: guardedNodeGroup(suffix, 3)})
	must.NoError(t, err)
	must.Eq(t, 3, maxOf())
	must.Eq(t, map[string]string{k.ns: "namespace", k.pool: "node pool", k.quota: "namespace"}, heldResources(c.get("default", "rel-"+suffix)))

	// PruneGuarded goes only with Federation.
	_, err = run(suffix, false, true, false)
	must.Eq(t, 400, errCode(t, err))
	must.ErrorContains(t, err, "PruneGuarded is only for a federation run")
	_, err = run(suffix, false, true, true)
	must.Eq(t, 400, errCode(t, err))

	// A run with PruneGuarded deletes what is held.
	_, err = run(suffix, true, true, false)
	must.NoError(t, err)
	must.SliceEmpty(t, live(suffix))
	rel := c.get("default", "rel-"+suffix)
	must.SliceEmpty(t, rel.Status.Resources)
}

// A federation run holds every change of a NodeGroup that shrinks it below
// its size or switches it off: replicas (the scale path) or max lowered below
// the size, in the spec or in a window of its schedule, min raised above it,
// and enabled turned false. The NodeGroup stays as it is and the release
// marks it held with the reason; a change that does none of it is written,
// and PruneGuarded writes them all.
func TestReleaseApply_FederationHoldsNodeGroupShrink(t *testing.T) {
	ci.Parallel(t)
	c, cleanup := newReleaseTestClient(t)
	defer cleanup()
	store := c.srv.State()
	must.Wait(t, wait.InitialSuccess(wait.BoolFunc(func() bool {
		kind, err := store.ObjectKindByName(nil, structs.NodeScalingGroup, structs.NodeGroupKind)
		return err == nil && kind != nil
	}), wait.Timeout(10*time.Second), wait.Gap(50*time.Millisecond)))

	ref := (&structs.ReleaseResource{Type: structs.ReleaseResourceObject, Object: nodeGroupObject("group-shrink", nil)}).Ref()
	key := ref.Type + "/" + ref.Name
	spec := func(with map[string]any) map[string]any {
		out := map[string]any{"pool": "pool-shrink", "datacenter": "dc1", "max": 8, "replicas": 5, "engine": "external"}
		maps.Copy(out, with)
		// A nil value takes the field out of the spec.
		maps.DeleteFunc(out, func(_ string, v any) bool { return v == nil })
		return out
	}
	run := func(pruneGuarded, dryRun bool, with map[string]any) *structs.ReleaseApplyResponse {
		resp, err := c.apply("default", "rel-shrink", &structs.ReleaseApplyRequest{
			Pack: &structs.ReleasePack{Name: "shrink"}, Federation: true, PruneGuarded: pruneGuarded, DryRun: dryRun,
			Resources: []*structs.ReleaseResource{{Type: structs.ReleaseResourceObject, Object: nodeGroupObject("group-shrink", spec(with))}},
		})
		must.NoError(t, err)
		return resp
	}
	live := func() map[string]any {
		obj, err := store.CustomObjectByName(nil, structs.NodeScalingGroup, structs.NodeGroupKind, "", "group-shrink")
		must.NoError(t, err)
		must.NotNil(t, obj)
		return obj.Spec
	}

	// The group of 5 nodes, as its operator reports it.
	run(false, false, nil)
	var resp structs.CustomObjectWriteResponse
	must.NoError(t, msgpackrpc.CallWithCodec(c.codec, "CustomObject.UpdateStatus", &structs.CustomObjectStatusRequest{
		Group: structs.NodeScalingGroup, Kind: structs.NodeGroupKind, Name: "group-shrink",
		Status:       map[string]any{"replicas": 5},
		WriteRequest: structs.WriteRequest{Region: "global", AuthToken: c.token},
	}, &resp))

	window := func(bounds map[string]any) map[string]any {
		w := map[string]any{"start": "0 22 * * *", "duration": "8h"}
		maps.Copy(w, bounds)
		return map[string]any{"schedule": map[string]any{"night": w}}
	}
	held := []struct {
		name   string
		with   map[string]any
		reason string
	}{
		{name: "replicas set to none", with: map[string]any{"replicas": 0}, reason: releaseHeldNodeGroupReplicas},
		{name: "replicas below the size", with: map[string]any{"replicas": 4}, reason: releaseHeldNodeGroupReplicas},
		{name: "max below the size", with: map[string]any{"max": 4, "replicas": nil}, reason: releaseHeldNodeGroupBounds},
		{name: "enabled turned false", with: map[string]any{"enabled": false}, reason: releaseHeldNodeGroupOff},
		{name: "the max of a window below the size", with: window(map[string]any{"max": 2}), reason: releaseHeldNodeGroupBounds},
		{name: "the min of a window above the size", with: window(map[string]any{"min": 7}), reason: releaseHeldNodeGroupBounds},
		{name: "min above the size", with: map[string]any{"min": 6, "replicas": 6}, reason: releaseHeldNodeGroupBounds},
	}
	for _, tt := range held {
		t.Run(tt.name, func(t *testing.T) {
			before := live()
			must.Eq(t, map[string]string{key: structs.ReleaseChangeUpdate + ": " + tt.reason}, heldChanges(run(false, true, tt.with).Changes))
			must.Eq(t, map[string]string{key: structs.ReleaseChangeUpdate + ": " + tt.reason}, heldChanges(run(false, false, tt.with).Changes))
			must.Eq(t, map[string]string{key: tt.reason}, heldResources(c.get("default", "rel-shrink")))
			must.Eq(t, before, live())
		})
	}

	// A change that keeps the size is written: more replicas, a lower max
	// at the size, a window that allows it.
	kept := map[string]any{"replicas": 6, "max": 7, "schedule": window(map[string]any{"min": 2, "max": 5})["schedule"]}
	must.MapEmpty(t, heldChanges(run(false, false, kept).Changes))
	must.MapEmpty(t, heldResources(c.get("default", "rel-shrink")))
	replicas, ok := objectNumber(live()["replicas"])
	must.True(t, ok)
	must.Eq(t, 6, replicas)

	// PruneGuarded makes what is held.
	must.MapEmpty(t, heldChanges(run(true, false, map[string]any{"replicas": 0, "enabled": false}).Changes))
	replicas, ok = objectNumber(live()["replicas"])
	must.True(t, ok)
	must.Eq(t, 0, replicas)
	must.Eq(t, false, live()["enabled"])
}

// A federation request without resources, which the rigger engine sends to
// keep a release it removes with only what it holds, writes nothing new:
// admission does not see it, as it does not see an uninstall, so a
// namespace whose policy wants signed modules does not refuse it, now or in
// a later run. Any other request is admitted as before.
func TestReleaseApply_FederationHoldWithoutAdmission(t *testing.T) {
	ci.Parallel(t)
	c, cleanup := newReleaseTestClient(t)
	defer cleanup()

	var out structs.GenericResponse
	must.NoError(t, msgpackrpc.CallWithCodec(c.codec, "Namespace.UpsertNamespaces", &structs.NamespaceUpsertRequest{
		Namespaces:   []*structs.Namespace{{Name: "signed"}},
		WriteRequest: structs.WriteRequest{Region: "global", AuthToken: c.token},
	}, &out))

	pack := &structs.ReleasePack{Name: "held", Digest: "sha256:" + strings.Repeat("ab", 32)}
	apply := func(dryRun bool, resources ...*structs.ReleaseResource) (*structs.ReleaseApplyResponse, error) {
		return c.apply("signed", "held", &structs.ReleaseApplyRequest{Pack: pack, Resources: resources, Federation: true, DryRun: dryRun})
	}
	resources := []*structs.ReleaseResource{
		{Type: structs.ReleaseResourceNodePool, NodePool: &structs.NodePool{Name: "pool-signed"}},
		{Type: structs.ReleaseResourceACLPolicy, ACLPolicy: &structs.ACLPolicy{
			Name: "policy-signed", Rules: `namespace "default" { policy = "read" }`,
		}},
	}
	_, err := apply(false, resources...)
	must.NoError(t, err)

	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	must.NoError(t, err)
	der, err := x509.MarshalPKIXPublicKey(&key.PublicKey)
	must.NoError(t, err)
	must.NoError(t, msgpackrpc.CallWithCodec(c.codec, "AdmissionPolicy.UpsertAdmissionPolicies", &structs.AdmissionPolicyUpsertRequest{
		AdmissionPolicies: []*structs.AdmissionPolicy{{
			Name:        "signed-modules",
			Match:       &structs.AdmissionPolicyMatch{Namespaces: []string{"signed"}, Resources: []string{structs.AdmissionResourceRelease}},
			TrustedKeys: []string{string(pem.EncodeToMemory(&pem.Block{Type: "PUBLIC KEY", Bytes: der}))},
		}},
		WriteRequest: structs.WriteRequest{Region: "global", AuthToken: c.token},
	}, &out))

	// The request with resources is refused: its module is not signed.
	_, err = apply(true, resources...)
	must.ErrorContains(t, err, "is not signed")

	// The one without resources holds the node pool and deletes the policy,
	// its plan says so, and the next run is not refused either.
	held := map[string]string{
		structs.ReleaseResourceNodePool + "/pool-signed": structs.ReleaseChangeDelete + ": " + releaseHeldNodePool,
	}
	plan, err := apply(true)
	must.NoError(t, err)
	must.Eq(t, held, heldChanges(plan.Changes))
	for range 2 {
		resp, err := apply(false)
		must.NoError(t, err)
		must.Eq(t, held, heldChanges(resp.Changes))
	}
	must.Eq(t, map[string]string{structs.ReleaseResourceNodePool + "/pool-signed": releaseHeldNodePool}, heldResources(c.get("signed", "held")))
	must.NotNil(t, c.nodePool("pool-signed"))
	policy, err := c.srv.State().ACLPolicyByName(nil, "policy-signed")
	must.NoError(t, err)
	must.Nil(t, policy)

	// A request without resources that is no federation run is admitted as
	// before.
	_, err = c.apply("signed", "held", &structs.ReleaseApplyRequest{Pack: pack, DryRun: true})
	must.ErrorContains(t, err, "is not signed")
}
