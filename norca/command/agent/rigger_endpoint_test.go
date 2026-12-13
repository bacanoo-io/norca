// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package agent

import (
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"testing"
	"testing/fstest"
	"time"

	git "github.com/go-git/go-git/v5"
	"github.com/go-git/go-git/v5/plumbing/object"
	"github.com/shoenig/test/must"
	"github.com/shoenig/test/wait"

	"github.com/bacanoo-io/norca/norca/api"
	"github.com/bacanoo-io/norca/norca/ci"
	"github.com/bacanoo-io/norca/norca/testutil"
)

// webMetadata is the metadata.hcl of the module web of the registry, and
// webItem what a search finds of it.
const webMetadata = `module {
  name        = "web"
  version     = "1.0.0"
  description = "A web shop"
  category    = "application"
  keywords    = ["shop"]
  license     = "MPL-2.0"
}
`

var webItem = api.RiggerRegistryItem{
	RiggerRegistryRef: api.RiggerRegistryRef{Kind: "module", Name: "web"}, Versions: []string{"1.0.0"},
	Description: "A web shop", Category: "application", Keywords: []string{"shop"}, License: "MPL-2.0",
}

// A registry of Rigger over the HTTP API, with the api client: written as an
// object, synced, searched, its selection written with a check-and-set; the
// UI's view (the status) changes with the next sync.
func TestHTTP_RiggerRegistry(t *testing.T) {
	ci.Parallel(t)

	dir := t.TempDir()
	r, err := git.PlainInit(dir, false)
	must.NoError(t, err)

	wt, err := r.Worktree()
	must.NoError(t, err)

	must.NoError(t, os.MkdirAll(filepath.Join(dir, "modules", "web"), 0o750))
	must.NoError(t, os.WriteFile(filepath.Join(dir, "modules", "web", "metadata.hcl"), []byte(webMetadata), 0o600))
	_, err = wt.Add("modules")
	must.NoError(t, err)

	h, err := wt.Commit("web", &git.CommitOptions{Author: &object.Signature{Name: "t", Email: "t@example.com", When: time.Unix(1700000000, 0)}})
	must.NoError(t, err)

	_, err = r.CreateTag("web/v1.0.0", h, nil)
	must.NoError(t, err)

	httpACLTest(t, nil, func(s *TestAgent) {
		testutil.WaitForLeader(t, s.RPC)

		client := s.Client()
		client.SetSecretID(s.RootToken.SecretID)

		obj := &api.CustomObject{
			Group: api.RiggerObjectGroup, Kind: api.RiggerRegistryKind, Name: "acme",
			Spec: map[string]any{"type": "git", "source": dir, "display": "selected"},
		}

		must.Wait(t, wait.InitialSuccess(wait.ErrorFunc(func() error {
			_, _, err := client.Objects().Apply(obj, nil, nil)

			return err
		}), wait.Timeout(30*time.Second), wait.Gap(100*time.Millisecond)), must.Sprint("the kind of registries is registered"))

		_, _, err := client.Rigger().SearchRegistry("acme", nil, nil)
		must.ErrorContains(t, err, "has not been synced")

		reg, _, err := client.Rigger().SyncRegistry("acme", nil)
		must.NoError(t, err)
		must.Eq(t, "Ready", reg.Status.Phase)
		must.Eq(t, 1, reg.Status.Modules)
		must.Eq(t, h.String(), reg.Status.Commit)

		found, _, err := client.Rigger().SearchRegistry("acme", &api.RiggerRegistryQuery{Kind: "module", Text: "web"}, nil)
		must.NoError(t, err)
		must.Eq(t, 1, found.Total)
		must.Eq(t, []api.RiggerRegistryItem{webItem}, found.Items)

		// The filters of a catalog: a category, a keyword, a word of the
		// description; a category of no list is an error.
		for _, tt := range []struct {
			query *api.RiggerRegistryQuery
			total int
		}{
			{query: &api.RiggerRegistryQuery{Category: "application"}, total: 1},
			{query: &api.RiggerRegistryQuery{Category: "database"}, total: 0},
			{query: &api.RiggerRegistryQuery{Keyword: "shop"}, total: 1},
			{query: &api.RiggerRegistryQuery{Keyword: "queue"}, total: 0},
			{query: &api.RiggerRegistryQuery{Text: "SHOP"}, total: 1},
		} {
			found, _, err := client.Rigger().SearchRegistry("acme", tt.query, nil)
			must.NoError(t, err)
			must.Eq(t, tt.total, found.Total, must.Sprintf("%+v", tt.query))
		}

		_, _, err = client.Rigger().SearchRegistry("acme", &api.RiggerRegistryQuery{Category: "databases"}, nil)
		must.ErrorContains(t, err, "databases")

		// Select the module: the status shows it after the next sync.
		reg, _, err = client.Rigger().Registry("acme", nil)
		must.NoError(t, err)

		web := api.RiggerRegistryRef{Kind: "module", Name: "web"}
		_, err = client.Rigger().SetSelected(reg, []api.RiggerRegistryRef{web}, nil)
		must.NoError(t, err)

		// A selection written from an old read is a conflict.
		_, err = client.Rigger().SetSelected(reg, nil, nil)
		must.ErrorIs(t, err, api.ErrObjectConflict)

		reg, _, err = client.Rigger().Registry("acme", nil)
		must.NoError(t, err)
		must.Eq(t, []api.RiggerRegistryRef{web}, reg.Spec.Selected)
		must.SliceEmpty(t, reg.Status.Shown)

		reg, _, err = client.Rigger().SyncRegistry("acme", nil)
		must.NoError(t, err)
		must.Eq(t, []api.RiggerRegistryItem{webItem}, reg.Status.Shown)

		regs, _, err := client.Rigger().Registries(nil)
		must.NoError(t, err)

		names := map[string]bool{}
		for _, reg := range regs {
			names[reg.Name] = true
		}

		must.MapContainsKeys(t, names, []string{"acme", api.RiggerGlobalRegistry})
	})
}

