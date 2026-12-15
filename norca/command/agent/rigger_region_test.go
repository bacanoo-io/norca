// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package agent

import (
	"testing"
	"testing/fstest"
	"time"

	"github.com/shoenig/test/must"
	"github.com/shoenig/test/wait"

	"github.com/bacanoo-io/norca/norca/api"
	"github.com/bacanoo-io/norca/norca/ci"
	"github.com/bacanoo-io/norca/norca/norca/structs"
	"github.com/bacanoo-io/norca/norca/testutil"
	rigger "github.com/bacanoo-io/norca/rigger"
)

// A stack is of one region: the servers of another refuse to plan, apply
// and destroy it before any plan, with the error of a request for another
// region (every region is its own cluster) and the HTTP status 400.
func TestRigger_StackOfOtherRegionRefused(t *testing.T) {
	ci.Parallel(t)

	eng, err := rigger.New()
	must.NoError(t, err)

	st, diags := eng.LoadStack(t.Context(), fstest.MapFS{
		"s/stack.hcl":              {Data: []byte("rigger {\n  name      = \"away\"\n  region    = \"elsewhere\"\n  namespace = \"default\"\n}\n\nmodule \"one\" {\n  source = \"./modules/m\"\n}\n")},
		"s/modules/m/metadata.hcl": {Data: []byte("module {\n  name    = \"m\"\n  version = \"1.0.0\"\n}\n")},
		"s/modules/m/x.var.hcl":    {Data: []byte("variable \"x\" {\n  path = \"away/one\"\n\n  items {\n    region = rigger.region\n  }\n}\n")},
	}, "s")
	must.False(t, diags.HasErrors(), must.Sprint(diags))

	files, err := packageArchive(st)
	must.NoError(t, err)

	httpACLTest(t, nil, func(s *TestAgent) {
		testutil.WaitForLeader(t, s.RPC)

		client := s.Client()
		client.SetSecretID(s.RootToken.SecretID)

		req := &api.RiggerStackRequest{Files: files}
		want := "region elsewhere is not served here: every region is its own cluster; " +
			"send the request to an address of region elsewhere"

		_, _, err := client.Rigger().StackPlan(req, nil)
		must.ErrorContains(t, err, want, must.Sprint("plan"))
		must.ErrorContains(t, err, "400", must.Sprint("plan"))

		_, _, err = client.Rigger().StackApply(req, nil)
		must.ErrorContains(t, err, want, must.Sprint("apply"))
		must.ErrorContains(t, err, "400", must.Sprint("apply"))

		_, _, err = client.Rigger().StackDestroy(req, nil)
		must.ErrorContains(t, err, want, must.Sprint("destroy"))
		must.ErrorContains(t, err, "400", must.Sprint("destroy"))
	})
}

// regionStackFiles is the archive of a stack of one release whose Variables
// item records rigger.region; region is the region its rigger block names,
// none when empty.
func regionStackFiles(t *testing.T, name, region string) []byte {
	t.Helper()

	block := "rigger {\n  name      = \"" + name + "\"\n  namespace = \"default\"\n"
	if region != "" {
		block += "  region    = \"" + region + "\"\n"
	}

	eng, err := rigger.New()
	must.NoError(t, err)

	st, diags := eng.LoadStack(t.Context(), fstest.MapFS{
		"s/stack.hcl":              {Data: []byte(block + "}\n\nmodule \"one\" {\n  source = \"./modules/m\"\n}\n")},
		"s/modules/m/metadata.hcl": {Data: []byte("module {\n  name    = \"m\"\n  version = \"1.0.0\"\n}\n")},
		"s/modules/m/x.var.hcl":    {Data: []byte("variable \"x\" {\n  path = \"" + name + "/one\"\n\n  items {\n    region = rigger.region\n  }\n}\n")},
	}, "s")
	must.False(t, diags.HasErrors(), must.Sprint(diags))

	files, err := packageArchive(st)
	must.NoError(t, err)

	return files
}

