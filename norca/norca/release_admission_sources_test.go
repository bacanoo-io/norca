// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package norca

import (
	"encoding/json"
	"testing"
	"time"

	msgpackrpc "github.com/hashicorp/net-rpc-msgpackrpc"
	"github.com/shoenig/test/must"
	"github.com/shoenig/test/wait"

	"github.com/bacanoo-io/norca/norca/ci"
	"github.com/bacanoo-io/norca/norca/norca/mock"
	"github.com/bacanoo-io/norca/norca/norca/structs"
	rigger "github.com/bacanoo-io/norca/rigger"
	"github.com/bacanoo-io/norca/rigger/index"
)

// upsertAdmission writes an admission policy of one rule on the releases
// of the namespace default.
func (p *riggerPackageTest) upsertAdmission(name, expression, message string) {
	p.t.Helper()

	var out structs.GenericResponse
	must.NoError(p.t, p.r.s.RPC("AdmissionPolicy.UpsertAdmissionPolicies", &structs.AdmissionPolicyUpsertRequest{
		AdmissionPolicies: []*structs.AdmissionPolicy{{
			Name:  name,
			Match: &structs.AdmissionPolicyMatch{Namespaces: []string{"default"}, Resources: []string{structs.AdmissionResourceRelease}},
			Rules: []*structs.AdmissionPolicyRule{{Expression: expression, Message: message}},
		}},
		WriteRequest: structs.WriteRequest{Region: "global", AuthToken: p.r.token},
	}, &out))
}

// What the servers evaluate of a package is rendered by them, and an
// admission rule sees the sources they checked (release.sources): a rule
// that takes only signed sources of registries admits a stack of a signed
// module of the global registry and refuses one that also has a module of
// a git repository. A release a client renders has no sources: the rule
// refuses it.
func TestRiggerPackage_ServerRendered(t *testing.T) {
	ci.Parallel(t)

	p := newRiggerPackageTest(t)

	registryOnly := p.pack(redisStack, nil)
	withGit := p.pack(redisStack+"\nmodule \"web\" {\n  source = \""+p.modules.url()+"//modules/web\"\n}\n", nil)

	p.planReady(RiggerStackRequest{Files: registryOnly})

	p.upsertAdmission("server-rendered", "release.pack.serverRendered", "only packs the server rendered are allowed")
	p.upsertAdmission("signed-registries", `release.sources.all(s, s.kind == "registry" && s.signed)`,
		"only signed sources of registries are allowed")

	plan, err := p.plan(RiggerStackRequest{Files: registryOnly})
	must.NoError(t, err)
	must.NoError(t, plan.Plan.CheckRefused())

	plan, err = p.plan(RiggerStackRequest{Files: withGit})
	if err == nil {
		err = plan.Plan.CheckRefused()
	}

	must.ErrorContains(t, err, "only signed sources of registries are allowed")
	must.StrNotContains(t, err.Error(), "only packs the server rendered are allowed")

	var resp structs.ReleaseApplyResponse
	err = p.r.s.RPC("Release.Apply", &structs.ReleaseApplyRequest{
		Name:         "app",
		Pack:         &structs.ReleasePack{Name: "app", ServerRendered: true},
		Resources:    []*structs.ReleaseResource{{Type: structs.ReleaseResourceJob, Job: testReleaseJob("app")}},
		WriteRequest: structs.WriteRequest{Region: "global", Namespace: "default", AuthToken: p.r.token},
	}, &resp)
	must.Error(t, err, must.Sprint("a release a client renders has no sources a rule could admit"))
}

// The kind of a source is the servers' to say: a module of a registry
// block of the stack is of a registry only when its repository is a
// registry the servers have, and of git otherwise, whatever the stack
// calls it.
func TestRiggerPackage_SourceKind(t *testing.T) {
	ci.Parallel(t)

	p := newRiggerPackageTest(t)

	stack := "rigger {\n  name      = \"site\"\n  region    = \"global\"\n  namespace = \"default\"\n\n" +
		"  registry \"acme\" {\n    source = \"" + p.modules.url() + "\"\n  }\n}\n\n" +
		"module \"web\" {\n  source  = \"acme/web\"\n  version = \"1.0.0\"\n}\n"
	archive := p.pack(stack, nil)

	p.planReady(RiggerStackRequest{Files: archive})
	p.upsertAdmission("registries", `release.sources.all(s, s.kind == "registry")`, "only sources of registries are allowed")

	plan, err := p.plan(RiggerStackRequest{Files: archive})
	if err == nil {
		err = plan.Plan.CheckRefused()
	}

	must.ErrorContains(t, err, "only sources of registries are allowed")

	must.NoError(t, p.r.apply("mods", map[string]any{"type": "git", "source": p.modules.url()}))

	plan, err = p.plan(RiggerStackRequest{Files: archive})
	must.NoError(t, err)
	must.NoError(t, plan.Plan.CheckRefused())
}

