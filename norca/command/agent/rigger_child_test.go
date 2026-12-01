// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package agent

import (
	"os"
	"testing"
	"testing/fstest"

	"github.com/shoenig/test/must"

	"github.com/bacanoo-io/norca/norca/api"
	"github.com/bacanoo-io/norca/norca/ci"
	"github.com/bacanoo-io/norca/norca/norca"
	"github.com/bacanoo-io/norca/norca/testutil"
	rigger "github.com/bacanoo-io/norca/rigger"
)

// TestMain runs the test binary as the process of the evaluations of a
// server of these tests: os.Executable is the test binary, which a server
// runs again as its hidden command for the evaluations of an operation.
func TestMain(m *testing.M) {
	if code, ok := norca.RiggerEvaluationChild(os.Args[1:]); ok {
		os.Exit(code)
	}

	os.Exit(m.Run())
}

// riggerChildModule is a module of one Variable at child/<name>, with the
// files of extra.
func riggerChildModule(name string, extra map[string]string) fstest.MapFS {
	fsys := fstest.MapFS{
		"metadata.hcl": {Data: []byte("module {\n  name    = \"m\"\n  version = \"1.0.0\"\n}\n")},
		"x.var.hcl":    {Data: []byte("variable \"x\" {\n  path = \"child/" + name + "\"\n\n  items {\n    by = \"rigger\"\n  }\n}\n")},
	}
	for p, data := range extra {
		fsys[p] = &fstest.MapFile{Data: []byte(data)}
	}

	return fsys
}

// riggerChildStack is a stack of the module riggerChildModule, as files.
func riggerChildStack(t *testing.T, name string, extra map[string]string) []byte {
	t.Helper()

	fsys := fstest.MapFS{
		"s/stack.hcl": {Data: []byte("rigger {\n  name      = \"" + name + "\"\n  region    = \"global\"\n  namespace = \"default\"\n}\n\nmodule \"vars\" {\n  source = \"./modules/m\"\n}\n")},
	}
	for p, f := range riggerChildModule(name, extra) {
		fsys["s/modules/m/"+p] = f
	}

	eng, err := rigger.New()
	must.NoError(t, err)

	st, diags := eng.LoadStack(t.Context(), fsys, "s")
	must.False(t, diags.HasErrors(), must.Sprint(diags))

	files, err := st.Archive()
	must.NoError(t, err)

	return files
}

// riggerChildInstallFiles is the module riggerChildModule as files.
func riggerChildInstallFiles(t *testing.T, name string) []byte {
	t.Helper()

	eng, err := rigger.New()
	must.NoError(t, err)

	m, diags := eng.LoadModule(t.Context(), riggerChildModule(name, nil))
	must.False(t, diags.HasErrors(), must.Sprint(diags))

	files, err := m.Archive()
	must.NoError(t, err)

	return files
}

// A server evaluates the plan of a stack and of an install in a process of
// its own: the plans are those of the evaluation, and the time limit of the
// configuration, which bounds only that process, holds for them.
func TestHTTP_RiggerChild_Plans(t *testing.T) {
	ci.Parallel(t)

	httpACLTest(t, nil, func(s *TestAgent) {
		testutil.WaitForLeader(t, s.RPC)

		client := s.Client()
		client.SetSecretID(s.RootToken.SecretID)

		plan, _, err := client.Rigger().StackPlan(&api.RiggerStackRequest{Files: riggerChildStack(t, "shop", nil)}, nil)
		must.NoError(t, err)
		must.Len(t, 1, plan.Plan.Releases)
		must.Eq(t, "install", plan.Plan.Releases[0].Action)

		installed, _, err := client.Rigger().Install(&api.RiggerInstallRequest{Release: "alone", Files: riggerChildInstallFiles(t, "alone")}, true, nil)
		must.NoError(t, err)
		must.Eq(t, "install", installed.Action)
	})

	httpACLTest(t, func(c *Config) {
		c.Server.Rigger = &RiggerConfig{EvaluationMaxTime: "1ns"}
	}, func(s *TestAgent) {
		testutil.WaitForLeader(t, s.RPC)

		client := s.Client()
		client.SetSecretID(s.RootToken.SecretID)

		const killed = "the evaluation process ended: it was killed after the time limit of 1ns (rigger.evaluation_max_time of the server configuration)"

		_, _, err := client.Rigger().StackPlan(&api.RiggerStackRequest{Files: riggerChildStack(t, "shop", nil)}, nil)
		must.ErrorContains(t, err, killed)

		_, _, err = client.Rigger().StackApply(&api.RiggerStackRequest{Files: riggerChildStack(t, "shop", nil)}, nil)
		must.ErrorContains(t, err, killed)

		_, _, err = client.Rigger().Install(&api.RiggerInstallRequest{Release: "alone", Files: riggerChildInstallFiles(t, "alone")}, true, nil)
		must.ErrorContains(t, err, killed)
	})
}
