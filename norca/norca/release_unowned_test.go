// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package norca

import (
	"context"
	"slices"
	"testing"
	"time"

	"github.com/shoenig/test/must"

	"github.com/bacanoo-io/norca/norca/ci"
	"github.com/bacanoo-io/norca/norca/norca/mock"
	"github.com/bacanoo-io/norca/norca/norca/state"
	"github.com/bacanoo-io/norca/norca/norca/stream"
	"github.com/bacanoo-io/norca/norca/norca/structs"
)

// readerPolicy is the ACL policy "reader" as a release declares it.
func readerPolicy() *structs.ReleaseResource {
	return &structs.ReleaseResource{Type: structs.ReleaseResourceACLPolicy, ACLPolicy: &structs.ACLPolicy{
		Name: "reader", Rules: `namespace "default" { policy = "read" }`,
	}}
}

// releaseSubscribe subscribes to the events of the releases of the
// namespace default: their writes and the events recorded on them.
func releaseSubscribe(t *testing.T, srv *Server) *stream.Subscription {
	t.Helper()
	broker, err := srv.State().EventBroker()
	must.NoError(t, err)
	sub, err := broker.Subscribe(&stream.SubscribeRequest{
		Topics:    map[structs.Topic][]string{structs.TopicCustomObject: {structs.ReleaseObjectGroup + "/" + structs.ReleaseKind}},
		Namespace: "default",
	})
	must.NoError(t, err)
	t.Cleanup(sub.Unsubscribe)
	return sub
}

// waitReleaseEvents returns, for each of matches, the first event of the
// subscription it accepts, failing the test when they are not all there
// after ten seconds.
func waitReleaseEvents(t *testing.T, sub *stream.Subscription, matches ...func(structs.Event) bool) []structs.Event {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	found := make([]structs.Event, len(matches))
	seen := make([]bool, len(matches))
	for slices.Contains(seen, false) {
		events, err := sub.Next(ctx)
		must.NoError(t, err, must.Sprintf("release events missing: found %v", seen))
		for _, e := range events.Events {
			for i, match := range matches {
				if !seen[i] && match(e) {
					found[i], seen[i] = e, true
				}
			}
		}
	}
	return found
}

// An object that exists and that no release owns is taken over only when
// asked to: an apply and a plan without TakeOwnership are refused with the
// reason, a plan with it shows the resource as no release's, and an apply
// with it makes the policy the release's and publishes it.
func TestReleaseApply_UnownedRefused(t *testing.T) {
	ci.Parallel(t)
	c, cleanup := newReleaseTestClient(t)
	defer cleanup()

	var generic structs.GenericResponse
	must.NoError(t, c.srv.RPC("ACL.UpsertPolicies", &structs.ACLPolicyUpsertRequest{
		Policies:     []*structs.ACLPolicy{readerPolicy().ACLPolicy},
		WriteRequest: structs.WriteRequest{Region: "global", AuthToken: c.token},
	}, &generic))

	const refused = "acl policy reader exists and no release owns it; give --adopt to take it over"
	for _, dryRun := range []bool{false, true} {
		_, err := c.apply("default", "readers", &structs.ReleaseApplyRequest{
			Pack: &structs.ReleasePack{Name: "readers"}, DryRun: dryRun,
			Resources: []*structs.ReleaseResource{readerPolicy()},
		})
		must.ErrorContains(t, err, refused, must.Sprintf("dry run %v", dryRun))
	}
	must.Nil(t, c.get("default", "readers"))

	plan, err := c.apply("default", "readers", &structs.ReleaseApplyRequest{
		Pack: &structs.ReleasePack{Name: "readers"}, DryRun: true, TakeOwnership: true,
		Resources: []*structs.ReleaseResource{readerPolicy()},
	})
	must.NoError(t, err)
	must.Len(t, 1, plan.Changes)
	must.Eq(t, structs.ReleaseOwnerNone, plan.Changes[0].Owner)
	must.Eq(t, structs.ReleaseChangeUnchanged, plan.Changes[0].Action)

	sub := releaseSubscribe(t, c.srv)
	_, err = c.apply("default", "readers", &structs.ReleaseApplyRequest{
		Pack: &structs.ReleasePack{Name: "readers"}, TakeOwnership: true,
		Resources: []*structs.ReleaseResource{readerPolicy()},
	})
	must.NoError(t, err)
	rel := c.get("default", "readers")
	must.Len(t, 1, rel.Status.Resources)
	must.Eq(t, "acl-policy//reader", rel.Status.Resources[0].Key())

	// The write of the release that owns the policy now, and the event that
	// says it took the policy over.
	found := waitReleaseEvents(t, sub, func(e structs.Event) bool {
		p, ok := e.Payload.(*structs.CustomObjectEvent)
		if !ok || p.Object.Name != "readers" {
			return false
		}
		r, err := structs.ReleaseFromObject(p.Object)
		return err == nil && r.Status.Phase == structs.ReleasePhaseDeployed && len(r.Status.Resources) == 1 &&
			r.Status.Resources[0].Key() == "acl-policy//reader"
	}, func(e structs.Event) bool {
		p, ok := e.Payload.(*structs.CustomObjectEventsEvent)
		return ok && p.Name == "readers" && slices.ContainsFunc(p.Events, func(ev *structs.ObjectEvent) bool {
			return ev.Reason == "Adopted"
		})
	})
	must.Eq(t, "rigger.norca.io/Release/readers", found[0].Key)
	for _, ev := range found[1].Payload.(*structs.CustomObjectEventsEvent).Events {
		if ev.Reason == "Adopted" {
			must.Eq(t, "acl-policy//reader", ev.Meta["resources"])
			must.StrContains(t, ev.Message, `acl-policy "reader", which no release owned`)
		}
	}

	// It is the release's now: a second apply needs nothing.
	_, err = c.apply("default", "readers", &structs.ReleaseApplyRequest{
		Pack: &structs.ReleasePack{Name: "readers"}, Resources: []*structs.ReleaseResource{readerPolicy()},
	})
	must.NoError(t, err)
}

