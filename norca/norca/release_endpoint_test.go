// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package norca

import (
	"bytes"
	"compress/gzip"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"encoding/pem"
	"fmt"
	"net/rpc"
	"strings"
	"testing"
	"time"

	"github.com/bacanoo-io/norca/norca/ci"
	"github.com/bacanoo-io/norca/norca/helper/pointer"
	"github.com/bacanoo-io/norca/norca/norca/mock"
	"github.com/bacanoo-io/norca/norca/norca/structs"
	"github.com/bacanoo-io/norca/norca/testutil"
	msgpackrpc "github.com/hashicorp/net-rpc-msgpackrpc"
	"github.com/shoenig/test/must"
	"github.com/shoenig/test/wait"
)

// A dry run stores nothing, not even the built-in kinds that the first
// operation on a release registers: a token that may only read can send one.
func TestReleaseEndpoint_DryRunStoresNoKinds(t *testing.T) {
	ci.Parallel(t)

	s, root, cleanup := TestACLServer(t, nil)
	defer cleanup()
	testutil.WaitForLeader(t, s.RPC)
	waitForKeyring(t, s)
	c := &releaseTestClient{t: t, srv: s, codec: rpcClient(t, s), token: root.SecretID}

	releaseKinds := func() int {
		n := 0
		for _, kind := range builtinReleaseKinds() {
			stored, err := s.State().ObjectKindByName(nil, kind.Group, kind.Kind)
			must.NoError(t, err)
			if stored != nil {
				n++
			}
		}
		return n
	}

	install := func(dryRun bool) *structs.ReleaseApplyResponse {
		resp, err := c.apply("default", "app", &structs.ReleaseApplyRequest{
			Pack: &structs.ReleasePack{Name: "app", Version: "1.0.0"}, DryRun: dryRun,
			Resources: []*structs.ReleaseResource{{Type: structs.ReleaseResourceJob, Job: mock.MinJob()}},
		})
		must.NoError(t, err)
		return resp
	}

	plan := install(true)
	must.Len(t, 1, plan.Changes)
	must.Eq(t, structs.ReleaseChangeCreate, plan.Changes[0].Action)
	var resp structs.ReleaseDeleteResponse
	err := msgpackrpc.CallWithCodec(c.codec, "Release.Delete", &structs.ReleaseDeleteRequest{
		Name: "app", DryRun: true,
		WriteRequest: structs.WriteRequest{Region: "global", Namespace: "default", AuthToken: c.token},
	}, &resp)
	must.ErrorContains(t, err, "not found")
	must.Zero(t, releaseKinds())

	install(false)
	must.Eq(t, len(builtinReleaseKinds()), releaseKinds())
}

type releaseTestClient struct {
	t     *testing.T
	srv   *Server
	codec rpc.ClientCodec
	token string
}

func newReleaseTestClient(t *testing.T) (*releaseTestClient, func()) {
	return newReleaseTestClientConfig(t, nil)
}

// newReleaseTestClientConfig is newReleaseTestClient with a change of the
// configuration of the server.
func newReleaseTestClientConfig(t *testing.T, cb func(*Config)) (*releaseTestClient, func()) {
	s, root, cleanup := TestACLServer(t, cb)
	testutil.WaitForLeader(t, s.RPC)
	waitForKeyring(t, s) // a variable cannot be written before
	c := &releaseTestClient{t: t, srv: s, codec: rpcClient(t, s), token: root.SecretID}
	// The built-in kinds are registered by the leader.
	must.Wait(t, wait.InitialSuccess(wait.ErrorFunc(func() error {
		return s.releases.ensureKinds()
	}), wait.Timeout(10*time.Second), wait.Gap(50*time.Millisecond)))
	return c, cleanup
}

func (c *releaseTestClient) apply(ns, name string, req *structs.ReleaseApplyRequest) (*structs.ReleaseApplyResponse, error) {
	req.Name = name
	req.WriteRequest = structs.WriteRequest{Region: "global", Namespace: ns, AuthToken: c.token}
	var resp structs.ReleaseApplyResponse
	err := msgpackrpc.CallWithCodec(c.codec, "Release.Apply", req, &resp)
	return &resp, err
}

func (c *releaseTestClient) get(ns, name string) *structs.Release {
	req := &structs.ReleaseSpecificRequest{Name: name, QueryOptions: structs.QueryOptions{Region: "global", Namespace: ns, AuthToken: c.token}}
	var resp structs.SingleReleaseResponse
	must.NoError(c.t, msgpackrpc.CallWithCodec(c.codec, "Release.GetRelease", req, &resp))
	return resp.Release
}

func (c *releaseTestClient) history(ns, name string) []*structs.ReleaseRevision {
	req := &structs.ReleaseSpecificRequest{Name: name, QueryOptions: structs.QueryOptions{Region: "global", Namespace: ns, AuthToken: c.token}}
	var resp structs.ReleaseHistoryResponse
	must.NoError(c.t, msgpackrpc.CallWithCodec(c.codec, "Release.History", req, &resp))
	return resp.Revisions
}

func (c *releaseTestClient) revision(ns, name string, n uint64) *structs.ReleaseRevision {
	req := &structs.ReleaseRevisionRequest{Name: name, Revision: n, QueryOptions: structs.QueryOptions{Region: "global", Namespace: ns, AuthToken: c.token}}
	var resp structs.SingleReleaseRevisionResponse
	must.NoError(c.t, msgpackrpc.CallWithCodec(c.codec, "Release.GetRevision", req, &resp))
	return resp.Revision
}

func (c *releaseTestClient) rollback(ns, name string, rev uint64) (*structs.ReleaseApplyResponse, error) {
	req := &structs.ReleaseRollbackRequest{Name: name, Revision: rev,
		WriteRequest: structs.WriteRequest{Region: "global", Namespace: ns, AuthToken: c.token}}
	var resp structs.ReleaseApplyResponse
	err := msgpackrpc.CallWithCodec(c.codec, "Release.Rollback", req, &resp)
	return &resp, err
}

func (c *releaseTestClient) drift(ns, name string) *structs.ReleaseDriftResponse {
	req := &structs.ReleaseDriftRequest{Name: name, WriteRequest: structs.WriteRequest{Region: "global", Namespace: ns, AuthToken: c.token}}
	var resp structs.ReleaseDriftResponse
	must.NoError(c.t, msgpackrpc.CallWithCodec(c.codec, "Release.Drift", req, &resp))
	return &resp
}

func (c *releaseTestClient) uninstall(ns, name, propagation string) (*structs.ReleaseDeleteResponse, error) {
	req := &structs.ReleaseDeleteRequest{Name: name, Propagation: propagation,
		WriteRequest: structs.WriteRequest{Region: "global", Namespace: ns, AuthToken: c.token}}
	var resp structs.ReleaseDeleteResponse
	err := msgpackrpc.CallWithCodec(c.codec, "Release.Delete", req, &resp)
	return &resp, err
}

func testReleaseJob(id string) *structs.Job {
	job := mock.Job()
	job.ID, job.Name = id, id
	job.Namespace = ""
	job.TaskGroups[0].Count = 1
	return job
}

const testReleaseKindSchema = `{"type":"object","properties":{"spec":{"type":"object","properties":{"size":{"type":"integer","default":1}}}}}`

