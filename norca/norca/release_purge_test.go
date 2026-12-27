// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package norca

import (
	"net/http"
	"testing"
	"time"

	msgpackrpc "github.com/hashicorp/net-rpc-msgpackrpc"
	"github.com/shoenig/test/must"
	"github.com/shoenig/test/wait"

	"github.com/bacanoo-io/norca/norca/ci"
	"github.com/bacanoo-io/norca/norca/helper/pointer"
	"github.com/bacanoo-io/norca/norca/norca/mock"
	"github.com/bacanoo-io/norca/norca/norca/structs"
)

// newReleasePurgeTest returns a server whose secret store is open.
func newReleasePurgeTest(t *testing.T, cb func(*Config)) *releaseTestClient {
	t.Helper()
	et := newEngineTest(t, cb)
	c := &releaseTestClient{t: t, srv: et.s, codec: rpcClient(t, et.s), token: et.root.SecretID}
	must.Wait(t, wait.InitialSuccess(wait.ErrorFunc(et.s.releases.ensureKinds),
		wait.Timeout(10*time.Second), wait.Gap(50*time.Millisecond)))
	return c
}

func (c *releaseTestClient) putSecret(namespace, path string) {
	c.t.Helper()
	req := secretWriteReq(path, c.token, structs.SecretItems{"password": "x"})
	req.Namespace = namespace
	var resp structs.SecretWriteResponse
	must.NoError(c.t, c.srv.RPC(structs.SecretUpsertRPCMethod, req, &resp))
}

func (c *releaseTestClient) namespaceExists(name string) bool {
	c.t.Helper()
	ns, err := c.srv.State().NamespaceByName(nil, name)
	must.NoError(c.t, err)
	return ns != nil
}

func (c *releaseTestClient) applyNamespaces(name string, req *structs.ReleaseApplyRequest, namespaces ...string) (*structs.ReleaseApplyResponse, error) {
	req.Pack = &structs.ReleasePack{Name: name}
	for _, ns := range namespaces {
		req.Resources = append(req.Resources, releaseNamespace(ns, "v1"))
	}
	return c.apply("default", name, req)
}

func (c *releaseTestClient) uninstallWith(name string, req *structs.ReleaseDeleteRequest) (*structs.ReleaseDeleteResponse, error) {
	req.Name = name
	req.WriteRequest = structs.WriteRequest{Region: "global", Namespace: "default", AuthToken: c.token}
	var resp structs.ReleaseDeleteResponse
	err := msgpackrpc.CallWithCodec(c.codec, "Release.Delete", req, &resp)
	return &resp, err
}

func namespaceChange(t *testing.T, changes []*structs.ReleaseResourceChange, name string) *structs.ReleaseResourceChange {
	t.Helper()
	for _, c := range changes {
		if c.Type == structs.ReleaseResourceNamespace && c.Name == name {
			return c
		}
	}
	t.Fatalf("no change of the namespace %q", name)
	return nil
}

func mustPurgeRefused(t *testing.T, err error, namespace string) {
	t.Helper()
	must.ErrorContains(t, err, `namespace "`+namespace+`" (1 secret(s))`)
	must.StrNotContains(t, err.Error(), "app/db")
	code, _, ok := structs.CodeFromRPCCodedErr(err)
	must.True(t, ok, must.Sprint(err))
	must.Eq(t, http.StatusConflict, code)
}

