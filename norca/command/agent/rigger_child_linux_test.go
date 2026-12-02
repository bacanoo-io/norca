// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package agent

import (
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/shoenig/test/must"

	"github.com/bacanoo-io/norca/norca/api"
	"github.com/bacanoo-io/norca/norca/ci"
	"github.com/bacanoo-io/norca/norca/testutil"
)

// A module that allocates without end fails the plan of its stack with the
// cause and the setting, and only that: the server stays the leader of the
// same term and plans the next stack in a new process.
func TestHTTP_RiggerChild_OutOfMemory(t *testing.T) {
	ci.Parallel(t)

	httpACLTest(t, func(c *Config) {
		c.Server.Rigger = &RiggerConfig{EvaluationMaxMemory: "256MiB"}
	}, func(s *TestAgent) {
		testutil.WaitForLeader(t, s.RPC)

		client := s.Client()
		client.SetSecretID(s.RootToken.SecretID)

		leader, term, _ := riggerLeader(t, s)

		// Each local doubles the one before it: 16 bytes doubled 28 times
		// are 4 GiB. A template without a call or a for takes no step.
		var locals strings.Builder

		locals.WriteString("locals {\n  s0 = \"0123456789abcdef\"\n")

		for i := 1; i <= 28; i++ {
			fmt.Fprintf(&locals, "  s%d = \"${local.s%d}${local.s%d}\"\n", i, i-1, i-1)
		}

		locals.WriteString("}\n")

		start := time.Now()

		_, _, err := client.Rigger().StackPlan(&api.RiggerStackRequest{
			Files: riggerChildStack(t, "big", map[string]string{"locals.hcl": locals.String()}),
		}, nil)
		must.ErrorContains(t, err,
			"the evaluation process ended: out of memory: the evaluation needed more than 256 MiB (rigger.evaluation_max_memory of the server configuration)")
		t.Logf("the plan failed after %s", time.Since(start))

		riggerLeaderStays(t, s, leader, term)

		plan, _, err := client.Rigger().StackPlan(&api.RiggerStackRequest{Files: riggerChildStack(t, "shop", nil)}, nil)
		must.NoError(t, err)
		must.Len(t, 1, plan.Plan.Releases)

		riggerLeaderStays(t, s, leader, term)
	})
}