// A caller that may not read the registries learns of a version the index
// of the servers refuses only that it is refused: not the reason of the
// index. One that may read them learns the reason.
func TestRiggerPackage_RefusalWithoutRead(t *testing.T) {
	ci.Parallel(t)

	p := newRiggerPackageTest(t)
	archive := p.pack(redisStack, nil)

	p.planReady(RiggerStackRequest{Files: archive})

	const reason = "the cache leaks its keys"

	advisories, err := json.Marshal(index.Advisories{Advisories: []index.Advisory{{
		Kind: index.KindModule, Namespace: "norca", Name: "redis", Version: "0.4.3",
		Level: index.LevelBlocked, Reason: reason, Decision: "https://example.com/decisions/1",
	}}})
	must.NoError(t, err)

	p.list(p.key, map[string]string{redisKeyFile: publicKey(t, p.key), index.AdvisoriesFile: string(advisories)})

	_, err = p.r.sync(structs.RiggerGlobalRegistry)
	must.NoError(t, err)

	_, err = p.plan(RiggerStackRequest{Files: archive})
	must.ErrorContains(t, err, reason)

	planner := mock.CreatePolicyAndToken(t, p.r.s.State(), 1001, "planner",
		`namespace "default" { object "rigger.norca.io/Release" { capabilities = ["read"] } }`)
	p.r = p.r.as(planner.SecretID)

	_, err = p.plan(RiggerStackRequest{Files: archive})
	must.ErrorContains(t, err, "norca/redis 0.4.3: the global registry refuses the version")
	must.StrNotContains(t, err.Error(), reason)
}

// The sources the servers checked are kept with the revision, and a
// rollback to it is admitted by them: a rule on release.sources holds for
// a rollback to a revision of signed sources of registries and not for
// one to a revision of a git source.
func TestRelease_RollbackSources(t *testing.T) {
	ci.Parallel(t)
	c, cleanup := newReleaseTestClient(t)
	defer cleanup()

	request := func(count int) *structs.ReleaseApplyRequest {
		job := testReleaseJob("app")
		job.TaskGroups[0].Count = count

		return &structs.ReleaseApplyRequest{
			Name:         "app",
			Pack:         &structs.ReleasePack{Name: "app"},
			Resources:    []*structs.ReleaseResource{{Type: structs.ReleaseResourceJob, Job: job}},
			WriteRequest: structs.WriteRequest{Region: "global", Namespace: "default", AuthToken: c.token},
		}
	}

	registry := []rigger.CheckedSource{{Release: "app", Kind: rigger.SourceRegistry, Source: "norca/redis", Version: "0.4.3", Signed: true}}
	git := []rigger.CheckedSource{{Release: "app", Kind: rigger.SourceGit, Source: "example.com/acme/modules//web", Version: "1.0.0"}}

	endpoint := NewReleaseEndpoint(c.srv, nil)
	for i, sources := range [][]rigger.CheckedSource{registry, git} {
		var resp structs.ReleaseApplyResponse
		must.NoError(t, endpoint.applyInternal(request(i+1), &resp, true, sources, ""))
	}

	must.Eq(t, []*structs.ReleaseSource{{Kind: rigger.SourceRegistry, Source: "norca/redis", Version: "0.4.3", Signed: true}},
		c.revision("default", "app", 1).Spec.Sources)

	var out structs.GenericResponse
	must.NoError(t, msgpackrpc.CallWithCodec(c.codec, "AdmissionPolicy.UpsertAdmissionPolicies", &structs.AdmissionPolicyUpsertRequest{
		AdmissionPolicies: []*structs.AdmissionPolicy{{
			Name:  "signed-registries",
			Match: &structs.AdmissionPolicyMatch{Namespaces: []string{"default"}, Resources: []string{structs.AdmissionResourceRelease}},
			Rules: []*structs.AdmissionPolicyRule{{
				Expression: `release.sources.all(s, s.kind == "registry" && s.signed)`, Message: "only signed sources of registries are allowed",
			}},
		}},
		WriteRequest: structs.WriteRequest{Region: "global", AuthToken: c.token},
	}, &out))

	resp, err := c.rollback("default", "app", 1)
	must.NoError(t, err)
	must.Eq(t, c.revision("default", "app", 1).Spec.Sources, c.revision("default", "app", resp.Release.Status.Revision).Spec.Sources)

	_, err = c.rollback("default", "app", 2)
	must.ErrorContains(t, err, "only signed sources of registries are allowed")

	// A client that applies a release has no sources: the rule fails, and
	// the policy refuses it.
	_, err = c.apply("default", "app", request(3))
	must.ErrorContains(t, err, "release denied by admission control")
	must.ErrorContains(t, err, "no such key: sources")
}

// A server that has no index of the global registry can't tell a version
// it blocks: it refuses a package with a source of the global registry
// until the registry is synced, and says so to a caller that may read the
// registries; another caller gets the refusal that names only the source.
func TestRiggerPackage_IndexNotSynced(t *testing.T) {
	ci.Parallel(t)

	p := newRiggerPackageTestUnsynced(t)
	archive := p.pack(redisStack, nil)

	must.Wait(t, wait.InitialSuccess(wait.ErrorFunc(p.r.s.releases.ensureKinds),
		wait.Timeout(30*time.Second), wait.Gap(100*time.Millisecond)))

	_, err := p.plan(RiggerStackRequest{Files: archive})
	must.ErrorContains(t, err, "the index of the global registry is not synced on this server yet; run norca rigger registry sync global, or retry")

	planner := mock.CreatePolicyAndToken(t, p.r.s.State(), 1001, "planner",
		`namespace "default" { object "rigger.norca.io/Release" { capabilities = ["read"] } }`)
	root := p.r
	p.r = root.as(planner.SecretID)

	_, err = p.plan(RiggerStackRequest{Files: archive})
	must.ErrorContains(t, err, "norca/redis 0.4.3: the global registry refuses the version")
	must.StrNotContains(t, err.Error(), "not synced")

	p.r = root

	_, err = p.r.sync(structs.RiggerGlobalRegistry)
	must.NoError(t, err)

	plan, err := p.plan(RiggerStackRequest{Files: archive})
	must.NoError(t, err)
	must.NoError(t, plan.Plan.CheckRefused())
}
