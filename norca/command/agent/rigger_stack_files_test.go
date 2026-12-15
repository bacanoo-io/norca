// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package agent

import (
	"context"
	"fmt"
	"slices"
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

// stackPlainFiles is a local stack without modules: a plain ACL policy and
// a plain job in its own directory.
var stackPlainFiles = fstest.MapFS{
	"s/stack.hcl": {Data: []byte("rigger {\n  name      = \"shop\"\n  region    = \"global\"\n  namespace = \"default\"\n}\n")},
	"s/reader.acl.hcl": {Data: []byte(`policy "reader" {
  name  = "shop-reader"
  rules = "namespace \"default\" { policy = \"read\" }"
}
`)},
	"s/worker.norca.hcl": {Data: []byte(`job "worker" {
  datacenters = ["dc1"]

  group "worker" {
    task "worker" {
      driver = "mock_driver"

      config {
        run_for = "10m"
      }
    }
  }
}
`)},
}

// The plain files of a stack sent as files reach the servers, whose
// evaluation in its own process gives the release named after the stack;
// its apply writes the release, which the bus tells of.
func TestRiggerStack_PlainFilesServer(t *testing.T) {
	ci.Parallel(t)

	eng, err := rigger.New()
	must.NoError(t, err)

	st, diags := eng.LoadStack(t.Context(), stackPlainFiles, "s")
	must.False(t, diags.HasErrors(), must.Sprint(diags))

	files, err := packageArchive(st)
	must.NoError(t, err)

	httpACLTest(t, nil, func(s *TestAgent) {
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

		must.Eq(t, "shop:install", stackActions(plan.Plan.Releases))
		must.Eq(t, "default", plan.Plan.Releases[0].Release.Namespace)

		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()

		releaseKind := api.ReleaseObjectGroup + "/" + api.ReleaseKind

		stream, err := client.EventStream().Stream(ctx, map[api.Topic][]string{api.TopicCustomObject: {releaseKind}}, 0, nil)
		must.NoError(t, err)

		var (
			mu   sync.Mutex
			keys []string
		)

		go func() {
			for batch := range stream {
				mu.Lock()
				for _, e := range batch.Events {
					keys = append(keys, e.Namespace+" "+e.Key)
				}
				mu.Unlock()
			}
		}()

		started, _, err := client.Rigger().StackApply(req, nil)
		must.NoError(t, err)

		op := waitOperation(t, client, started.Name)
		must.Eq(t, "Succeeded", op.Status.Phase, must.Sprint(op.Status.Error))
		must.Eq(t, "shop:install", operationActions(op.Status.Outcomes))

		want := "default " + releaseKind + "/shop"

		must.Wait(t, wait.InitialSuccess(wait.ErrorFunc(func() error {
			mu.Lock()
			defer mu.Unlock()

			if !slices.Contains(keys, want) {
				return fmt.Errorf("the events of releases are %v, want %q", keys, want)
			}

			return nil
		}), wait.Timeout(30*time.Second), wait.Gap(100*time.Millisecond)))

		rel, _, err := client.Releases().Info("shop", &api.QueryOptions{Namespace: "default"})
		must.NoError(t, err)
		must.Eq(t, 2, len(rel.Status.Resources), must.Sprintf("%+v", rel.Status))
	})
}