// testReleasePack returns the resources of a pack with a namespace, a quota
// referenced by the namespace, an ACL policy, a Variables entry with a
// secret item, an object kind with an object, and two jobs.
func testReleasePack(prefix string) []*structs.ReleaseResource {
	return []*structs.ReleaseResource{
		{Type: structs.ReleaseResourceJob, Job: testReleaseJob(prefix + "-web")},
		{Type: structs.ReleaseResourceJob, Job: testReleaseJob(prefix + "-api")},
		{Type: structs.ReleaseResourceNamespace, Namespace: &structs.Namespace{
			Name: prefix + "-ns", Description: "team namespace", Quota: prefix + "-quota",
		}},
		{Type: structs.ReleaseResourceQuota, Quota: &structs.QuotaSpec{
			Name:   prefix + "-quota",
			Limits: []*structs.QuotaLimit{{Region: "global", RegionLimit: &structs.Resources{CPU: 10000, MemoryMB: 10000}}},
		}},
		{Type: structs.ReleaseResourceACLPolicy, ACLPolicy: &structs.ACLPolicy{
			Name: prefix + "-read", Rules: `namespace "default" { policy = "read" }`,
		}},
		{Type: structs.ReleaseResourceVariable, SecretKeys: []string{"password"}, Variable: &structs.VariableDecrypted{
			VariableMetadata: structs.VariableMetadata{Path: "config/" + prefix},
			Items:            map[string]string{"user": "admin"},
		}},
		{Type: structs.ReleaseResourceObjectKind, ObjectKind: &structs.ObjectKind{
			Group: "test.example.com", Kind: "Widget", Namespaced: true, Schema: testReleaseKindSchema,
		}},
		{Type: structs.ReleaseResourceObject, Object: &structs.CustomObject{
			Group: "test.example.com", Kind: "Widget", Name: prefix + "-widget", Spec: map[string]any{"size": 2},
		}},
	}
}

func testReleaseSecrets(prefix string) []*structs.ReleaseVariableSecret {
	return []*structs.ReleaseVariableSecret{{Path: "config/" + prefix, Items: map[string]string{"password": "s3cret"}}}
}

func TestRelease_InstallUpgradeUninstall(t *testing.T) {
	ci.Parallel(t)
	c, cleanup := newReleaseTestClient(t)
	defer cleanup()
	store := c.srv.State()

	// Install everything in one step.
	resp, err := c.apply("default", "app", &structs.ReleaseApplyRequest{
		Pack:      &structs.ReleasePack{Name: "app", Version: "1.0.0"},
		Resources: testReleasePack("app"),
		Secrets:   testReleaseSecrets("app"),
		Values:    map[string]any{"count": 1},
	})
	must.NoError(t, err)
	must.Eq(t, 1, resp.Revision)
	rel := resp.Release
	must.Eq(t, structs.ReleasePhaseDeployed, rel.Status.Phase)
	must.Eq(t, 1, rel.Status.Revision)
	must.Len(t, 8, rel.Status.Resources)

	ns, _ := store.NamespaceByName(nil, "app-ns")
	must.NotNil(t, ns)
	must.Eq(t, "app-quota", ns.Quota)
	q, _ := store.QuotaSpecByName(nil, "app-quota")
	must.NotNil(t, q)
	p, _ := store.ACLPolicyByName(nil, "app-read")
	must.NotNil(t, p)
	job, _ := store.JobByID(nil, "default", "app-web")
	must.NotNil(t, job)
	must.Eq(t, "app", job.Meta[structs.ReleaseMetaRelease])
	obj, _ := store.CustomObjectByName(nil, "test.example.com", "Widget", "default", "app-widget")
	must.NotNil(t, obj)
	must.Len(t, 1, obj.Owners)
	must.Eq(t, structs.ReleaseKindRef, obj.Owners[0].Kind)
	must.Eq(t, rel.ID, obj.Owners[0].ID)

	snap, _ := store.Snapshot()
	live, err := c.srv.releases.readLive(snap, &structs.ReleaseResourceRef{Type: structs.ReleaseResourceVariable, Namespace: "default", Name: "config/app"})
	must.NoError(t, err)
	must.Eq(t, map[string]string{"user": "admin", "password": "s3cret"}, live.res.Variable.Items)

	// The secret is not part of the revision.
	rev1 := c.revision("default", "app", 1)
	must.Eq(t, structs.ReleaseActionInstall, rev1.Spec.Action)
	must.Len(t, 8, rev1.Resources)
	for _, res := range rev1.Resources {
		if res.Type == structs.ReleaseResourceVariable {
			must.Eq(t, map[string]string{"user": "admin"}, res.Variable.Items)
			must.Eq(t, []string{"password"}, res.SecretKeys)
		}
	}
	must.StrNotContains(t, rev1.Spec.Content, "s3cret")

	// Plan an upgrade: one job changes, the Variables entry is removed.
	upgrade := testReleasePack("app")
	upgrade[0].Job.TaskGroups[0].Count = 2
	upgrade = append(upgrade[:5], upgrade[6:]...)
	plan, err := c.apply("default", "app", &structs.ReleaseApplyRequest{
		Pack: &structs.ReleasePack{Name: "app", Version: "1.1.0"}, Resources: upgrade, DryRun: true,
	})
	must.NoError(t, err)
	actions := map[string]string{}
	for _, ch := range plan.Changes {
		actions[ch.Type+":"+ch.Name] = ch.Action
	}
	must.Eq(t, structs.ReleaseChangeUpdate, actions["job:app-web"])
	must.Eq(t, structs.ReleaseChangeUnchanged, actions["job:app-api"])
	must.Eq(t, structs.ReleaseChangeUnchanged, actions["namespace:app-ns"])
	must.Eq(t, structs.ReleaseChangeUnchanged, actions["object:test.example.com/Widget/app-widget"])
	must.Eq(t, structs.ReleaseChangeDelete, actions["variable:config/app"])

	resp, err = c.apply("default", "app", &structs.ReleaseApplyRequest{
		Pack: &structs.ReleasePack{Name: "app", Version: "1.1.0"}, Resources: upgrade,
	})
	must.NoError(t, err)
	must.Eq(t, 2, resp.Revision)
	job, _ = store.JobByID(nil, "default", "app-web")
	must.Eq(t, 2, job.TaskGroups[0].Count)
	v, _ := store.GetVariable(nil, "default", "config/app")
	must.Nil(t, v)

	hist := c.history("default", "app")
	must.Len(t, 2, hist)
	must.Eq(t, 2, hist[0].Revision)
	must.Eq(t, structs.ReleasePhaseDeployed, hist[0].Status.Phase)
	must.Eq(t, structs.ReleasePhaseSuperseded, hist[1].Status.Phase)
	must.Eq(t, "", hist[0].Spec.Content)

	// Uninstall removes everything, in reverse order.
	del, err := c.uninstall("default", "app", "")
	must.NoError(t, err)
	var order []string
	for _, ch := range del.Changes {
		must.Eq(t, structs.ReleaseChangeDelete, ch.Action)
		must.Eq(t, "", ch.Error)
		order = append(order, ch.Type)
	}
	must.Eq(t, []string{"job", "job", "object", "object-kind", "acl-policy", "namespace", "quota"}, order)
	ns, _ = store.NamespaceByName(nil, "app-ns")
	must.Nil(t, ns)
	job, _ = store.JobByID(nil, "default", "app-web")
	must.Nil(t, job)
	must.Nil(t, c.get("default", "app"))
	revObj, _ := store.CustomObjectByName(nil, structs.ReleaseObjectGroup, structs.ReleaseRevisionKind, "default", "app.1")
	must.Nil(t, revObj)
}

