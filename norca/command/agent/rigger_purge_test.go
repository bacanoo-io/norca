// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package agent

import (
	"fmt"
	"testing"
	"testing/fstest"
	"time"

	"github.com/shoenig/test/must"
	"github.com/shoenig/test/wait"

	"github.com/bacanoo-io/norca/norca/api"
	"github.com/bacanoo-io/norca/norca/ci"
	"github.com/bacanoo-io/norca/norca/norca/structs"
	"github.com/bacanoo-io/norca/norca/testutil"
	"github.com/bacanoo-io/norca/rigger"
)

// A stack takes the secrets of a namespace with it only when the request says so:
// its plan shows them, and an apply or a destroy without that starts nothing.
func TestRiggerStack_PurgeSecrets(t *testing.T) {
	ci.Parallel(t)

	eng, err := rigger.New()
	must.NoError(t, err)

	// The namespaces of the releases of the stack, each with its own.
	request := func(releases ...string) *api.RiggerStackRequest {
		fsys := fstest.MapFS{}
		stack := "rigger {\n  name      = \"shop\"\n  region    = \"global\"\n  namespace = \"default\"\n}\n"

		for _, name := range releases {
			stack += fmt.Sprintf("module %q {\n  source = \"./modules/%s\"\n}\n", name, name)
			fsys["s/modules/"+name+"/metadata.hcl"] = &fstest.MapFile{Data: []byte(fmt.Sprintf("module {\n  name    = %q\n  version = \"1.0.0\"\n}\n", name))}
			fsys["s/modules/"+name+"/ns.namespace.hcl"] = &fstest.MapFile{Data: []byte(fmt.Sprintf("namespace \"ns\" {\n  name = \"of-%s\"\n}\n", name))}
		}

		fsys["s/stack.hcl"] = &fstest.MapFile{Data: []byte(stack)}

		st, diags := eng.LoadStack(t.Context(), fsys, "s")
		must.False(t, diags.HasErrors(), must.Sprint(diags))

		files, err := packageArchive(st)
		must.NoError(t, err)

		return &api.RiggerStackRequest{Files: files}
	}

	httpTest(t, nil, func(s *TestAgent) {
		testutil.WaitForLeader(t, s.RPC)

		client := s.Client()
		store := s.server.State()

		run := func(start func(*api.RiggerStackRequest, *api.WriteOptions) (*api.RiggerOperation, *api.WriteMeta, error), req *api.RiggerStackRequest) *api.RiggerOperation {
			t.Helper()

			started, _, err := start(req, nil)
			must.NoError(t, err)

			op := waitOperation(t, client, started.Name)
			must.Eq(t, "Succeeded", op.Status.Phase, must.Sprint(op.Status.Error))

			return op
		}
		exists := func(name string) bool {
			ns, err := store.NamespaceByName(nil, name)
			must.NoError(t, err)

			return ns != nil
		}

		// The kinds of Rigger are registered by the leader after its
		// election.
		must.Wait(t, wait.InitialSuccess(wait.ErrorFunc(func() error {
			_, _, err := client.Rigger().StackPlan(request("one", "two"), nil)

			return err
		}), wait.Timeout(30*time.Second), wait.Gap(100*time.Millisecond)))

		run(client.Rigger().StackApply, request("one", "two"))

		for _, ns := range []string{"of-one", "of-two"} {
			index, err := store.LatestIndex()
			must.NoError(t, err)
			must.NoError(t, store.ApplySecret(structs.MsgTypeTestSetup, index+1, &structs.SecretApplyRequest{
				Secret: &structs.Secret{Namespace: ns, Path: "app/db", CurrentVersion: 1}}))
		}

		// The stack without the release one, which a prune uninstalls.
		req := request("two")
		plan, _, err := client.Rigger().StackPlan(req, nil)
		must.NoError(t, err)

		removed := plan.Plan.Releases[1]
		must.Eq(t, "remove", removed.Action)
		must.Len(t, 1, removed.Changes)
		must.Eq(t, "delete", removed.Changes[0].Action)
		must.Eq(t, "1 secret(s)", removed.Changes[0].Purge)

		req.Prune = true
		_, _, err = client.Rigger().StackApply(req, nil)
		must.ErrorContains(t, err, "409")
		must.ErrorContains(t, err, "namespace of-one (1 secret(s))")
		must.ErrorContains(t, err, "--purge-secrets")
		must.True(t, exists("of-one"))

		req.PurgeSecrets = true
		must.True(t, run(client.Rigger().StackApply, req).Spec.PurgeSecrets)
		must.False(t, exists("of-one"))
		must.True(t, exists("of-two"))

		// A destroy.
		req = request("two")
		_, _, err = client.Rigger().StackDestroy(req, nil)
		must.ErrorContains(t, err, "409")
		must.ErrorContains(t, err, "namespace of-two (1 secret(s))")

		req.PurgeSecrets = true
		must.True(t, run(client.Rigger().StackDestroy, req).Spec.PurgeSecrets)
		must.False(t, exists("of-two"))
	})
}

// So for a release of a module on its own.
func TestRiggerInstall_PurgeSecrets(t *testing.T) {
	ci.Parallel(t)

	eng, err := rigger.New()
	must.NoError(t, err)

	request := func(namespaces ...string) *api.RiggerInstallRequest {
		fsys := fstest.MapFS{"metadata.hcl": {Data: []byte("module {\n  name    = \"spaces\"\n  version = \"1.0.0\"\n}\n")}}
		for _, ns := range namespaces {
			fsys[ns+".namespace.hcl"] = &fstest.MapFile{Data: []byte(fmt.Sprintf("namespace %q {\n  name = %q\n}\n", ns, ns))}
		}

		m, diags := eng.LoadModule(t.Context(), fsys)
		must.False(t, diags.HasErrors(), must.Sprint(diags))

		files, err := m.Archive()
		must.NoError(t, err)

		return &api.RiggerInstallRequest{Release: "spaces", Files: files}
	}

	httpTest(t, nil, func(s *TestAgent) {
		testutil.WaitForLeader(t, s.RPC)

		client := s.Client()
		store := s.server.State()

		must.Wait(t, wait.InitialSuccess(wait.ErrorFunc(func() error {
			_, _, err := client.Rigger().Install(request("one", "two"), false, nil)

			return err
		}), wait.Timeout(30*time.Second), wait.Gap(100*time.Millisecond)))

		index, err := store.LatestIndex()
		must.NoError(t, err)
		must.NoError(t, store.ApplySecret(structs.MsgTypeTestSetup, index+1, &structs.SecretApplyRequest{
			Secret: &structs.Secret{Namespace: "one", Path: "app/db", CurrentVersion: 1}}))

		req := request("two")
		_, _, err = client.Rigger().Install(req, false, nil)
		must.ErrorContains(t, err, "409")
		must.ErrorContains(t, err, "namespace one (1 secret(s))")

		req.PurgeSecrets = true
		_, _, err = client.Rigger().Install(req, false, nil)
		must.NoError(t, err)

		ns, err := store.NamespaceByName(nil, "one")
		must.NoError(t, err)
		must.Nil(t, ns)
	})
}