// The objects Norca makes itself are no release's and need no take-over:
// the namespace default and the scheduler and autopilot configurations. The
// node pools all and default stay refused as built in, never as unowned.
func TestReleaseApply_BuiltinNotUnowned(t *testing.T) {
	ci.Parallel(t)
	c, cleanup := newReleaseTestClient(t)
	defer cleanup()

	resources := []*structs.ReleaseResource{
		{Type: structs.ReleaseResourceNamespace, Namespace: &structs.Namespace{Name: structs.DefaultNamespace, Description: "the default"}},
		testSchedulerConfig(true),
		testAutopilotConfig(300 * time.Millisecond),
	}
	for _, dryRun := range []bool{true, false} {
		resp, err := c.apply("default", "cluster", &structs.ReleaseApplyRequest{
			Pack: &structs.ReleasePack{Name: "cluster"}, DryRun: dryRun, Resources: resources,
		})
		must.NoError(t, err, must.Sprintf("dry run %v", dryRun))
		for _, ch := range resp.Changes {
			must.Eq(t, "", ch.Owner, must.Sprintf("%s %s", ch.Type, ch.Name))
		}
	}
	must.Len(t, 3, c.get("default", "cluster").Status.Resources)

	for _, name := range []string{structs.NodePoolAll, structs.NodePoolDefault} {
		_, err := c.apply("default", "pools", &structs.ReleaseApplyRequest{
			Pack:      &structs.ReleasePack{Name: "pools"},
			Resources: []*structs.ReleaseResource{{Type: structs.ReleaseResourceNodePool, NodePool: &structs.NodePool{Name: name}}},
		})
		must.ErrorContains(t, err, "is built in: a release can't own it")
		must.StrNotContains(t, err.Error(), "no release owns it")
	}
}

// The namespace norca-system, which the deployer makes without a release, is
// built in too.
func TestReleaseApply_NorcaSystemNotUnowned(t *testing.T) {
	ci.Parallel(t)
	c, cleanup := newReleaseTestClient(t)
	defer cleanup()
	must.NoError(t, c.srv.State().UpsertNamespaces(900, []*structs.Namespace{{Name: "norca-system"}}))

	_, err := c.apply("default", "system", &structs.ReleaseApplyRequest{
		Pack: &structs.ReleasePack{Name: "system"},
		Resources: []*structs.ReleaseResource{{Type: structs.ReleaseResourceNamespace,
			Namespace: &structs.Namespace{Name: "norca-system", Description: "the system namespace"}}},
	})
	must.NoError(t, err)
}