func TestRelease_RollbackHistoryAndPruning(t *testing.T) {
	ci.Parallel(t)
	c, cleanup := newReleaseTestClient(t)
	defer cleanup()
	store := c.srv.State()

	for i := 1; i <= 4; i++ {
		job := testReleaseJob("roll")
		job.Meta = map[string]string{"build": fmt.Sprint(i)}
		resp, err := c.apply("default", "roll", &structs.ReleaseApplyRequest{
			Pack:       &structs.ReleasePack{Name: "roll", Version: fmt.Sprintf("1.%d.0", i)},
			Resources:  []*structs.ReleaseResource{{Type: structs.ReleaseResourceJob, Job: job}},
			MaxHistory: 3,
		})
		must.NoError(t, err)
		must.Eq(t, uint64(i), resp.Revision)
	}
	hist := c.history("default", "roll")
	must.Len(t, 3, hist)
	must.Eq(t, []uint64{4, 3, 2}, []uint64{hist[0].Revision, hist[1].Revision, hist[2].Revision})

	// Roll back to revision 2: a new revision with its content.
	resp, err := c.rollback("default", "roll", 2)
	must.NoError(t, err)
	must.Eq(t, 5, resp.Revision)
	job, _ := store.JobByID(nil, "default", "roll")
	must.Eq(t, "2", job.Meta["build"])
	rev := c.revision("default", "roll", 5)
	must.Eq(t, structs.ReleaseActionRollback, rev.Spec.Action)
	must.Eq(t, 2, rev.Spec.RollbackOf)
	must.Eq(t, "1.2.0", rev.Spec.Pack.Version)

	// Without a revision, the previous one is restored.
	resp, err = c.rollback("default", "roll", 0)
	must.NoError(t, err)
	must.Eq(t, 6, resp.Revision)
	job, _ = store.JobByID(nil, "default", "roll")
	must.Eq(t, "4", job.Meta["build"])

	// Pruned revisions can't be restored.
	_, err = c.rollback("default", "roll", 1)
	must.ErrorContains(t, err, "not found")
}

func TestRelease_OwnershipConflict(t *testing.T) {
	ci.Parallel(t)
	c, cleanup := newReleaseTestClient(t)
	defer cleanup()

	res := func() []*structs.ReleaseResource {
		return []*structs.ReleaseResource{{Type: structs.ReleaseResourceJob, Job: testReleaseJob("shared")}}
	}
	_, err := c.apply("default", "first", &structs.ReleaseApplyRequest{Pack: &structs.ReleasePack{Name: "a"}, Resources: res()})
	must.NoError(t, err)

	_, err = c.apply("default", "second", &structs.ReleaseApplyRequest{Pack: &structs.ReleasePack{Name: "b"}, Resources: res()})
	must.ErrorContains(t, err, "belong to other releases")

	_, err = c.apply("default", "second", &structs.ReleaseApplyRequest{
		Pack: &structs.ReleasePack{Name: "b"}, Resources: res(), TakeOwnership: true,
	})
	must.NoError(t, err)
	must.Len(t, 0, c.get("default", "first").Status.Resources)
	must.Len(t, 1, c.get("default", "second").Status.Resources)
}

func TestRelease_AtomicRestoresOnFailure(t *testing.T) {
	ci.Parallel(t)
	c, cleanup := newReleaseTestClient(t)
	defer cleanup()
	store := c.srv.State()

	pack := func(desc string, badJob bool) []*structs.ReleaseResource {
		job := testReleaseJob("atomic")
		if badJob {
			job.TaskGroups[0].Tasks[0].Resources.CPU = -5
		}
		return []*structs.ReleaseResource{
			{Type: structs.ReleaseResourceNamespace, Namespace: &structs.Namespace{Name: "atomic-ns", Description: desc}},
			{Type: structs.ReleaseResourceACLPolicy, ACLPolicy: &structs.ACLPolicy{Name: "atomic-pol", Rules: `namespace "default" { policy = "read" }`}},
			{Type: structs.ReleaseResourceJob, Job: job},
		}
	}
	_, err := c.apply("default", "atomic", &structs.ReleaseApplyRequest{Pack: &structs.ReleasePack{Name: "atomic"}, Resources: pack("v1", false)})
	must.NoError(t, err)

	// The upgrade changes the namespace, removes the policy and fails on the
	// job: everything returns to revision 1.
	upgrade := pack("v2", true)
	upgrade = append(upgrade[:1], upgrade[2:]...)
	_, err = c.apply("default", "atomic", &structs.ReleaseApplyRequest{
		Pack: &structs.ReleasePack{Name: "atomic"}, Resources: upgrade, Atomic: pointer.Of(true),
	})
	must.ErrorContains(t, err, "rolled back to revision 1")

	ns, _ := store.NamespaceByName(nil, "atomic-ns")
	must.Eq(t, "v1", ns.Description)
	pol, _ := store.ACLPolicyByName(nil, "atomic-pol")
	must.NotNil(t, pol)

	rel := c.get("default", "atomic")
	must.Eq(t, structs.ReleasePhaseFailed, rel.Status.Phase)
	must.Eq(t, 1, rel.Status.Revision)
	must.Eq(t, 2, rel.Spec.Revision)
	must.True(t, rel.Status.LastOperation.RolledBack)
	must.Eq(t, "RolledBack", rel.Status.Condition(structs.ReleaseConditionReady).Reason)
	hist := c.history("default", "atomic")
	must.Eq(t, structs.ReleasePhaseFailed, hist[0].Status.Phase)
	must.Eq(t, structs.ReleasePhaseDeployed, hist[1].Status.Phase)

	// Without atomic mode the failed revision stays applied as far as it got.
	_, err = c.apply("default", "atomic", &structs.ReleaseApplyRequest{
		Pack: &structs.ReleasePack{Name: "atomic"}, Resources: upgrade, Atomic: pointer.Of(false),
	})
	must.ErrorContains(t, err, "failed")
	ns, _ = store.NamespaceByName(nil, "atomic-ns")
	must.Eq(t, "v2", ns.Description)
	rel = c.get("default", "atomic")
	must.Eq(t, 3, rel.Status.Revision)
}

func TestRelease_AtomicDefaultInProductionNamespaces(t *testing.T) {
	ci.Parallel(t)
	must.False(t, structs.ReleaseAtomicDefault(&structs.Namespace{Name: "dev"}))
	must.True(t, structs.ReleaseAtomicDefault(&structs.Namespace{Name: "prod", Meta: map[string]string{"environment": "Production"}}))
	must.True(t, structs.ReleaseAtomicDefault(&structs.Namespace{Name: "p", Meta: map[string]string{"environment": "prod"}}))
	must.False(t, structs.ReleaseAtomicDefault(&structs.Namespace{Name: "p", Meta: map[string]string{"environment": "prod", "pack.atomic": "false"}}))
	must.True(t, structs.ReleaseAtomicDefault(&structs.Namespace{Name: "s", Meta: map[string]string{"pack.atomic": "true"}}))

	c, cleanup := newReleaseTestClient(t)
	defer cleanup()
	var out structs.GenericResponse
	must.NoError(t, msgpackrpc.CallWithCodec(c.codec, "Namespace.UpsertNamespaces", &structs.NamespaceUpsertRequest{
		Namespaces:   []*structs.Namespace{{Name: "prod", Meta: map[string]string{"environment": "production"}}},
		WriteRequest: structs.WriteRequest{Region: "global", AuthToken: c.token},
	}, &out))
	resp, err := c.apply("prod", "svc", &structs.ReleaseApplyRequest{
		Pack: &structs.ReleasePack{Name: "svc"}, Resources: []*structs.ReleaseResource{{Type: structs.ReleaseResourceJob, Job: testReleaseJob("svc")}},
	})
	must.NoError(t, err)
	must.True(t, resp.Release.Spec.Atomic)
	job, _ := c.srv.State().JobByID(nil, "prod", "svc")
	must.NotNil(t, job)
}

