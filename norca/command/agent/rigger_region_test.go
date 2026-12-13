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
	"github.com/bacanoo-io/norca/norca/testutil"
	rigger "github.com/bacanoo-io/norca/rigger"
)

// A stack is of one region: the servers of another refuse to plan, apply
// and destroy it, where rigger.region would not be true.
func TestHTTP_RiggerStackRegion(t *testing.T) {
	ci.Parallel(t)

	eng, err := rigger.New()
	must.NoError(t, err)

	st, diags := eng.LoadStack(t.Context(), fstest.MapFS{
		"s/stack.hcl":              {Data: []byte("rigger {\n  name      = \"away\"\n  region    = \"elsewhere\"\n  namespace = \"default\"\n}\n\nmodule \"one\" {\n  source = \"./modules/m\"\n}\n")},
		"s/modules/m/metadata.hcl": {Data: []byte("module {\n  name    = \"m\"\n  version = \"1.0.0\"\n}\n")},
		"s/modules/m/x.var.hcl":    {Data: []byte("variable \"x\" {\n  path = \"away/one\"\n\n  items {\n    region = rigger.region\n  }\n}\n")},
	}, "s")
	must.False(t, diags.HasErrors(), must.Sprint(diags))

	files, err := st.Archive()
	must.NoError(t, err)

	httpACLTest(t, nil, func(s *TestAgent) {
		testutil.WaitForLeader(t, s.RPC)

		client := s.Client()
		client.SetSecretID(s.RootToken.SecretID)

		req := &api.RiggerStackRequest{Files: files}
		want := `is of the region "elsewhere"`

		_, _, err := client.Rigger().StackPlan(req, nil)
		must.ErrorContains(t, err, want, must.Sprint("plan"))
		must.ErrorContains(t, err, "400", must.Sprint("plan"))

		_, _, err = client.Rigger().StackApply(req, nil)
		must.ErrorContains(t, err, want, must.Sprint("apply"))

		_, _, err = client.Rigger().StackDestroy(req, nil)
		must.ErrorContains(t, err, want, must.Sprint("destroy"))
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

	files, err := st.Archive()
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

		_, _, err = client.Rigger().StackPlan(away, nil)
		must.ErrorContains(t, err,
			`the stack away is of the region "us", these servers of "eu": send the request to that region`)
		must.ErrorContains(t, err, "400")
	})
}
