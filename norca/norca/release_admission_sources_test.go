// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package norca

import (
	"testing"

	"github.com/shoenig/test/must"

	"github.com/bacanoo-io/norca/norca/ci"
	"github.com/bacanoo-io/norca/norca/norca/structs"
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