func TestRelease_Drift(t *testing.T) {
	ci.Parallel(t)
	c, cleanup := newReleaseTestClient(t)
	defer cleanup()

	_, err := c.apply("default", "drifty", &structs.ReleaseApplyRequest{
		Pack: &structs.ReleasePack{Name: "drifty"},
		Resources: []*structs.ReleaseResource{
			{Type: structs.ReleaseResourceJob, Job: testReleaseJob("drifty")},
			{Type: structs.ReleaseResourceNamespace, Namespace: &structs.Namespace{Name: "drifty-ns"}},
		},
	})
	must.NoError(t, err)
	must.False(t, c.drift("default", "drifty").Drifted)

	// Modify the job by hand.
	job, _ := c.srv.State().JobByID(nil, "default", "drifty")
	changed := job.Copy()
	changed.TaskGroups[0].Count = 3
	var reg structs.JobRegisterResponse
	must.NoError(t, msgpackrpc.CallWithCodec(c.codec, "Job.Register", &structs.JobRegisterRequest{
		Job: changed, WriteRequest: structs.WriteRequest{Region: "global", Namespace: "default", AuthToken: c.token},
	}, &reg))
	// Re-registering a resource unchanged is no drift.
	var out structs.GenericResponse
	must.NoError(t, msgpackrpc.CallWithCodec(c.codec, "Namespace.UpsertNamespaces", &structs.NamespaceUpsertRequest{
		Namespaces:   []*structs.Namespace{{Name: "drifty-ns"}},
		WriteRequest: structs.WriteRequest{Region: "global", AuthToken: c.token},
	}, &out))

	d := c.drift("default", "drifty")
	must.True(t, d.Drifted)
	must.Len(t, 1, d.Resources)
	must.Eq(t, "drifty", d.Resources[0].Name)
	must.Eq(t, "modified", d.Resources[0].Reason)
	cond := c.get("default", "drifty").Status.Condition(structs.ReleaseConditionDrifted)
	must.Eq(t, structs.ReleaseConditionTrue, cond.Status)
}

// A plan checks a new release too (norca-deployer G26): its resources are
// created, a job the servers refuse carries the error, a job in a namespace
// the release creates is created without an error, and a release whose
// namespace does not exist yet is planned unchecked instead of refused.
func TestRelease_PlanOfAnInstall(t *testing.T) {
	ci.Parallel(t)
	c, cleanup := newReleaseTestClient(t)
	defer cleanup()

	plan := func(ns, name string, resources ...*structs.ReleaseResource) *structs.ReleaseApplyResponse {
		t.Helper()
		resp, err := c.apply(ns, name, &structs.ReleaseApplyRequest{
			DryRun: true, Pack: &structs.ReleasePack{Name: name}, Resources: resources,
		})
		must.NoError(t, err)
		return resp
	}
	byName := func(resp *structs.ReleaseApplyResponse) map[string]*structs.ReleaseResourceChange {
		out := map[string]*structs.ReleaseResourceChange{}
		for _, ch := range resp.Changes {
			out[ch.Name] = ch
		}
		return out
	}

	// A valid job and a job without a driver, which the servers refuse.
	broken := testReleaseJob("install-broken")
	broken.TaskGroups[0].Tasks[0].Driver = ""
	changes := byName(plan("default", "fresh",
		&structs.ReleaseResource{Type: structs.ReleaseResourceJob, Job: testReleaseJob("install-ok")},
		&structs.ReleaseResource{Type: structs.ReleaseResourceJob, Job: broken},
	))
	must.Eq(t, structs.ReleaseChangeCreate, changes["install-ok"].Action)
	must.Eq(t, "", changes["install-ok"].Error)
	must.Eq(t, structs.ReleaseChangeCreate, changes["install-broken"].Action)
	must.NotEq(t, "", changes["install-broken"].Error)
	must.StrNotContains(t, changes["install-broken"].Error, "RPC Error")

	// A job in a namespace the same release creates.
	inTeam := testReleaseJob("team-web")
	inTeam.Namespace = "team"
	changes = byName(plan("default", "with-team",
		&structs.ReleaseResource{Type: structs.ReleaseResourceNamespace, Namespace: &structs.Namespace{Name: "team"}},
		&structs.ReleaseResource{Type: structs.ReleaseResourceJob, Job: inTeam},
	))
	must.Eq(t, structs.ReleaseChangeCreate, changes["team"].Action)
	must.Eq(t, structs.ReleaseChangeCreate, changes["team-web"].Action)
	must.Eq(t, "", changes["team-web"].Error)

	// The namespace of the release itself does not exist yet.
	resp := plan("later", "first",
		&structs.ReleaseResource{Type: structs.ReleaseResourceJob, Job: testReleaseJob("later-web")},
		&structs.ReleaseResource{Type: structs.ReleaseResourceVariable, Variable: &structs.VariableDecrypted{
			VariableMetadata: structs.VariableMetadata{Path: "config/later"}, Items: map[string]string{"a": "b"},
		}},
	)
	changes = byName(resp)
	must.Eq(t, structs.ReleaseChangeCreate, changes["later-web"].Action)
	must.Eq(t, structs.ReleaseChangeCreate, changes["config/later"].Action)
	must.StrContains(t, strings.Join(resp.Warnings, "\n"), "does not exist yet")

	// The apply of it is still refused.
	_, err := c.apply("later", "first", &structs.ReleaseApplyRequest{
		Pack:      &structs.ReleasePack{Name: "first"},
		Resources: []*structs.ReleaseResource{{Type: structs.ReleaseResourceJob, Job: testReleaseJob("later-web")}},
	})
	must.ErrorContains(t, err, `namespace "later" of the release not found`)
}

// A plan checks an ACL policy as the apply of it does (ACLPolicy.Validate
// of ACL.UpsertPolicies): a job_acl with a job and no namespace, or rules
// that do not parse, carry the error the apply would fail with (review R4
// of Rigger).
func TestRelease_PlanValidatesACLPolicy(t *testing.T) {
	ci.Parallel(t)
	c, cleanup := newReleaseTestClient(t)
	defer cleanup()

	policy := func(name, rules string, jobACL *structs.JobACL) *structs.ReleaseResource {
		return &structs.ReleaseResource{Type: structs.ReleaseResourceACLPolicy, ACLPolicy: &structs.ACLPolicy{
			Name: name, Rules: rules, JobACL: jobACL,
		}}
	}
	resp, err := c.apply("default", "policies", &structs.ReleaseApplyRequest{
		DryRun: true, Pack: &structs.ReleasePack{Name: "policies"}, Resources: []*structs.ReleaseResource{
			policy("plan-ok", `namespace "default" { policy = "read" }`, &structs.JobACL{Namespace: "default", JobID: "web"}),
			policy("plan-no-namespace", `namespace "default" { policy = "read" }`, &structs.JobACL{JobID: "web"}),
			policy("plan-bad-rules", `namespace "default" { policy = `, nil),
		},
	})
	must.NoError(t, err)

	errs := map[string]string{}
	for _, ch := range resp.Changes {
		errs[ch.Name] = ch.Error
	}
	must.Eq(t, "", errs["plan-ok"])
	must.StrContains(t, errs["plan-no-namespace"], "namespace must be set to set job ID")
	must.StrContains(t, errs["plan-bad-rules"], "failed to parse rules")
	must.StrNotContains(t, errs["plan-no-namespace"], "\n", must.Sprint("the error of a change is one line"))
}

// A count that the autoscaler or a job scale set on a group an enabled
// scaling policy scales is no drift (gitops-rigger-design.md 6.3): before,
// every scaled job of a release reported Drifted "modified".
func TestRelease_DriftIgnoresScaledCount(t *testing.T) {
	ci.Parallel(t)
	c, cleanup := newReleaseTestClient(t)
	defer cleanup()

	job := testReleaseJob("scaled")
	job.TaskGroups[0].Scaling = &structs.ScalingPolicy{
		Type: structs.ScalingPolicyTypeHorizontal, Engine: structs.ScalingPolicyEngineExternal,
		Min: 1, Max: 5, Enabled: true, Policy: map[string]interface{}{},
	}
	_, err := c.apply("default", "scaled", &structs.ReleaseApplyRequest{
		Pack:      &structs.ReleasePack{Name: "scaled"},
		Resources: []*structs.ReleaseResource{{Type: structs.ReleaseResourceJob, Job: job}},
	})
	must.NoError(t, err)
	must.False(t, c.drift("default", "scaled").Drifted)

	// The autoscaler changes only the count, as Job.Scale does.
	store := c.srv.State()
	upsert := func(change func(*structs.Job)) {
		live, err := store.JobByID(nil, "default", "scaled")
		must.NoError(t, err)
		next := live.Copy()
		change(next)
		index, err := store.LatestIndex()
		must.NoError(t, err)
		must.NoError(t, store.UpsertJob(structs.MsgTypeTestSetup, index+1, nil, next))
	}
	upsert(func(j *structs.Job) { j.TaskGroups[0].Count = 3 })
	must.False(t, c.drift("default", "scaled").Drifted)

	// Anything else changed by hand still is drift.
	upsert(func(j *structs.Job) { j.TaskGroups[0].Meta = map[string]string{"by": "hand"} })
	d := c.drift("default", "scaled")
	must.True(t, d.Drifted)
	must.Eq(t, "modified", d.Resources[0].Reason)
}

