// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package agent

import (
	"encoding/json"
	"fmt"
	"strings"
	"testing"
	"testing/fstest"
	"time"

	"github.com/shoenig/test/must"
	"github.com/shoenig/test/wait"

	"github.com/bacanoo-io/norca/norca/api"
	"github.com/bacanoo-io/norca/norca/ci"
	"github.com/bacanoo-io/norca/norca/helper/pointer"
	"github.com/bacanoo-io/norca/norca/norca/mock"
	"github.com/bacanoo-io/norca/norca/testutil"
	rigger "github.com/bacanoo-io/norca/rigger"
	"github.com/bacanoo-io/norca/rigger/host"
)

// stackOpFiles is a local stack of two releases of Variables: db, whose
// password the apply generates, and app, which reads the output of db.
var stackOpFiles = fstest.MapFS{
	"s/stack.hcl": {Data: []byte(`rigger {
  name      = "shop"
  region    = "global"
  namespace = "default"
}

module "app" {
  source = "./modules/app"
  values = { db = module.db.service }
}

module "db" {
  source = "./modules/db"
  values = { size = var.size, password = "!generate:db" }
}
`)},
	"s/variables.hcl":             {Data: []byte("variable \"size\" {\n  default = 1\n}\n")},
	"s/modules/db/metadata.hcl":   {Data: []byte("module {\n  name    = \"db\"\n  version = \"1.0.0\"\n}\n")},
	"s/modules/db/variables.hcl":  {Data: []byte("variable \"size\" {}\n\nvariable \"password\" {\n  sensitive = true\n}\n")},
	"s/modules/db/db.var.hcl":     {Data: []byte("variable \"db\" {\n  path = \"shop/db\"\n\n  items {\n    size     = var.size\n    password = var.password\n  }\n}\n")},
	"s/modules/db/outputs.hcl":    {Data: []byte("output \"service\" {\n  value = \"${rigger.release}-svc\"\n}\n")},
	"s/modules/app/metadata.hcl":  {Data: []byte("module {\n  name    = \"app\"\n  version = \"1.0.0\"\n}\n")},
	"s/modules/app/variables.hcl": {Data: []byte("variable \"db\" {}\n")},
	"s/modules/app/app.var.hcl":   {Data: []byte("variable \"app\" {\n  path = \"shop/app\"\n\n  items {\n    db = var.db\n  }\n}\n")},
}

// waitOperation waits until an operation has ended and returns it.
func waitOperation(t *testing.T, client *api.Client, name string) *api.RiggerOperation {
	t.Helper()

	var op *api.RiggerOperation

	must.Wait(t, wait.InitialSuccess(wait.ErrorFunc(func() error {
		got, _, err := client.Rigger().Operation(name, nil)
		if err != nil {
			return err
		}

		if got.Status.Phase == "Running" {
			return fmt.Errorf("%s is running", name)
		}

		op = got

		return nil
	}), wait.Timeout(60*time.Second), wait.Gap(100*time.Millisecond)))

	return op
}

