// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package agent

import (
	"context"
	"fmt"
	"strings"
	"sync"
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

// A release of the pack manager is taken over by a stack when asked to:
// planned without being asked, refused by an apply without Adopt, applied
// with it.
func TestHTTP_RiggerAdopt_Pack(t *testing.T) {
	ci.Parallel(t)

	eng, err := rigger.New()
	must.NoError(t, err)

	st, diags := eng.LoadStack(t.Context(), fstest.MapFS{
		"s/stack.hcl":              {Data: []byte("rigger {\n  name      = \"shop\"\n  region    = \"global\"\n  namespace = \"default\"\n}\n\nmodule \"taken\" {\n  source = \"./modules/m\"\n}\n")},
		"s/modules/m/metadata.hcl": {Data: []byte("module {\n  name    = \"m\"\n  version = \"1.0.0\"\n}\n")},
		"s/modules/m/x.var.hcl":    {Data: []byte("variable \"x\" {\n  path = \"adopt/taken\"\n\n  items {\n    by = \"rigger\"\n  }\n}\n")},
	}, "s")
	must.False(t, diags.HasErrors(), must.Sprint(diags))

	files, err := packageArchive(st)
	must.NoError(t, err)

	httpACLTest(t, nil, func(s *TestAgent) {
		testutil.WaitForLeader(t, s.RPC)

		client := s.Client()
		client.SetSecretID(s.RootToken.SecretID)

		byPack := &api.ReleaseApplyRequest{
			Pack: &api.ReleasePack{Name: "taken", Version: "1.0.0"},
			Resources: []*api.ReleaseResource{{
				Type:     "variable",
				Variable: &api.Variable{Namespace: "default", Path: "adopt/taken", Items: api.VariableItems{"by": "pack"}},
			}},
		}

		must.Wait(t, wait.InitialSuccess(wait.ErrorFunc(func() error {
			_, _, err := client.Releases().Apply("taken", byPack, nil)

			return err
		}), wait.Timeout(30*time.Second), wait.Gap(200*time.Millisecond)))

		req := &api.RiggerStackRequest{Files: files}

		_, _, err := client.Rigger().StackPlan(req, nil)
		must.NoError(t, err, must.Sprint("the plan of a take-over"))

		_, _, err = client.Rigger().StackApply(req, nil)
		must.ErrorContains(t, err, "adopt")
		must.ErrorContains(t, err, "409")

		req.Adopt = true

		op, _, err := client.Rigger().StackApply(req, nil)
		must.NoError(t, err, must.Sprint("the apply with adopt"))

		op = waitOperation(t, client, op.Name)
		must.Eq(t, "Succeeded", op.Status.Phase, must.Sprint(op.Status.Error))

		rel, _, err := client.Releases().Info("taken", nil)
		must.NoError(t, err)
		must.Eq(t, "rigger", rel.Spec.Pack.Manager)

		// One module installed by the servers takes over the same way.
		mod, diags := eng.LoadModule(t.Context(), fstest.MapFS{
			"metadata.hcl": {Data: []byte("module {\n  name    = \"m\"\n  version = \"1.0.0\"\n}\n")},
			"x.var.hcl":    {Data: []byte("variable \"x\" {\n  path = \"adopt/alone\"\n\n  items {\n    by = \"rigger\"\n  }\n}\n")},
		})
		must.False(t, diags.HasErrors(), must.Sprint(diags))

		moduleFiles, err := mod.Archive()
		must.NoError(t, err)

		byPack.Pack.Name = "alone"
		byPack.Resources[0].Variable.Path = "adopt/alone"

		_, _, err = client.Releases().Apply("alone", byPack, nil)
		must.NoError(t, err)

		install := &api.RiggerInstallRequest{Release: "alone", Files: moduleFiles}

		planned, _, err := client.Rigger().Install(install, true, nil)
		must.NoError(t, err, must.Sprint("the plan of an install that takes over"))
		must.StrContains(t, strings.Join(planned.Warnings, "; "), "pack")

		_, _, err = client.Rigger().Install(install, false, nil)
		must.ErrorContains(t, err, "adopt")
		must.ErrorContains(t, err, "409")

		install.Adopt = true

		_, _, err = client.Rigger().Install(install, false, nil)
		must.NoError(t, err, must.Sprint("the install with adopt"))
	})
}

// An ACL policy written by hand before a stack declares it exists and no
// release owns it: the plan shows it as no release's, an apply without Adopt
// answers 409 with the reason, and one with Adopt makes it the release's,
// which the bus tells of with the policy in the status of the release.
func TestRiggerStack_ApplyUnownedNeedsAdopt(t *testing.T) {
	ci.Parallel(t)

	eng, err := rigger.New()
	must.NoError(t, err)

	st, diags := eng.LoadStack(t.Context(), fstest.MapFS{
		"s/stack.hcl":      {Data: []byte("rigger {\n  name      = \"shop\"\n  region    = \"global\"\n  namespace = \"default\"\n}\n")},
		"s/reader.acl.hcl": {Data: []byte("policy \"reader\" {\n  name  = \"reader\"\n  rules = \"namespace \\\"default\\\" { policy = \\\"read\\\" }\"\n}\n")},
	}, "s")
	must.False(t, diags.HasErrors(), must.Sprint(diags))

	files, err := packageArchive(st)
	must.NoError(t, err)

	httpACLTest(t, nil, func(s *TestAgent) {
		testutil.WaitForLeader(t, s.RPC)

		client := s.Client()
		client.SetSecretID(s.RootToken.SecretID)

		_, err := client.ACLPolicies().Upsert(&api.ACLPolicy{Name: "reader", Rules: `namespace "default" { policy = "read" }`}, nil)
		must.NoError(t, err)

		req := &api.RiggerStackRequest{Files: files}

		var plan *api.RiggerStackPlanResponse

		// The kinds of Rigger are registered by the leader after its
		// election.
		must.Wait(t, wait.InitialSuccess(wait.ErrorFunc(func() error {
			var err error
			plan, _, err = client.Rigger().StackPlan(req, nil)

			return err
		}), wait.Timeout(30*time.Second), wait.Gap(100*time.Millisecond)))

		must.Len(t, 1, plan.Plan.Releases)
		must.SliceContainsFunc(t, plan.Plan.Releases[0].Changes, "reader", func(c api.RiggerChange, name string) bool {
			return c.Name == name && c.Owner == api.RiggerUnowned
		})

		_, _, err = client.Rigger().StackApply(req, nil)
		must.ErrorContains(t, err, "409")
		must.ErrorContains(t, err, "which exists and no release owns")
		must.ErrorContains(t, err, "adopt")

		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()

		releaseKind := api.ReleaseObjectGroup + "/" + api.ReleaseKind

		stream, err := client.EventStream().Stream(ctx, map[api.Topic][]string{api.TopicCustomObject: {releaseKind}}, 0, nil)
		must.NoError(t, err)

		var (
			mu      sync.Mutex
			adopted []string
		)

		go func() {
			for batch := range stream {
				mu.Lock()
				for _, e := range batch.Events {
					if e.Type == "CustomObjectEventRecorded" && e.Key == releaseKind+"/shop" {
						adopted = append(adopted, fmt.Sprint(e.Payload))
					}
				}
				mu.Unlock()
			}
		}()

		req.Adopt = true

		started, _, err := client.Rigger().StackApply(req, nil)
		must.NoError(t, err, must.Sprint("the apply with adopt"))

		op := waitOperation(t, client, started.Name)
		must.Eq(t, "Succeeded", op.Status.Phase, must.Sprint(op.Status.Error))

		rel, _, err := client.Releases().Info("shop", &api.QueryOptions{Namespace: "default"})
		must.NoError(t, err)
		must.Len(t, 1, rel.Status.Resources, must.Sprintf("%+v", rel.Status))
		must.Eq(t, "reader", rel.Status.Resources[0].Name)

		must.Wait(t, wait.InitialSuccess(wait.ErrorFunc(func() error {
			mu.Lock()
			defer mu.Unlock()

			for _, p := range adopted {
				if strings.Contains(p, "Adopted") && strings.Contains(p, "acl-policy//reader") {
					return nil
				}
			}

			return fmt.Errorf("the events recorded on the release are %v, want the take-over of the policy", adopted)
		}), wait.Timeout(30*time.Second), wait.Gap(100*time.Millisecond)))
	})
}