// GET /v1/rigger/info answers how the servers evaluate the modules and
// stacks of the operations of Rigger, within the limits of their rigger
// block; a token that may not plan a stack in the namespace reads nothing.
func TestHTTP_RiggerInfo(t *testing.T) {
	ci.Parallel(t)

	httpACLTest(t, func(c *Config) {
		c.Server.Rigger = &RiggerConfig{EvaluationMaxMemory: "256MiB", EvaluationMaxTime: "90s", EvaluationMaxSteps: 5000}
	}, func(s *TestAgent) {
		testutil.WaitForLeader(t, s.RPC)

		client := s.Client()

		_, _, err := client.Rigger().Info(nil)
		must.ErrorContains(t, err, "403")

		client.SetSecretID(s.RootToken.SecretID)

		info, meta, err := client.Rigger().Info(nil)
		must.NoError(t, err)
		must.Positive(t, meta.LastIndex)
		must.Eq(t, "process", info.Evaluation.Mode)
		must.Eq(t, int64(256<<20), info.Evaluation.MaxMemory)
		must.Eq(t, runtime.GOOS == "linux", info.Evaluation.MemoryEnforced)
		must.Eq(t, 90*time.Second, info.Evaluation.MaxTime)
		must.Eq(t, 30*time.Second, info.Evaluation.EngineMaxTime)
		must.Eq(t, 5000, info.Evaluation.MaxSteps)
		must.Eq(t, int64(1<<30), info.Fetch.TreeMaxBytes)
		must.NotEq(t, "", info.Version)
	})
}