// The servers run a stack in their own region: one that names no region is
// of it, its plan and its releases too, and one that names another region is
// refused.
func TestRiggerStack_RegionOfServers(t *testing.T) {
	ci.Parallel(t)

	here := &api.RiggerStackRequest{Files: regionStackFiles(t, "here", "")}
	away := &api.RiggerStackRequest{Files: regionStackFiles(t, "away", "us")}

	httpACLTest(t, func(c *Config) { c.Region = "eu" }, func(s *TestAgent) {
		testutil.WaitForLeader(t, s.RPC)

		client := s.Client()
		client.SetSecretID(s.RootToken.SecretID)

		var plan *api.RiggerStackPlanResponse

		// The kinds of Rigger are registered by the leader after its
		// election.
		must.Wait(t, wait.InitialSuccess(wait.ErrorFunc(func() error {
			var err error
			plan, _, err = client.Rigger().StackPlan(here, nil)

			return err
		}), wait.Timeout(30*time.Second), wait.Gap(100*time.Millisecond)))
		must.Eq(t, "eu", plan.Plan.Region)

		op, _, err := client.Rigger().StackApply(here, nil)
		must.NoError(t, err)
		must.Eq(t, "Succeeded", waitOperation(t, client, op.Name).Status.Phase)

		v, _, err := client.Variables().Read("here/one", nil)
		must.NoError(t, err)
		must.Eq(t, "eu", v.Items["region"], must.Sprint("rigger.region of the release"))

		// Planned again, by the same servers, nothing changes: the region
		// of the releases is in their digests.
		plan, _, err = client.Rigger().StackPlan(here, nil)
		must.NoError(t, err)
		mustUnchanged(t, plan.Plan)

		_, _, err = client.Rigger().StackPlan(away, nil)
		must.ErrorContains(t, err, structs.RegionNotServedMsg("us"))
		must.ErrorContains(t, err, "400")
	})
}

// mustUnchanged fails unless the plan has releases, each unchanged.
func mustUnchanged(t *testing.T, plan *api.RiggerStackPlan) {
	t.Helper()

	must.NotNil(t, plan)
	must.SliceNotEmpty(t, plan.Releases)

	for _, r := range plan.Releases {
		must.Eq(t, string(rigger.ActionUnchanged), r.Action, must.Sprintf("release %s/%s", r.Release.Namespace, r.Release.Name))
	}
}

// The servers of eu apply a stack that names no region with the values of
// its regions/eu.vars.hcl over the defaults of its variables: the quota of
// its release has the limit of that file, the plan names the file, and a
// plan after the apply changes nothing.
func TestRiggerStack_RegionValues(t *testing.T) {
	ci.Parallel(t)

	eng, err := rigger.New()
	must.NoError(t, err)

	st, diags := eng.LoadStack(t.Context(), fstest.MapFS{
		"s/stack.hcl": {Data: []byte("rigger {\n  name      = \"limits\"\n  namespace = \"default\"\n}\n\n" +
			"module \"quota\" {\n  source = \"./modules/q\"\n  values = { cpu = var.cpu }\n}\n")},
		"s/variables.hcl":           {Data: []byte("variable \"cpu\" {\n  type    = number\n  default = 1000\n}\n")},
		"s/regions/eu.vars.hcl":     {Data: []byte("cpu = 2500\n")},
		"s/regions/us.vars.hcl":     {Data: []byte("cpu = 4000\n")},
		"s/modules/q/metadata.hcl":  {Data: []byte("module {\n  name    = \"q\"\n  version = \"1.0.0\"\n}\n")},
		"s/modules/q/variables.hcl": {Data: []byte("variable \"cpu\" {\n  type = number\n}\n")},
		"s/modules/q/limits.quota.hcl": {Data: []byte("quota \"limits\" {\n  limit {\n    region = rigger.region\n\n" +
			"    region_limit {\n      cpu = var.cpu\n    }\n  }\n}\n")},
	}, "s")
	must.False(t, diags.HasErrors(), must.Sprint(diags))

	files, err := packageArchive(st)
	must.NoError(t, err)

	req := &api.RiggerStackRequest{Files: files}

	httpACLTest(t, func(c *Config) { c.Region = "eu" }, func(s *TestAgent) {
		testutil.WaitForLeader(t, s.RPC)

		client := s.Client()
		client.SetSecretID(s.RootToken.SecretID)

		var plan *api.RiggerStackPlanResponse

		// The kinds of Rigger are registered by the leader after its
		// election.
		must.Wait(t, wait.InitialSuccess(wait.ErrorFunc(func() error {
			var err error
			plan, _, err = client.Rigger().StackPlan(req, nil)

			return err
		}), wait.Timeout(30*time.Second), wait.Gap(100*time.Millisecond)))
		must.Eq(t, "eu", plan.Plan.Region)
		must.Eq(t, "regions/eu.vars.hcl", plan.Plan.RegionFile)

		op, _, err := client.Rigger().StackApply(req, nil)
		must.NoError(t, err)
		must.Eq(t, "Succeeded", waitOperation(t, client, op.Name).Status.Phase)

		q, _, err := client.Quotas().Info("limits", nil)
		must.NoError(t, err)
		must.Len(t, 1, q.Limits)
		must.Eq(t, "eu", q.Limits[0].Region)
		must.NotNil(t, q.Limits[0].RegionLimit)
		must.NotNil(t, q.Limits[0].RegionLimit.CPU)
		must.Eq(t, 2500, *q.Limits[0].RegionLimit.CPU, must.Sprint("the cpu of regions/eu.vars.hcl"))

		plan, _, err = client.Rigger().StackPlan(req, nil)
		must.NoError(t, err)
		mustUnchanged(t, plan.Plan)
	})
}
