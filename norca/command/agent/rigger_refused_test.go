// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package agent

import (
	"strings"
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

// stackArchive is the archive of the stack in the directory s of files.
func stackArchive(t *testing.T, files fstest.MapFS) []byte {
	t.Helper()

	return stackArchiveOf(t, files, "s")
}

// rootStackArchive is the archive of the stack at the root of files, as the
// stack of a configuration package is: a federation run takes no other.
func rootStackArchive(t *testing.T, files fstest.MapFS) []byte {
	t.Helper()

	return stackArchiveOf(t, files, ".")
}

// stackArchiveOf is the archive of the stack in the directory dir of files.
func stackArchiveOf(t *testing.T, files fstest.MapFS, dir string) []byte {
	t.Helper()

	eng, err := rigger.New()
	must.NoError(t, err)

	st, diags := eng.LoadStack(t.Context(), files, dir)
	must.False(t, diags.HasErrors(), must.Sprint(diags))

	archive, err := st.Archive()
	must.NoError(t, err)

	return archive
}

// An apply on the servers of a stack whose plan they would refuse a change
// of is refused with 409 and the reason, before an operation starts or
// anything is written; the warnings of the servers on the releases reach
// the operation: those of its plan and of its apply (review of
// fix/rigger-review-2026-12-01, item B4).
func TestHTTP_RiggerStackRefusedAndWarnings(t *testing.T) {
	ci.Parallel(t)

	module := func(name string) *fstest.MapFile {
		return &fstest.MapFile{Data: []byte("module {\n  name    = \"" + name + "\"\n  version = \"1.0.0\"\n}\n")}
	}

	refused := stackArchive(t, fstest.MapFS{
		"s/stack.hcl":                {Data: []byte("rigger {\n  name      = \"refused\"\n  region    = \"global\"\n  namespace = \"default\"\n}\n\nmodule \"p\" {\n  source = \"./modules/p\"\n}\n")},
		"s/modules/p/metadata.hcl":   module("p"),
		"s/modules/p/broken.acl.hcl": {Data: []byte("policy \"broken\" {\n  name  = \"refused-broken\"\n  rules = \"namespace \\\"default\\\" { policy = \"\n}\n")},
	})

	// The release app goes into the namespace later, which the release ns
	// before it creates: its plan is not checked and warned of.
	warned := stackArchive(t, fstest.MapFS{
		"s/stack.hcl": {Data: []byte(`rigger {
  name      = "warned"
  region    = "global"
  namespace = "default"
}

module "ns" {
  source = "./modules/ns"
}

module "app" {
  source     = "./modules/app"
  namespace  = "later"
  depends_on = [module.ns]
}
`)},
		"s/modules/ns/metadata.hcl":        module("ns"),
		"s/modules/ns/later.namespace.hcl": {Data: []byte("namespace \"later\" {\n  description = \"made by the stack\"\n}\n")},
		"s/modules/app/metadata.hcl":       module("app"),
		"s/modules/app/app.var.hcl":        {Data: []byte("variable \"app\" {\n  path = \"warned/app\"\n\n  items {\n    by = \"rigger\"\n  }\n}\n")},
	})

	httpACLTest(t, nil, func(s *TestAgent) {
		testutil.WaitForLeader(t, s.RPC)

		client := s.Client()
		client.SetSecretID(s.RootToken.SecretID)

		req := &api.RiggerStackRequest{Files: refused}

		must.Wait(t, wait.InitialSuccess(wait.ErrorFunc(func() error {
			_, _, err := client.Rigger().StackPlan(req, nil)

			return err
		}), wait.Timeout(30*time.Second), wait.Gap(200*time.Millisecond)))

		_, _, err := client.Rigger().StackApply(req, nil)
		must.ErrorContains(t, err, "409")
		must.ErrorContains(t, err, "failed to parse rules")

		_, _, err = client.Releases().Info("p", nil)
		must.ErrorContains(t, err, "404")

		op, _, err := client.Rigger().StackApply(&api.RiggerStackRequest{Files: warned}, nil)
		must.NoError(t, err)

		var planned []string
		for _, r := range op.Status.Plan {
			if r.Release == "app" {
				planned = r.Warnings
			}
		}

		must.StrContains(t, strings.Join(planned, "\n"), "does not exist yet",
			must.Sprintf("the plan of the operation: %+v", op.Status.Plan))

		op = waitOperation(t, client, op.Name)
		must.Eq(t, "Succeeded", op.Status.Phase, must.Sprint(op.Status.Error))
	})
}