// federationRunStack is the archive of a region-less stack named name in the
// namespace norca-system: the release ns of a module that makes a namespace,
// and with job the release web of a job.
func federationRunStack(t *testing.T, name string, job bool) []byte {
	t.Helper()

	stack := fmt.Sprintf("rigger {\n  name      = %q\n  namespace = \"norca-system\"\n}\n\nmodule \"ns\" {\n  source = \"./modules/ns\"\n}\n", name)
	if job {
		stack += "\nmodule \"web\" {\n  source = \"./modules/web\"\n}\n"
	}

	return stackArchive(t, fstest.MapFS{
		"s/stack.hcl":                       {Data: []byte(stack)},
		"s/modules/ns/metadata.hcl":         {Data: []byte("module {\n  name    = \"ns\"\n  version = \"1.0.0\"\n}\n")},
		"s/modules/ns/fedrun.namespace.hcl": {Data: []byte("namespace \"fedrun\" {\n  description = \"made by the federation\"\n}\n")},
		"s/modules/web/metadata.hcl":        {Data: []byte("module {\n  name    = \"web\"\n  version = \"1.0.0\"\n}\n")},
		"s/modules/web/web.norca.hcl": {Data: []byte(`job "web" {
  datacenters = ["dc1"]

  group "web" {
    task "web" {
      driver = "mock_driver"
    }
  }
}
`)},
	})
}

// A federation run over the HTTP API: the fields of the request reach the
// servers, which plan the stack federation of norca-system in the region of
// the agent, and refuse another stack, a package object name that is none
// and a stack that renders a job, at the plan and at the apply. Without
// Federation another stack plans as before.
func TestHTTP_RiggerStackFederationRun(t *testing.T) {
	ci.Parallel(t)

	federation := federationRunStack(t, "federation", false)
	other := federationRunStack(t, "other", false)
	withJob := federationRunStack(t, "federation", true)

	httpACLTest(t, withFederation, func(s *TestAgent) {
		testutil.WaitForLeader(t, s.RPC)

		client := s.Client()
		client.SetSecretID(s.RootToken.SecretID)

		_, err := client.Namespaces().Register(&api.Namespace{Name: "norca-system"}, nil)
		must.NoError(t, err)

		w := &api.WriteOptions{Namespace: "norca-system"}

		// The servers plan once the kinds of their operators are registered.
		var plan *api.RiggerStackPlanResponse

		must.Wait(t, wait.InitialSuccess(wait.ErrorFunc(func() error {
			plan, _, err = client.Rigger().StackPlan(&api.RiggerStackRequest{Files: federation, Federation: true}, w)

			return err
		}), wait.Timeout(30*time.Second), wait.Gap(200*time.Millisecond)))
		must.Eq(t, s.Config.Region, plan.Plan.Region)

		_, _, err = client.Rigger().StackPlan(&api.RiggerStackRequest{Files: other}, w)
		must.NoError(t, err)

		refused := []struct {
			name string
			req  api.RiggerStackRequest
			want string
		}{
			{name: "another stack", req: api.RiggerStackRequest{Files: other, Federation: true}, want: `stack "federation"`},
			{name: "no package object", req: api.RiggerStackRequest{Files: federation, Federation: true, FederationObject: "x"}, want: `"x"`},
			{name: "a job", req: api.RiggerStackRequest{Files: withJob, Federation: true}, want: "Kind not allowed in a configuration package"},
		}

		for _, tt := range refused {
			_, _, err := client.Rigger().StackPlan(&tt.req, w)
			must.ErrorContains(t, err, "400", must.Sprint("plan: ", tt.name))
			must.ErrorContains(t, err, tt.want, must.Sprint("plan: ", tt.name))

			_, _, err = client.Rigger().StackApply(&tt.req, w)
			must.ErrorContains(t, err, "400", must.Sprint("apply: ", tt.name))
			must.ErrorContains(t, err, tt.want, must.Sprint("apply: ", tt.name))
		}
	})
}