// A resource the caller may not read is not checked, so that its existence
// is not told: the plan marks it denied, and the apply refuses it for the
// missing right. (A tenant's resource is refused as the tenant's,
// TestTenant_Releases.)
func TestReleaseApply_UnownedNotForOthers(t *testing.T) {
	ci.Parallel(t)
	c, cleanup := newReleaseTestClient(t)
	defer cleanup()
	store := c.srv.State()
	must.NoError(t, store.UpsertNamespaces(900, []*structs.Namespace{{Name: "dev"}}))
	orphan := mock.Job()
	orphan.ID, orphan.Name, orphan.Namespace = "orphan", "orphan", "default"
	must.NoError(t, store.UpsertJob(structs.MsgTypeTestSetup, 950, nil, orphan))

	devOnly := mock.CreatePolicyAndToken(t, store, 1000, "dev-only",
		`namespace "dev" { object "rigger.norca.io/Release" { capabilities = ["read", "write"] } }`)
	job := testReleaseJob("orphan")
	job.Namespace = "default"
	_, err := c.applyAs(devOnly.SecretID, "dev", "evil", &structs.ReleaseApplyRequest{
		Pack: &structs.ReleasePack{Name: "evil"}, DryRun: true,
		Resources: []*structs.ReleaseResource{{Type: structs.ReleaseResourceJob, Job: job}},
	})
	must.NoError(t, err)
	_, err = c.applyAs(devOnly.SecretID, "dev", "evil", &structs.ReleaseApplyRequest{
		Pack:      &structs.ReleasePack{Name: "evil"},
		Resources: []*structs.ReleaseResource{{Type: structs.ReleaseResourceJob, Job: job}},
	})
	must.ErrorContains(t, err, "Permission denied")
	must.StrNotContains(t, err.Error(), "no release owns it")
}

// The resources an operation interrupted by a leader change made are the
// release's: its next apply goes on without a take-over.
func TestReleaseApply_InterruptedNotUnowned(t *testing.T) {
	ci.Parallel(t)
	c, cleanup := newReleaseTestClient(t)
	defer cleanup()

	_, err := c.apply("default", "readers", &structs.ReleaseApplyRequest{
		Pack: &structs.ReleasePack{Name: "readers"}, Resources: []*structs.ReleaseResource{testReleaseVariable("one")},
	})
	must.NoError(t, err)

	// The second revision wrote the policy and was cut off before it
	// recorded it: the status still has the first revision.
	_, err = c.apply("default", "readers", &structs.ReleaseApplyRequest{
		Pack:      &structs.ReleasePack{Name: "readers"},
		Resources: []*structs.ReleaseResource{testReleaseVariable("one"), readerPolicy()},
	})
	must.NoError(t, err)
	obj, rel, err := releaseObject(mustSnapshot(t, c.srv), "default", "readers")
	must.NoError(t, err)
	rel.Status.Revision = 1
	rel.Status.Phase = structs.ReleasePhaseFailed
	rel.Status.Resources = slices.DeleteFunc(rel.Status.Resources, func(r *structs.ReleaseResourceRef) bool {
		return r.Type == structs.ReleaseResourceACLPolicy
	})
	_, err = c.srv.releases.writeRelease(rel, obj.ModifyIndex)
	must.NoError(t, err)

	_, err = c.apply("default", "readers", &structs.ReleaseApplyRequest{
		Pack:      &structs.ReleasePack{Name: "readers"},
		Resources: []*structs.ReleaseResource{testReleaseVariable("one"), readerPolicy()},
	})
	must.NoError(t, err)
}

// mustSnapshot returns a snapshot of the state of srv.
func mustSnapshot(t *testing.T, srv *Server) *state.StateSnapshot {
	t.Helper()
	snap, err := srv.State().Snapshot()
	must.NoError(t, err)
	return snap
}

// testReleaseVariable is a Variables entry of the namespace default.
func testReleaseVariable(value string) *structs.ReleaseResource {
	return &structs.ReleaseResource{Type: structs.ReleaseResourceVariable, Variable: &structs.VariableDecrypted{
		VariableMetadata: structs.VariableMetadata{Namespace: "default", Path: "unowned/config"},
		Items:            map[string]string{"value": value},
	}}
}