// A read of an ACL policy of a release is no drift (norca-deployer tree
// e2e, 2026-11-28): ACL.GetPolicy set RulesJSON on the policy of the state
// store, so the hash of the live policy changed and the release reported
// it "modified".
func TestRelease_DriftAfterAPolicyRead(t *testing.T) {
	ci.Parallel(t)
	c, cleanup := newReleaseTestClient(t)
	defer cleanup()

	_, err := c.apply("default", "read-policy", &structs.ReleaseApplyRequest{
		Pack: &structs.ReleasePack{Name: "read-policy"},
		Resources: []*structs.ReleaseResource{{Type: structs.ReleaseResourceACLPolicy, ACLPolicy: &structs.ACLPolicy{
			Name: "read-policy", Rules: `namespace "default" { policy = "read" }`,
		}}},
	})
	must.NoError(t, err)
	must.False(t, c.drift("default", "read-policy").Drifted)

	var resp structs.SingleACLPolicyResponse
	must.NoError(t, msgpackrpc.CallWithCodec(c.codec, "ACL.GetPolicy", &structs.ACLPolicySpecificRequest{
		Name: "read-policy", QueryOptions: structs.QueryOptions{Region: "global", AuthToken: c.token},
	}, &resp))
	must.NotNil(t, resp.Policy.RulesJSON)

	d := c.drift("default", "read-policy")
	must.False(t, d.Drifted, must.Sprintf("drift after a read: %+v", d.Resources))
}

func TestRelease_SignatureAdmission(t *testing.T) {
	ci.Parallel(t)
	c, cleanup := newReleaseTestClient(t)
	defer cleanup()

	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	must.NoError(t, err)
	der, err := x509.MarshalPKIXPublicKey(&key.PublicKey)
	must.NoError(t, err)
	pubPEM := string(pem.EncodeToMemory(&pem.Block{Type: "PUBLIC KEY", Bytes: der}))

	var out structs.GenericResponse
	must.NoError(t, msgpackrpc.CallWithCodec(c.codec, "Namespace.UpsertNamespaces", &structs.NamespaceUpsertRequest{
		Namespaces:   []*structs.Namespace{{Name: "prod"}},
		WriteRequest: structs.WriteRequest{Region: "global", AuthToken: c.token},
	}, &out))
	must.NoError(t, msgpackrpc.CallWithCodec(c.codec, "AdmissionPolicy.UpsertAdmissionPolicies", &structs.AdmissionPolicyUpsertRequest{
		AdmissionPolicies: []*structs.AdmissionPolicy{{
			Name:        "signed-packs",
			Match:       &structs.AdmissionPolicyMatch{Namespaces: []string{"prod"}, Resources: []string{structs.AdmissionResourceRelease}},
			TrustedKeys: []string{pubPEM},
			Rules: []*structs.AdmissionPolicyRule{{
				Expression: "release.pack.name != 'forbidden'", Message: "this pack is forbidden",
			}},
		}},
		WriteRequest: structs.WriteRequest{Region: "global", AuthToken: c.token},
	}, &out))

	digest := "sha256:" + strings.Repeat("ab", 32)
	payload := fmt.Sprintf(`{"critical":{"identity":{"docker-reference":"r/p"},"image":{"docker-manifest-digest":%q},"type":"cosign container image signature"},"optional":null}`, digest)
	sum := sha256.Sum256([]byte(payload))
	sig, err := ecdsa.SignASN1(rand.Reader, key, sum[:])
	must.NoError(t, err)
	signature := &structs.ReleasePackSignature{Payload: payload, Signature: base64.StdEncoding.EncodeToString(sig)}

	job := func() []*structs.ReleaseResource {
		return []*structs.ReleaseResource{{Type: structs.ReleaseResourceJob, Job: testReleaseJob("signed")}}
	}

	// Unsigned packs are rejected in the protected namespace ...
	_, err = c.apply("prod", "app", &structs.ReleaseApplyRequest{Pack: &structs.ReleasePack{Name: "app", Digest: digest}, Resources: job()})
	must.ErrorContains(t, err, "is not signed")
	_, err = c.apply("prod", "app", &structs.ReleaseApplyRequest{Pack: &structs.ReleasePack{Name: "app"}, Resources: job()})
	must.ErrorContains(t, err, ReleaseAdmissionDeniedPrefix)

	// ... but allowed elsewhere.
	_, err = c.apply("default", "app", &structs.ReleaseApplyRequest{Pack: &structs.ReleasePack{Name: "app"}, Resources: job()})
	must.NoError(t, err)

	// A signature for another digest does not count.
	other := "sha256:" + strings.Repeat("cd", 32)
	_, err = c.apply("prod", "app", &structs.ReleaseApplyRequest{
		Pack: &structs.ReleasePack{Name: "app", Digest: other, Signatures: []*structs.ReleasePackSignature{signature}}, Resources: job(),
	})
	must.ErrorContains(t, err, "not signed by a trusted key")

	// The CEL rules see the release.
	_, err = c.apply("prod", "app", &structs.ReleaseApplyRequest{
		Pack: &structs.ReleasePack{Name: "forbidden", Digest: digest, Signatures: []*structs.ReleasePackSignature{signature}}, Resources: job(),
	})
	must.ErrorContains(t, err, "this pack is forbidden")

	resp, err := c.apply("prod", "app", &structs.ReleaseApplyRequest{
		Pack: &structs.ReleasePack{Name: "app", Digest: digest, Signatures: []*structs.ReleasePackSignature{signature}}, Resources: job(),
	})
	must.NoError(t, err)
	must.StrHasPrefix(t, "sha256:", resp.Release.Spec.Pack.TrustedSigner)
}

// The release rules see who applies the release: the type of the token, not
// the type of an empty request.
func TestRelease_AdmissionUser(t *testing.T) {
	ci.Parallel(t)
	c, cleanup := newReleaseTestClient(t)
	defer cleanup()

	var out structs.GenericResponse
	must.NoError(t, msgpackrpc.CallWithCodec(c.codec, "AdmissionPolicy.UpsertAdmissionPolicies", &structs.AdmissionPolicyUpsertRequest{
		AdmissionPolicies: []*structs.AdmissionPolicy{{
			Name:  "management-only",
			Match: &structs.AdmissionPolicyMatch{Namespaces: []string{"default"}, Resources: []string{structs.AdmissionResourceRelease}},
			Rules: []*structs.AdmissionPolicyRule{{
				Expression: "request.user.type == 'management'", Message: "only a management token may apply releases",
			}},
		}},
		WriteRequest: structs.WriteRequest{Region: "global", AuthToken: c.token},
	}, &out))

	_, err := c.apply("default", "app", &structs.ReleaseApplyRequest{
		Pack:      &structs.ReleasePack{Name: "app"},
		Resources: []*structs.ReleaseResource{{Type: structs.ReleaseResourceJob, Job: testReleaseJob("app")}},
	})
	must.NoError(t, err)
}

