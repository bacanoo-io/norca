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

// An install records the settings it was made with: it waits until the
// release is ready, for the timeout given, so the plan of the same install
// with the same settings finds the release unchanged.
func TestHTTP_RiggerInstallSettings(t *testing.T) {
	ci.Parallel(t)

	eng, err := rigger.New()
	must.NoError(t, err)

	m, diags := eng.LoadModule(t.Context(), fstest.MapFS{
		"metadata.hcl": {Data: []byte("module {\n  name    = \"m\"\n  version = \"1.0.0\"\n}\n")},
		"x.var.hcl":    {Data: []byte("variable \"x\" {\n  path = \"settings/one\"\n\n  items {\n    v = \"a\"\n  }\n}\n")},
	})
	must.False(t, diags.HasErrors(), must.Sprint(diags))

	files, err := m.Archive()
	must.NoError(t, err)

	httpACLTest(t, nil, func(s *TestAgent) {
		testutil.WaitForLeader(t, s.RPC)

		client := s.Client()
		client.SetSecretID(s.RootToken.SecretID)

		const timeout = 90 * time.Second

		req := &api.RiggerInstallRequest{Release: "one", Files: files, Timeout: timeout}

		must.Wait(t, wait.InitialSuccess(wait.ErrorFunc(func() error {
			_, _, err := client.Rigger().Install(req, false, nil)

			return err
		}), wait.Timeout(30*time.Second), wait.Gap(200*time.Millisecond)))

		plan, _, err := client.Rigger().Install(req, true, nil)
		must.NoError(t, err)
		must.Eq(t, string(rigger.ActionUnchanged), plan.Action)
	})
}