// The plan of a federation run shows a namespace made by hand that the
// stack writes as taken over from no release; its apply is refused without
// adopt and takes the namespace with it. Without Federation the plan shows
// no take-over.
func TestHTTP_RiggerStackFederationTakesOver(t *testing.T) {
	ci.Parallel(t)

	federation := federationRunStack(t, "federation", false)
	other := federationRunStack(t, "other", false)

	httpACLTest(t, withFederation, func(s *TestAgent) {
		testutil.WaitForLeader(t, s.RPC)

		client := s.Client()
		client.SetSecretID(s.RootToken.SecretID)

		for _, name := range []string{"norca-system", "fedrun"} {
			_, err := client.Namespaces().Register(&api.Namespace{Name: name, Description: "by hand"}, nil)
			must.NoError(t, err)
		}

		w := &api.WriteOptions{Namespace: "norca-system"}
		req := &api.RiggerStackRequest{Files: federation, Federation: true}

		// The servers plan once the kinds of their operators are registered.
		var (
			plan *api.RiggerStackPlanResponse
			err  error
		)

		must.Wait(t, wait.InitialSuccess(wait.ErrorFunc(func() error {
			plan, _, err = client.Rigger().StackPlan(req, w)

			return err
		}), wait.Timeout(30*time.Second), wait.Gap(200*time.Millisecond)))
		must.Len(t, 1, plan.Plan.Releases)
		must.Eq(t, "resources no release owns: namespace/fedrun", plan.Plan.Releases[0].TakesOver)

		plain, _, err := client.Rigger().StackPlan(&api.RiggerStackRequest{Files: other}, w)
		must.NoError(t, err)
		must.Len(t, 1, plain.Plan.Releases)
		must.Eq(t, "", plain.Plan.Releases[0].TakesOver)

		_, _, err = client.Rigger().StackApply(req, w)
		must.ErrorContains(t, err, "409")
		must.ErrorContains(t, err, "namespace/fedrun")

		ns, _, err := client.Namespaces().Info("fedrun", nil)
		must.NoError(t, err)
		must.Eq(t, "by hand", ns.Description)

		adopt := *req
		adopt.Adopt = true
		_, _, err = client.Rigger().StackApply(&adopt, w)
		must.NoError(t, err)

		must.Wait(t, wait.InitialSuccess(wait.ErrorFunc(func() error {
			ns, _, err := client.Namespaces().Info("fedrun", nil)
			if err != nil {
				return err
			}
			if ns.Description != "made by the federation" {
				return fmt.Errorf("description %q", ns.Description)
			}

			return nil
		}), wait.Timeout(30*time.Second), wait.Gap(200*time.Millisecond)))
	})
}

// federationNamespacesStack is the archive of the stack federation of
// norca-system whose release ns makes the namespaces names.
func federationNamespacesStack(t *testing.T, names ...string) []byte {
	t.Helper()

	files := fstest.MapFS{
		"s/stack.hcl":               {Data: []byte("rigger {\n  name      = \"federation\"\n  namespace = \"norca-system\"\n}\n\nmodule \"ns\" {\n  source = \"./modules/ns\"\n}\n")},
		"s/modules/ns/metadata.hcl": {Data: []byte("module {\n  name    = \"ns\"\n  version = \"1.0.0\"\n}\n")},
	}
	for _, name := range names {
		files["s/modules/ns/"+name+".namespace.hcl"] = &fstest.MapFile{
			Data: fmt.Appendf(nil, "namespace %q {\n  description = \"made by the federation\"\n}\n", name),
		}
	}

	return stackArchive(t, files)
}