// A rule on release.pack.serverRendered holds for what the server rendered,
// for a rollback to it, and not for what a client sends, whatever the client
// says about it.
func TestRelease_ServerRenderedAdmission(t *testing.T) {
	ci.Parallel(t)
	c, cleanup := newReleaseTestClient(t)
	defer cleanup()

	var out structs.GenericResponse
	must.NoError(t, msgpackrpc.CallWithCodec(c.codec, "AdmissionPolicy.UpsertAdmissionPolicies", &structs.AdmissionPolicyUpsertRequest{
		AdmissionPolicies: []*structs.AdmissionPolicy{{
			Name:  "server-rendered",
			Match: &structs.AdmissionPolicyMatch{Namespaces: []string{"default"}, Resources: []string{structs.AdmissionResourceRelease}},
			Rules: []*structs.AdmissionPolicyRule{{
				Expression: "release.pack.serverRendered", Message: "only packs the server rendered are allowed",
			}},
		}},
		WriteRequest: structs.WriteRequest{Region: "global", AuthToken: c.token},
	}, &out))

	request := func(count int) *structs.ReleaseApplyRequest {
		job := testReleaseJob("app")
		job.TaskGroups[0].Count = count
		return &structs.ReleaseApplyRequest{
			Name:         "app",
			Pack:         &structs.ReleasePack{Name: "app", ServerRendered: true},
			Resources:    []*structs.ReleaseResource{{Type: structs.ReleaseResourceJob, Job: job}},
			WriteRequest: structs.WriteRequest{Region: "global", Namespace: "default", AuthToken: c.token},
		}
	}

	// A client cannot say that the server rendered its pack.
	_, err := c.apply("default", "app", request(1))
	must.ErrorContains(t, err, "only packs the server rendered are allowed")

	// What the server rendered (Rigger's server-side install,
	// riggerServerEngine) is applied, twice.
	endpoint := NewReleaseEndpoint(c.srv, nil)
	for count := 1; count <= 2; count++ {
		var resp structs.ReleaseApplyResponse
		must.NoError(t, endpoint.applyInternal(request(count), &resp, true, nil, ""))
		must.True(t, resp.Release.Spec.Pack.ServerRendered)
	}

	// The rollback to the first revision is of what the server rendered.
	resp, err := c.rollback("default", "app", 1)
	must.NoError(t, err)
	must.True(t, resp.Release.Spec.Pack.ServerRendered)
}

func TestRelease_BuiltinGroupIsProtected(t *testing.T) {
	ci.Parallel(t)
	c, cleanup := newReleaseTestClient(t)
	defer cleanup()

	var resp structs.CustomObjectWriteResponse
	err := msgpackrpc.CallWithCodec(c.codec, "CustomObject.Apply", &structs.CustomObjectApplyRequest{
		Object:       &structs.CustomObject{Group: structs.ReleaseObjectGroup, Kind: structs.ReleaseKind, Name: "fake", Spec: map[string]any{}},
		WriteRequest: structs.WriteRequest{Region: "global", Namespace: "default", AuthToken: c.token},
	}, &resp)
	must.ErrorContains(t, err, "built in")

	var kresp structs.GenericResponse
	err = msgpackrpc.CallWithCodec(c.codec, "ObjectKind.DeleteObjectKind", &structs.ObjectKindDeleteRequest{
		Group: structs.ReleaseObjectGroup, Kind: structs.ReleaseKind,
		WriteRequest: structs.WriteRequest{Region: "global", AuthToken: c.token},
	}, &kresp)
	must.ErrorContains(t, err, "built in")

	// The generic object API can read releases.
	_, err = c.apply("default", "readable", &structs.ReleaseApplyRequest{
		Pack: &structs.ReleasePack{Name: "r"}, Resources: []*structs.ReleaseResource{{Type: structs.ReleaseResourceJob, Job: testReleaseJob("readable")}},
	})
	must.NoError(t, err)
	var get structs.SingleCustomObjectResponse
	must.NoError(t, msgpackrpc.CallWithCodec(c.codec, "CustomObject.GetCustomObject", &structs.CustomObjectSpecificRequest{
		Group: structs.ReleaseObjectGroup, Kind: structs.ReleaseKind, Name: "readable",
		QueryOptions: structs.QueryOptions{Region: "global", Namespace: "default", AuthToken: c.token},
	}, &get))
	must.NotNil(t, get.Object)
	must.Eq[any](t, "deployed", get.Object.Status["phase"])

	// Operations are recorded in the event log of the release object.
	var events structs.CustomObjectEventsResponse
	must.NoError(t, msgpackrpc.CallWithCodec(c.codec, "CustomObject.ListEvents", &structs.CustomObjectSpecificRequest{
		Group: structs.ReleaseObjectGroup, Kind: structs.ReleaseKind, Name: "readable",
		QueryOptions: structs.QueryOptions{Region: "global", Namespace: "default", AuthToken: c.token},
	}, &events))
	must.SliceNotEmpty(t, events.Events)
	must.Eq(t, "Deployed", events.Events[len(events.Events)-1].Reason)

	// Jobs carry the owner reference of the operator framework.
	job, _ := c.srv.State().JobByID(nil, "default", "readable")
	must.Eq(t, structs.ReleaseKindRef, job.Meta[structs.JobMetaOwnerKind])
	must.Eq(t, structs.ObjectOwnerMetaValue(structs.ReleaseObjectGroup, structs.ReleaseKind, "default", "readable"), job.Meta[structs.JobMetaOwner])
}

func TestRelease_ACL(t *testing.T) {
	ci.Parallel(t)
	c, cleanup := newReleaseTestClient(t)
	defer cleanup()

	// A token that can write releases but not submit jobs can't install a
	// pack with a job: applying grants no permissions.
	token := mock.CreatePolicyAndToken(t, c.srv.State(), 1000, "release-only", `
namespace "default" {
  object "rigger.norca.io/Release" { capabilities = ["read", "write"] }
}`)
	req := &structs.ReleaseApplyRequest{
		Name: "app", Pack: &structs.ReleasePack{Name: "app"},
		Resources:    []*structs.ReleaseResource{{Type: structs.ReleaseResourceJob, Job: testReleaseJob("acl")}},
		WriteRequest: structs.WriteRequest{Region: "global", Namespace: "default", AuthToken: token.SecretID},
	}
	var resp structs.ReleaseApplyResponse
	err := msgpackrpc.CallWithCodec(c.codec, "Release.Apply", req, &resp)
	must.ErrorContains(t, err, "Permission denied")
	// The apply is refused before anything is recorded (SEC-5): not a
	// failed release with a revision of what the caller may not write.
	must.Nil(t, c.get("default", "app"))
	must.Len(t, 0, c.history("default", "app"))

	// A token without release permissions can't even start.
	token2 := mock.CreatePolicyAndToken(t, c.srv.State(), 1001, "jobs-only", `namespace "default" { policy = "write" }`)
	req.Name = "app2"
	req.AuthToken = token2.SecretID
	err = msgpackrpc.CallWithCodec(c.codec, "Release.Apply", req, &resp)
	must.ErrorContains(t, err, "Permission denied")
	must.Nil(t, c.get("default", "app2"))

	// PK-3: A dry-run plan must not reveal whether a secret Variable exists
	// or matches when the caller lacks Variable permissions.
	store := c.srv.State()
	var varReply structs.VariablesApplyResponse
	must.NoError(t, msgpackrpc.CallWithCodec(c.codec, "Variables.Apply", &structs.VariablesApplyRequest{
		Op: structs.VarOpSet,
		Var: &structs.VariableDecrypted{
			VariableMetadata: structs.VariableMetadata{Namespace: "default", Path: "secret/db"},
			Items:            map[string]string{"pw": "guess"},
		},
		WriteRequest: structs.WriteRequest{Region: "global", Namespace: "default", AuthToken: c.token},
	}, &varReply))
	planReq := &structs.ReleaseApplyRequest{
		Name:   "probe",
		DryRun: true,
		Pack:   &structs.ReleasePack{Name: "probe"},
		Resources: []*structs.ReleaseResource{{
			Type:     structs.ReleaseResourceVariable,
			Variable: &structs.VariableDecrypted{VariableMetadata: structs.VariableMetadata{Namespace: "default", Path: "secret/db"}, Items: map[string]string{"pw": "guess"}},
		}},
		WriteRequest: structs.WriteRequest{Region: "global", Namespace: "default", AuthToken: token.SecretID},
	}
	must.NoError(t, msgpackrpc.CallWithCodec(c.codec, "Release.Apply", planReq, &resp))
	must.Len(t, 1, resp.Changes)
	must.Eq(t, structs.ReleaseChangeUpdate, resp.Changes[0].Action)
	must.StrContains(t, resp.Changes[0].Error, "Permission denied")

	// PK-4: Reading ReleaseRevision through CustomObject API requires read-job.
	_, err = c.apply("default", "rev-test", &structs.ReleaseApplyRequest{
		Pack:      &structs.ReleasePack{Name: "rev-test"},
		Resources: []*structs.ReleaseResource{{Type: structs.ReleaseResourceJob, Job: testReleaseJob("rev-job")}},
	})
	must.NoError(t, err)
	revOnlyToken := mock.CreatePolicyAndToken(t, store, 1003, "rev-only", `
namespace "default" {
  object "rigger.norca.io/ReleaseRevision" { capabilities = ["read"] }
}`)
	var getObj structs.SingleCustomObjectResponse
	err = msgpackrpc.CallWithCodec(c.codec, "CustomObject.GetCustomObject", &structs.CustomObjectSpecificRequest{
		Group:        structs.ReleaseObjectGroup,
		Kind:         structs.ReleaseRevisionKind,
		Name:         "rev-test.1",
		QueryOptions: structs.QueryOptions{Region: "global", Namespace: "default", AuthToken: revOnlyToken.SecretID},
	}, &getObj)
	must.ErrorContains(t, err, "Permission denied")
}