// A local stack sent as files, on the server (design/rig-integration.md
// 4.6b): planned; applied as an operation that ends Succeeded with its
// outcomes and its full log on the bus; applied again (unchanged); its
// status; a cancel of an ended operation is refused; the operations beyond
// ten are deleted; destroyed as an operation; a token that may only read
// releases plans and reads the status but can't apply; a token without the
// right to read releases can't plan.
func TestHTTP_RiggerStackOperations(t *testing.T) {
	ci.Parallel(t)

	eng, err := rigger.New()
	must.NoError(t, err)

	st, diags := eng.LoadStack(t.Context(), stackOpFiles, "s")
	must.False(t, diags.HasErrors(), must.Sprint(diags))

	files, err := st.Archive()
	must.NoError(t, err)

	// The bus of the server, for the logs of the operations.
	withBus := func(c *Config) { c.Server.Bus = &BusConfig{Enabled: pointer.Of(true)} }

	httpACLTest(t, withBus, func(s *TestAgent) {
		testutil.WaitForLeader(t, s.RPC)

		client := s.Client()
		client.SetSecretID(s.RootToken.SecretID)

		req := &api.RiggerStackRequest{Files: files}

		var plan *api.RiggerStackPlanResponse

		// The kinds of Rigger are registered by the leader after its
		// election.
		must.Wait(t, wait.InitialSuccess(wait.ErrorFunc(func() error {
			var err error
			plan, _, err = client.Rigger().StackPlan(req, nil)

			return err
		}), wait.Timeout(30*time.Second), wait.Gap(100*time.Millisecond)))

		must.Eq(t, "shop", plan.Plan.Stack)
		must.Eq(t, "db:install app:install", stackActions(plan.Plan.Releases))

		// The values as HCL or as JSON, not both.
		both := *req
		both.Values, both.ValuesJSON = "replicas = 1\n", json.RawMessage(`{"replicas": 1}`)
		_, _, err := client.Rigger().StackPlan(&both, nil)
		must.ErrorContains(t, err, "one of")

		started, _, err := client.Rigger().StackApply(req, nil)
		must.NoError(t, err)
		must.Eq(t, "shop", started.Spec.Stack)
		must.Eq(t, "apply", started.Spec.Action)
		must.StrHasPrefix(t, "sha256:", started.Spec.FilesDigest)

		op := waitOperation(t, client, started.Name)
		must.Eq(t, "Succeeded", op.Status.Phase, must.Sprint(op.Status.Error))
		must.Eq(t, 2, len(op.Status.Outcomes))
		must.Eq(t, uint64(1), op.Status.Outcomes[0].Revision)
		must.True(t, op.Status.LogStored, must.Sprintf("%+v", op.Status))

		log, _, err := client.Rigger().OperationLog(started.Name, 0, 0, 0, nil)
		must.NoError(t, err)
		must.True(t, log.Finished)
		must.Positive(t, len(log.Lines))
		must.StrContains(t, fmt.Sprint(log.Lines), "stack.apply")
		must.StrContains(t, fmt.Sprint(log.Lines), "DEBUG", must.Sprint("the full log has every level"))

		// A page after the first record.
		rest, _, err := client.Rigger().OperationLog(started.Name, log.Lines[0].Seq, 2, 0, nil)
		must.NoError(t, err)
		must.Eq(t, 2, len(rest.Lines))
		must.Eq(t, log.Lines[1].Seq, rest.Lines[0].Seq)
		must.False(t, rest.Finished, must.Sprint("a full page may have more after it"))

		_, _, err = client.Rigger().CancelOperation(started.Name, nil)
		must.ErrorContains(t, err, "has ended")

		status, _, err := client.Rigger().StackStatus(req, nil)
		must.NoError(t, err)
		must.Eq(t, 2, len(status.Releases))

		// A token that may only read plans the stack and reads its status
		// (gitops-rigger-design.md 6.7), but can't apply it.
		reader := mock.CreatePolicyAndToken(t, s.Agent.Server().State(), 1600, "stack-plan", `
namespace "default" {
  capabilities = ["read-job", "list-jobs", "read-secret", "list-secrets"]
  object "rigger.norca.io/Release" { capabilities = ["read"] }
  variables {
    path "shop/*" { capabilities = ["read"] }
  }
}`)
		client.SetSecretID(reader.SecretID)

		bigger := *req
		bigger.Values = "size = 2\n"
		readPlan, _, err := client.Rigger().StackPlan(&bigger, nil)
		must.NoError(t, err)
		must.Eq(t, "db:upgrade app:unchanged", stackActions(readPlan.Plan.Releases))

		_, _, err = client.Rigger().StackStatus(req, nil)
		must.NoError(t, err)

		_, _, err = client.Rigger().StackApply(&bigger, nil)
		must.ErrorContains(t, err, "Permission denied")

		client.SetSecretID(s.RootToken.SecretID)

		// Eleven more applies, all unchanged: ten operations are kept.
		var last string

		for range 11 {
			again, _, err := client.Rigger().StackApply(req, nil)
			must.NoError(t, err)

			op = waitOperation(t, client, again.Name)
			must.Eq(t, "Succeeded", op.Status.Phase, must.Sprint(op.Status.Error))
			must.Eq(t, "unchanged", op.Status.Plan[0].Action)

			last = again.Name
		}

		must.Wait(t, wait.InitialSuccess(wait.ErrorFunc(func() error {
			objs, _, err := client.Objects().List(api.RiggerObjectGroup, api.RiggerOperationKind, nil, nil)
			if err != nil {
				return err
			}

			if len(objs) != 10 {
				return fmt.Errorf("%d operations", len(objs))
			}

			return nil
		}), wait.Timeout(30*time.Second), wait.Gap(200*time.Millisecond)), must.Sprint("ten operations of the stack are kept"))

		_, _, err = client.Rigger().Operation(started.Name, nil)
		must.ErrorContains(t, err, "404", must.Sprint("the oldest operation is deleted"))

		_, _, err = client.Rigger().Operation(last, nil)
		must.NoError(t, err)

		destroy, _, err := client.Rigger().StackDestroy(req, nil)
		must.NoError(t, err)

		op = waitOperation(t, client, destroy.Name)
		must.Eq(t, "Succeeded", op.Status.Phase, must.Sprint(op.Status.Error))
		must.Eq(t, "app:remove db:remove", operationActions(op.Status.Outcomes))

		// A token that can't read releases can't plan.
		weak := mock.CreatePolicyAndToken(t, s.Agent.Server().State(), 1700, "no-releases",
			`namespace "default" { policy = "read" }`)
		client.SetSecretID(weak.SecretID)

		_, _, err = client.Rigger().StackPlan(req, nil)
		must.ErrorContains(t, err, "Permission denied")
	})
}

func stackActions(rps []api.RiggerReleasePlan) string {
	parts := make([]string, 0, len(rps))
	for _, rp := range rps {
		parts = append(parts, rp.Release.Name+":"+rp.Action)
	}

	return strings.Join(parts, " ")
}