// An upgrade that drops a namespace with secrets says so before it changes
// anything, and deletes them only when the request says so.
func TestRelease_PurgeSecrets_Upgrade(t *testing.T) {
	ci.Parallel(t)
	c := newReleasePurgeTest(t, nil)
	_, err := c.applyNamespaces("app", &structs.ReleaseApplyRequest{}, "team", "stays")
	must.NoError(t, err)
	c.putSecret("team", "app/db")
	c.putSecret("stays", "app/db")

	plan, err := c.applyNamespaces("app", &structs.ReleaseApplyRequest{DryRun: true}, "stays", "new")
	must.NoError(t, err)
	change := namespaceChange(t, plan.Changes, "team")
	must.Eq(t, structs.ReleaseChangeDelete, change.Action)
	must.Eq(t, "1 secret(s)", change.Purge)
	must.StrContains(t, change.Error, "--purge-secrets")
	must.Eq(t, "", namespaceChange(t, plan.Changes, "stays").Purge)

	plan, err = c.applyNamespaces("app", &structs.ReleaseApplyRequest{DryRun: true, PurgeSecrets: true}, "stays", "new")
	must.NoError(t, err)
	change = namespaceChange(t, plan.Changes, "team")
	must.Eq(t, "1 secret(s)", change.Purge)
	must.Eq(t, "", change.Error)

	_, err = c.applyNamespaces("app", &structs.ReleaseApplyRequest{}, "stays", "new")
	mustPurgeRefused(t, err, "team")
	must.True(t, c.namespaceExists("team"))
	must.False(t, c.namespaceExists("new"))
	must.SliceLen(t, 1, c.history("default", "app"))
	must.Eq(t, structs.ReleasePhaseDeployed, c.get("default", "app").Status.Phase)

	_, err = c.applyNamespaces("app", &structs.ReleaseApplyRequest{PurgeSecrets: true}, "stays", "new")
	must.NoError(t, err)
	must.False(t, c.namespaceExists("team"))
	must.True(t, c.namespaceExists("stays"))
	must.True(t, c.get("default", "app").Status.LastOperation.PurgeSecrets)
}

func TestRelease_PurgeSecrets_Uninstall(t *testing.T) {
	ci.Parallel(t)
	c := newReleasePurgeTest(t, nil)
	_, err := c.applyNamespaces("app", &structs.ReleaseApplyRequest{}, "team", "empty")
	must.NoError(t, err)
	c.putSecret("team", "app/db")

	plan, err := c.uninstallWith("app", &structs.ReleaseDeleteRequest{DryRun: true, PurgeSecrets: true})
	must.NoError(t, err)
	must.Eq(t, "1 secret(s)", namespaceChange(t, plan.Changes, "team").Purge)
	must.Eq(t, "", namespaceChange(t, plan.Changes, "team").Error)
	must.Eq(t, "", namespaceChange(t, plan.Changes, "empty").Purge)
	must.Eq(t, structs.ReleasePhaseDeployed, c.get("default", "app").Status.Phase)

	_, err = c.uninstallWith("app", &structs.ReleaseDeleteRequest{})
	mustPurgeRefused(t, err, "team")
	must.True(t, c.namespaceExists("team"))
	must.True(t, c.namespaceExists("empty"))
	must.Eq(t, structs.ReleasePhaseDeployed, c.get("default", "app").Status.Phase)

	_, err = c.uninstallWith("app", &structs.ReleaseDeleteRequest{PurgeSecrets: true})
	must.NoError(t, err)
	must.False(t, c.namespaceExists("team"))
	must.Nil(t, c.get("default", "app"))
}

// An uninstall that keeps the resources deletes no namespace.
func TestRelease_PurgeSecrets_UninstallOrphan(t *testing.T) {
	ci.Parallel(t)
	c := newReleasePurgeTest(t, nil)
	_, err := c.applyNamespaces("app", &structs.ReleaseApplyRequest{}, "team")
	must.NoError(t, err)
	c.putSecret("team", "app/db")

	plan, err := c.uninstallWith("app", &structs.ReleaseDeleteRequest{DryRun: true, Propagation: structs.ReleasePropagationOrphan})
	must.NoError(t, err)
	must.SliceEmpty(t, plan.Changes)
	_, err = c.uninstallWith("app", &structs.ReleaseDeleteRequest{Propagation: structs.ReleasePropagationOrphan})
	must.NoError(t, err)
	must.True(t, c.namespaceExists("team"))
}