// A token that may only read plans a release as exactly as one that may
// write it (gitops-rigger-design.md 6.7): reading releases is enough for a
// dry run, a resource it may read is compared, a job is compared by its diff
// without the scheduler, and what it may not write is marked. It still can't
// apply, and a token without the read right on releases can't plan.
func TestRelease_PlanWithReadOnlyToken(t *testing.T) {
	ci.Parallel(t)
	c, cleanup := newReleaseTestClient(t)
	defer cleanup()

	job := testReleaseJob("ro-web")
	variable := func() *structs.ReleaseResource {
		return &structs.ReleaseResource{Type: structs.ReleaseResourceVariable, Variable: &structs.VariableDecrypted{
			VariableMetadata: structs.VariableMetadata{Path: "config/ro"},
			Items:            map[string]string{"user": "admin"},
		}}
	}
	_, err := c.apply("default", "ro", &structs.ReleaseApplyRequest{
		Pack:      &structs.ReleasePack{Name: "ro"},
		Resources: []*structs.ReleaseResource{{Type: structs.ReleaseResourceJob, Job: job.Copy()}, variable()},
	})
	must.NoError(t, err)

	reader := mock.CreatePolicyAndToken(t, c.srv.State(), 1020, "release-plan", `
namespace "default" {
  capabilities = ["read-job", "list-jobs"]
  object "rigger.norca.io/Release" { capabilities = ["read"] }
  variables {
    path "config/*" { capabilities = ["read"] }
  }
}`)
	plan := func(token string, resources ...*structs.ReleaseResource) (map[string]*structs.ReleaseResourceChange, error) {
		var resp structs.ReleaseApplyResponse
		err := msgpackrpc.CallWithCodec(c.codec, "Release.Apply", &structs.ReleaseApplyRequest{
			Name: "ro", DryRun: true, Pack: &structs.ReleasePack{Name: "ro"}, Resources: resources,
			WriteRequest: structs.WriteRequest{Region: "global", Namespace: "default", AuthToken: token},
		}, &resp)
		changes := map[string]*structs.ReleaseResourceChange{}
		for _, ch := range resp.Changes {
			changes[ch.Name] = ch
		}
		return changes, err
	}

	// Unchanged: the release owns both as they are, nothing to mark.
	changes, err := plan(reader.SecretID, &structs.ReleaseResource{Type: structs.ReleaseResourceJob, Job: job.Copy()}, variable())
	must.NoError(t, err)
	must.Eq(t, structs.ReleaseChangeUnchanged, changes["ro-web"].Action, must.Sprint(changes["ro-web"].Error))
	must.Eq(t, "", changes["ro-web"].Error)
	must.Eq(t, structs.ReleaseChangeUnchanged, changes["config/ro"].Action)
	must.Eq(t, "", changes["config/ro"].Error)

	// A changed job: its diff, and the mark that this token can't apply it.
	changed := job.Copy()
	changed.Meta = map[string]string{"changed": "yes"}
	changes, err = plan(reader.SecretID, &structs.ReleaseResource{Type: structs.ReleaseResourceJob, Job: changed}, variable())
	must.NoError(t, err)
	web := changes["ro-web"]
	must.Eq(t, structs.ReleaseChangeUpdate, web.Action)
	must.NotNil(t, web.JobDiff)
	must.Eq(t, structs.DiffTypeEdited, web.JobDiff.Type)
	must.StrContains(t, web.Error, "Permission denied")
	// Only the right is missing: the change is not checked, and no
	// refusal of Rigger's plan (review of fix/rigger-review-2026-12-01,
	// item B6).
	must.Eq(t, "the token may not write job", web.NotChecked)

	// A job the servers refuse is refused for this token too.
	broken := job.Copy()
	broken.TaskGroups[0].Tasks[0].Driver = ""
	changes, err = plan(reader.SecretID, &structs.ReleaseResource{Type: structs.ReleaseResourceJob, Job: broken}, variable())
	must.NoError(t, err)
	must.NotEq(t, "", changes["ro-web"].Error)
	must.StrNotContains(t, changes["ro-web"].Error, "Permission denied")
	must.Eq(t, "", changes["ro-web"].NotChecked)

	// The token can't apply.
	var resp structs.ReleaseApplyResponse
	err = msgpackrpc.CallWithCodec(c.codec, "Release.Apply", &structs.ReleaseApplyRequest{
		Name: "ro", Pack: &structs.ReleasePack{Name: "ro"},
		Resources:    []*structs.ReleaseResource{{Type: structs.ReleaseResourceJob, Job: changed.Copy()}, variable()},
		WriteRequest: structs.WriteRequest{Region: "global", Namespace: "default", AuthToken: reader.SecretID},
	}, &resp)
	must.ErrorContains(t, err, "Permission denied")

	// Without the read right on releases there is no plan.
	jobsOnly := mock.CreatePolicyAndToken(t, c.srv.State(), 1021, "jobs-read", `namespace "default" { policy = "read" }`)
	_, err = plan(jobsOnly.SecretID, &structs.ReleaseResource{Type: structs.ReleaseResourceJob, Job: job.Copy()})
	must.ErrorContains(t, err, "Permission denied")
}