func operationActions(rs []api.RiggerOperationRelease) string {
	parts := make([]string, 0, len(rs))
	for _, r := range rs {
		parts = append(parts, r.Release+":"+r.Action)
	}

	return strings.Join(parts, " ")
}

// stackServiceRefFiles is a local stack whose module gives in an output a
// service_ref() of a service none of its jobs registers.
var stackServiceRefFiles = fstest.MapFS{
	"s/stack.hcl": {Data: []byte(`rigger {
  name      = "svc"
  region    = "global"
  namespace = "default"
}

module "web" {
  source = "./modules/web"
}
`)},
	"s/modules/web/metadata.hcl": {Data: []byte("module {\n  name    = \"web\"\n  version = \"1.0.0\"\n}\n")},
	"s/modules/web/web.var.hcl":  {Data: []byte("variable \"web\" {\n  path = \"svc/web\"\n\n  items {\n    a = \"b\"\n  }\n}\n")},
	"s/modules/web/outputs.hcl":  {Data: []byte("output \"endpoint\" {\n  value = service_ref(\"web\")\n}\n")},
}

// The plan checks of the services run in the engines of the server too, as
// in the rigger program: a plan on the server refuses a service_ref() that
// names no native service of the module's jobs.
func TestHTTP_RiggerStackPlanServiceChecks(t *testing.T) {
	ci.Parallel(t)

	eng, err := rigger.New()
	must.NoError(t, err)

	st, diags := eng.LoadStack(t.Context(), stackServiceRefFiles, "s")
	must.False(t, diags.HasErrors(), must.Sprint(diags))

	files, err := st.Archive()
	must.NoError(t, err)

	httpACLTest(t, nil, func(s *TestAgent) {
		testutil.WaitForLeader(t, s.RPC)

		client := s.Client()
		client.SetSecretID(s.RootToken.SecretID)

		req := &api.RiggerStackRequest{Files: files}

		// The kinds of Rigger are registered by the leader after its
		// election; until then the plan fails for another reason.
		var planErr error

		must.Wait(t, wait.InitialSuccess(wait.ErrorFunc(func() error {
			_, _, planErr = client.Rigger().StackPlan(req, nil)
			if planErr != nil && strings.Contains(planErr.Error(), "No such service") {
				return nil
			}

			return fmt.Errorf("plan error %v, want the service check", planErr)
		}), wait.Timeout(30*time.Second), wait.Gap(100*time.Millisecond)))

		must.ErrorContains(t, planErr, `service_ref("web") names no native service of this module's jobs in namespace "default"`)
	})
}

// The plan of a release that only holds carries holding to a client of the
// API, which reads it to tell that plan from a real change of the release;
// an upgrade that does not hold omits it.
func TestRiggerReleasePlan_Holding(t *testing.T) {
	ci.Parallel(t)

	for _, holding := range []bool{true, false} {
		data, err := json.Marshal(rigger.ReleasePlan{Action: rigger.ActionUpgrade, Holding: holding})
		must.NoError(t, err)
		must.Eq(t, holding, strings.Contains(string(data), `"holding":true`))
		must.Eq(t, holding, strings.Contains(string(data), "holding"))

		var got api.RiggerReleasePlan

		must.NoError(t, json.Unmarshal(data, &got))
		must.Eq(t, holding, got.Holding)
	}
}

// What a plan holds reaches a client of the API: the held resources of the
// current revision, its drift, and of a change its namespace, whether it is
// held and why, and whether no release owns it.
func TestRiggerReleasePlan_Held(t *testing.T) {
	ci.Parallel(t)

	data, err := json.Marshal(rigger.ReleasePlan{
		Release: host.ReleaseRef{Namespace: "norca-system", Name: "ns"},
		Action:  rigger.ActionUpgrade,
		Drift:   []host.DriftEntry{{Kind: "namespace", Name: "fedrun", Detail: "description differs"}},
		Changes: []host.Change{
			{Kind: "namespace", Name: "gone", Action: host.ActionDelete, Held: true, HeldReason: "namespace"},
			{Kind: "variable", Namespace: "fedrun", Name: "v", Action: host.ActionCreate, Unowned: true},
		},
		Held:    []string{"namespace/gone: namespace"},
		Holding: true,
	})
	must.NoError(t, err)

	var got api.RiggerReleasePlan

	must.NoError(t, json.Unmarshal(data, &got))
	must.Eq(t, api.RiggerReleasePlan{
		Release: api.RiggerReleaseRef{Namespace: "norca-system", Name: "ns"},
		Action:  string(rigger.ActionUpgrade),
		Drift:   []api.RiggerDriftEntry{{Kind: "namespace", Name: "fedrun", Detail: "description differs"}},
		Changes: []api.RiggerChange{
			{Kind: "namespace", Name: "gone", Action: string(host.ActionDelete), Held: true, HeldReason: "namespace"},
			{Kind: "variable", Namespace: "fedrun", Name: "v", Action: string(host.ActionCreate), Unowned: true},
		},
		Held:    []string{"namespace/gone: namespace"},
		Holding: true,
	}, got)
}