// A rollback never deletes secrets: the revision it was made of says nothing of
// those written since.
func TestRelease_PurgeSecrets_Rollback(t *testing.T) {
	ci.Parallel(t)
	c := newReleasePurgeTest(t, nil)
	_, err := c.applyNamespaces("app", &structs.ReleaseApplyRequest{}, "stays")
	must.NoError(t, err)
	_, err = c.applyNamespaces("app", &structs.ReleaseApplyRequest{PurgeSecrets: true}, "stays", "team")
	must.NoError(t, err)
	c.putSecret("team", "app/db")

	_, err = c.rollback("default", "app", 1)
	mustPurgeRefused(t, err, "team")
	must.StrNotContains(t, err.Error(), "--purge-secrets")
	must.True(t, c.namespaceExists("team"))
	must.SliceLen(t, 2, c.history("default", "app"))
}

// The restore of a failed atomic operation deletes a namespace that the operation
// made, but not the secrets that somebody wrote into it, whatever the request said.
func TestRelease_PurgeSecrets_AtomicRestore(t *testing.T) {
	ci.Parallel(t)
	var c *releaseTestClient
	c = newReleasePurgeTest(t, func(cfg *Config) {
		cfg.releaseBeforeRestore = func(_ string, ref *structs.ReleaseResourceRef) {
			if ref.Type == structs.ReleaseResourceNamespace && ref.Name == "team" {
				c.putSecret("team", "app/db")
			}
		}
	})
	_, err := c.applyNamespaces("app", &structs.ReleaseApplyRequest{}, "stays")
	must.NoError(t, err)
	_, err = c.applyNamespaces("app", &structs.ReleaseApplyRequest{PurgeSecrets: true, Atomic: pointer.Of(true),
		Resources: []*structs.ReleaseResource{releaseFailingJob("bad")}}, "stays", "team")
	must.ErrorContains(t, err, "1 secret(s)")
	must.True(t, c.namespaceExists("team"))
}

// Who may not delete the namespace is not told what is in it.
func TestRelease_PurgeSecrets_Token(t *testing.T) {
	ci.Parallel(t)
	c := newReleasePurgeTest(t, nil)
	_, err := c.applyNamespaces("app", &structs.ReleaseApplyRequest{}, "team")
	must.NoError(t, err)
	c.putSecret("team", "app/db")
	token := mock.CreatePolicyAndToken(t, c.srv.State(), 5000, "releases",
		`namespace "default" {
  policy = "write"
  object "rigger.norca.io/Release" { capabilities = ["read", "write"] }
  variables { path "*" { capabilities = ["read", "write"] } }
}`)

	req := func(dryRun bool) *structs.ReleaseApplyRequest {
		return &structs.ReleaseApplyRequest{Pack: &structs.ReleasePack{Name: "app"}, DryRun: dryRun,
			Resources: []*structs.ReleaseResource{releaseVariable("app/v", "v1")}}
	}
	plan, err := c.applyAs(token.SecretID, "default", "app", req(true))
	must.NoError(t, err)
	change := namespaceChange(t, plan.Changes, "team")
	must.Eq(t, "", change.Purge)
	must.Eq(t, structs.ErrPermissionDenied.Error(), change.Error)
	must.Eq(t, "the token may not write namespace", change.NotChecked)

	_, err = c.applyAs(token.SecretID, "default", "app", req(false))
	must.ErrorContains(t, err, structs.ErrPermissionDenied.Error())
	must.StrNotContains(t, err.Error(), "1 secret(s)")
	must.True(t, c.namespaceExists("team"))
}

// A namespace that somebody deleted and made again is not the release's to
// delete: its secrets don't stop the operation.
func TestRelease_PurgeSecrets_Recreated(t *testing.T) {
	ci.Parallel(t)
	c := newReleasePurgeTest(t, nil)
	_, err := c.applyNamespaces("app", &structs.ReleaseApplyRequest{}, "team", "stays")
	must.NoError(t, err)
	c.dropNamespace("team")
	c.putNamespace(&structs.Namespace{Name: "team"})
	c.putSecret("team", "app/db")

	_, err = c.applyNamespaces("app", &structs.ReleaseApplyRequest{}, "stays")
	must.NoError(t, err)
	must.True(t, c.namespaceExists("team"))
}