// TestRelease_RevisionVariablesACL checks that a revision does not reveal
// the values of its Variables to a token that may not read them (clean room
// bugfix): Release.GetRevision leaves them out, the object API and the
// object events carry no encoded content.
func TestRelease_RevisionVariablesACL(t *testing.T) {
	ci.Parallel(t)
	c, cleanup := newReleaseTestClient(t)
	defer cleanup()

	_, err := c.apply("default", "vars", &structs.ReleaseApplyRequest{
		Pack: &structs.ReleasePack{Name: "vars"},
		Resources: []*structs.ReleaseResource{
			{Type: structs.ReleaseResourceJob, Job: testReleaseJob("vars-web")},
			{Type: structs.ReleaseResourceVariable, Variable: &structs.VariableDecrypted{
				VariableMetadata: structs.VariableMetadata{Path: "config/vars"},
				Items:            map[string]string{"password": "s3cret"},
			}},
		},
	})
	must.NoError(t, err)

	reader := mock.CreatePolicyAndToken(t, c.srv.State(), 1010, "release-reader", `
namespace "default" {
  policy = "read"
  object "rigger.norca.io/Release" { capabilities = ["read"] }
  object "rigger.norca.io/ReleaseRevision" { capabilities = ["read"] }
}`)

	// The root token sees every resource and the content.
	full := c.revision("default", "vars", 1)
	must.Len(t, 2, full.Resources)
	must.NotEq(t, "", full.Spec.Content)

	// The reader gets the job only, without the content.
	var resp structs.SingleReleaseRevisionResponse
	must.NoError(t, msgpackrpc.CallWithCodec(c.codec, "Release.GetRevision", &structs.ReleaseRevisionRequest{
		Name: "vars", Revision: 1,
		QueryOptions: structs.QueryOptions{Region: "global", Namespace: "default", AuthToken: reader.SecretID},
	}, &resp))
	must.NotNil(t, resp.Revision)
	must.Len(t, 1, resp.Revision.Resources)
	must.Eq(t, structs.ReleaseResourceJob, resp.Revision.Resources[0].Type)
	must.Eq(t, "", resp.Revision.Spec.Content)

	getObject := func(token string) *structs.CustomObject {
		var out structs.SingleCustomObjectResponse
		must.NoError(t, msgpackrpc.CallWithCodec(c.codec, "CustomObject.GetCustomObject", &structs.CustomObjectSpecificRequest{
			Group: structs.ReleaseObjectGroup, Kind: structs.ReleaseRevisionKind, Name: "vars.1",
			QueryOptions: structs.QueryOptions{Region: "global", Namespace: "default", AuthToken: token},
		}, &out))
		must.NotNil(t, out.Object)
		return out.Object
	}
	must.MapContainsKey(t, getObject(c.token).Spec, "content")
	must.MapNotContainsKey(t, getObject(reader.SecretID).Spec, "content")

	var list structs.CustomObjectListResponse
	must.NoError(t, msgpackrpc.CallWithCodec(c.codec, "CustomObject.List", &structs.CustomObjectListRequest{
		Group: structs.ReleaseObjectGroup, Kind: structs.ReleaseRevisionKind,
		QueryOptions: structs.QueryOptions{Region: "global", Namespace: "default", AuthToken: reader.SecretID},
	}, &list))
	must.Len(t, 1, list.Objects)
	must.MapNotContainsKey(t, list.Objects[0].Spec, "content")

	// The stored object keeps its content (rollback needs it).
	stored, err := c.srv.State().CustomObjectByName(nil, structs.ReleaseObjectGroup, structs.ReleaseRevisionKind, "default", "vars.1")
	must.NoError(t, err)
	must.MapContainsKey(t, stored.Spec, "content")
	must.MapNotContainsKey(t, structs.WithoutRevisionContent(stored).Spec, "content")
}

func TestReleaseResources_Encoding(t *testing.T) {
	ci.Parallel(t)
	resources := testReleasePack("enc")
	content, digest, err := structs.EncodeReleaseResources(resources)
	must.NoError(t, err)
	must.StrHasPrefix(t, "sha256:", digest)
	decoded, err := structs.DecodeReleaseResources(content)
	must.NoError(t, err)
	must.Len(t, len(resources), decoded)
	must.Eq(t, resources[0].Job.ID, decoded[0].Job.ID)
	must.Eq(t, resources[5].Variable.Items, decoded[5].Variable.Items)

	// The writer and the reader have one limit for the size before the
	// compression, which hardly depends on the size of the content.
	job := &structs.ReleaseResource{Type: structs.ReleaseResourceJob, Job: testReleaseJob("enc")}
	job.Source = strings.Repeat("a", structs.MaxReleaseResourcesSize-64<<10)
	content, _, err = structs.EncodeReleaseResources([]*structs.ReleaseResource{job})
	must.NoError(t, err)
	decoded, err = structs.DecodeReleaseResources(content)
	must.NoError(t, err)
	must.Eq(t, job.Source, decoded[0].Source)

	job.Source = strings.Repeat("a", structs.MaxReleaseResourcesSize)
	_, _, err = structs.EncodeReleaseResources([]*structs.ReleaseResource{job})
	must.ErrorContains(t, err, "too large for a release")
	must.ErrorContains(t, err, "at most 8388608")
	_, err = structs.DecodeReleaseResources(gzipBase64(t, make([]byte, structs.MaxReleaseResourcesSize+1)))
	must.ErrorIs(t, err, structs.ErrReleaseRevisionContent)
	must.ErrorContains(t, err, "more than 8388608 bytes")
}

func gzipBase64(t *testing.T, raw []byte) string {
	t.Helper()
	var zipped bytes.Buffer
	zw := gzip.NewWriter(&zipped)
	_, err := zw.Write(raw)
	must.NoError(t, err)
	must.NoError(t, zw.Close())
	return base64.StdEncoding.EncodeToString(zipped.Bytes())
}

// Resources that no server could read again are refused before anything is
// written.
func TestRelease_TooLargeResources(t *testing.T) {
	ci.Parallel(t)
	c, cleanup := newReleaseTestClient(t)
	defer cleanup()

	_, err := c.apply("default", "big", &structs.ReleaseApplyRequest{
		Pack: &structs.ReleasePack{Name: "p"},
		Resources: []*structs.ReleaseResource{{
			Type: structs.ReleaseResourceJob, Job: testReleaseJob("big"), Source: strings.Repeat("a", structs.MaxReleaseResourcesSize),
		}},
	})
	must.ErrorContains(t, err, "too large for a release")
	must.Nil(t, c.get("default", "big"))
	job, err := c.srv.State().JobByID(nil, "default", "big")
	must.NoError(t, err)
	must.Nil(t, job)
}

// A release with a revision that can't be read is uninstalled by the list of
// its resources. The answer warns of what was not done.
func TestRelease_UninstallUnreadableRevision(t *testing.T) {
	ci.Parallel(t)
	c, cleanup := newReleaseTestClient(t)
	defer cleanup()
	store := c.srv.State()

	hook := testReleaseJob("app-cleanup")
	hook.Type = structs.JobTypeBatch
	hook.Meta = map[string]string{structs.ReleaseMetaHook: structs.ReleaseHookPreDelete}
	_, err := c.apply("default", "app", &structs.ReleaseApplyRequest{
		Pack: &structs.ReleasePack{Name: "p"},
		Resources: []*structs.ReleaseResource{
			{Type: structs.ReleaseResourceJob, Job: testReleaseJob("app-web")},
			{Type: structs.ReleaseResourceJob, Job: hook},
		},
	})
	must.NoError(t, err)

	obj, err := store.CustomObjectByName(nil, structs.ReleaseObjectGroup, structs.ReleaseRevisionKind, "default", "app.1")
	must.NoError(t, err)
	obj = obj.Copy()
	obj.Spec["content"] = gzipBase64(t, make([]byte, structs.MaxReleaseResourcesSize+1))
	index, err := store.LatestIndex()
	must.NoError(t, err)
	must.NoError(t, store.UpsertCustomObject(structs.MsgTypeTestSetup, index+1, obj, obj.ModifyIndex))

	resp, err := c.uninstall("default", "app", "")
	must.NoError(t, err)
	must.Nil(t, c.get("default", "app"))
	job, err := store.JobByID(nil, "default", "app-web")
	must.NoError(t, err)
	must.True(t, job == nil || job.Stop)
	warnings := strings.Join(resp.Release.Status.LastOperation.Warnings, "\n")
	must.StrContains(t, warnings, "the hooks of revision 1 don't run")
	must.StrContains(t, warnings, "the hook jobs of revision 1 may be left")
}