// A federation run whose package no longer has a namespace holds its
// deletion: the release keeps the namespace, held, in a new revision. The
// same package applied again only holds, and makes no new revision, also
// after the held namespace was changed by hand.
func TestHTTP_RiggerStackFederationHeldRerun(t *testing.T) {
	ci.Parallel(t)

	both := federationNamespacesStack(t, "fedrun", "fedgone")
	one := federationNamespacesStack(t, "fedrun")

	httpACLTest(t, withFederation, func(s *TestAgent) {
		testutil.WaitForLeader(t, s.RPC)

		client := s.Client()
		client.SetSecretID(s.RootToken.SecretID)

		_, err := client.Namespaces().Register(&api.Namespace{Name: "norca-system"}, nil)
		must.NoError(t, err)

		w := &api.WriteOptions{Namespace: "norca-system"}
		q := &api.QueryOptions{Namespace: "norca-system"}

		// The servers plan once the kinds of their operators are registered.
		must.Wait(t, wait.InitialSuccess(wait.ErrorFunc(func() error {
			_, _, err := client.Rigger().StackPlan(&api.RiggerStackRequest{Files: both, Federation: true}, w)

			return err
		}), wait.Timeout(30*time.Second), wait.Gap(200*time.Millisecond)))

		apply := func(files []byte) {
			t.Helper()

			op, _, err := client.Rigger().StackApply(&api.RiggerStackRequest{Files: files, Federation: true, Prune: true}, w)
			must.NoError(t, err)

			// The operation is of norca-system: waitOperation reads default.
			name := op.Name
			must.Wait(t, wait.InitialSuccess(wait.ErrorFunc(func() error {
				got, _, err := client.Rigger().Operation(name, q)
				if err != nil {
					return err
				}
				if got.Status.Phase == "Running" {
					return fmt.Errorf("%s is running", name)
				}
				op = got

				return nil
			}), wait.Timeout(60*time.Second), wait.Gap(100*time.Millisecond)))
			must.Eq(t, "Succeeded", op.Status.Phase, must.Sprint(op.Status.Error))
		}
		revisions := func() (uint64, int) {
			t.Helper()

			rel, _, err := client.Releases().Info("ns", q)
			must.NoError(t, err)

			history, _, err := client.Releases().History("ns", q)
			must.NoError(t, err)

			return rel.Spec.Revision, len(history)
		}

		apply(both)

		current, count := revisions()
		must.Eq(t, 1, current)
		must.Eq(t, 1, count)

		// The deletion of fedgone is held: a new revision keeps it.
		apply(one)

		current, count = revisions()
		must.Eq(t, 2, current)
		must.Eq(t, 2, count)

		_, _, err = client.Namespaces().Info("fedgone", nil)
		must.NoError(t, err)

		plan, _, err := client.Rigger().StackPlan(&api.RiggerStackRequest{Files: one, Federation: true, Prune: true}, w)
		must.NoError(t, err)
		must.Len(t, 1, plan.Plan.Releases)
		must.True(t, plan.Plan.Releases[0].Holding, must.Sprintf("the plan %+v", plan.Plan.Releases[0]))
		must.Eq(t, []string{"namespace/fedgone: namespace"}, plan.Plan.Releases[0].Held)

		// The same package again only holds.
		apply(one)

		current, count = revisions()
		must.Eq(t, 2, current)
		must.Eq(t, 2, count)

		_, _, err = client.Namespaces().Info("fedgone", nil)
		must.NoError(t, err)

		// The held namespace changed by hand is no drift of the release:
		// the plan still only holds, and the run makes no new revision.
		_, err = client.Namespaces().Register(&api.Namespace{Name: "fedgone", Description: "changed by hand"}, nil)
		must.NoError(t, err)

		plan, _, err = client.Rigger().StackPlan(&api.RiggerStackRequest{Files: one, Federation: true, Prune: true}, w)
		must.NoError(t, err)
		must.Len(t, 1, plan.Plan.Releases)
		must.True(t, plan.Plan.Releases[0].Holding, must.Sprintf("the plan %+v", plan.Plan.Releases[0]))

		apply(one)

		current, count = revisions()
		must.Eq(t, 2, current)
		must.Eq(t, 2, count)
	})
}
