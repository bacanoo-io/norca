// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package agent

import (
	"maps"
	"testing"
	"testing/fstest"
	"time"

	"github.com/shoenig/test/must"

	"github.com/bacanoo-io/norca/norca/api"
	"github.com/bacanoo-io/norca/norca/ci"
	"github.com/bacanoo-io/norca/norca/testutil"
	rigger "github.com/bacanoo-io/norca/rigger"
)

// gatedJob is the job of riggerHostModule with the approval gate.
const gatedJob = `job "web" {
  datacenters = ["dc1"]

  gate {
    approval = true
  }

  group "web" {
    count = var.count

    update {
      min_healthy_time = "1s"
    }

    task "web" {
      driver = "mock_driver"

      config {
        run_for = "10m"
      }
    }
  }
}
`

// An install whose job waits at the approval gate says so in its
// response, as an operation says it of each release; a plan says nothing.
func TestHTTP_RiggerInstallGate(t *testing.T) {
	ci.Parallel(t)

	httpACLTest(t, nil, func(s *TestAgent) {
		testutil.WaitForLeader(t, s.RPC)

		client := s.Client()
		client.SetSecretID(s.RootToken.SecretID)

		eng, err := rigger.New()
		must.NoError(t, err)

		gated := maps.Clone(riggerHostModule)
		gated["web.norca.hcl"] = &fstest.MapFile{Data: []byte(gatedJob)}

		m, diags := eng.LoadModule(t.Context(), gated)
		must.False(t, diags.HasErrors(), must.Sprint(diags))

		files, err := m.Archive()
		must.NoError(t, err)

		req := &api.RiggerInstallRequest{Release: "web", Files: files, Timeout: 30 * time.Second}

		planned, _, err := client.Rigger().Install(req, true, nil)
		must.NoError(t, err)
		must.Eq(t, "", planned.Gate, must.Sprint("a plan waits at no gate"))

		done, _, err := client.Rigger().Install(req, false, nil)
		must.NoError(t, err)
		must.Eq(t, uint64(1), done.Revision)
		must.StrContains(t, done.Gate, "norca deployment run ")
	})
}
