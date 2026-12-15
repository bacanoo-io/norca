// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package agent

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"testing"
	"testing/fstest"
	"time"

	"github.com/shoenig/test/must"

	"github.com/bacanoo-io/norca/norca/api"
	"github.com/bacanoo-io/norca/norca/ci"
	"github.com/bacanoo-io/norca/norca/norca"
	"github.com/bacanoo-io/norca/norca/testutil"
	rigger "github.com/bacanoo-io/norca/rigger"
	"github.com/bacanoo-io/norca/rigger/cli/norcaapi"
	"github.com/bacanoo-io/norca/rigger/resource"
)

// TestMain runs the test binary as the process of the evaluations of a
// server of these tests: os.Executable is the test binary, which a server
// runs again as its hidden command for the evaluations of an operation. Its
// checker of the resources recurses without end on the Variable of a stack
// named overflow (overflowChecker).
func TestMain(m *testing.M) {
	if code, ok := norca.RiggerEvaluationChild(os.Args[1:], rigger.WithResourceChecker(overflowChecker{})); ok {
		os.Exit(code)
	}

	os.Exit(m.Run())
}

// overflowPath is the path of the Variable of the stack riggerChildStack
// named overflow.
const overflowPath = "child/overflow"

// overflowChecker is the checker of the resources of the process of the
// evaluations of these tests: the checker of Norca, which recurses without
// end on a Variable at overflowPath. The language of Rigger has no
// construct that overflows the stack of that process: it bounds the nesting
// of a text (256), the operators and brackets of a text (20,000, which bound
// the depth of a value built by locals), the depth of child modules (8) and
// of jsondecode, and counts the items of the collections a function gives;
// the deepest recursion left, the order of a chain of locals (one file of
// 1 MiB holds about 75,000, which take under 4 MiB of stack), stays under
// the stack of the process, at least 8 MiB and 128 MiB at the default
// memory. That walk stays recursive (decided 2026-12-02): its worst case,
// about 4 MiB, is under the stack floor of 8 MiB.
// So the stack overflow of an evaluation is this checker's, which runs in
// the evaluation of the module as the checker of Norca does.
type overflowChecker struct{}

func (overflowChecker) CheckResource(ctx context.Context, namespace string, r resource.Resource, secrets []string) error {
	if bytes.Contains(r.Spec, []byte(overflowPath)) {
		return fmt.Errorf("never reached: %d", recurse(0))
	}

	return norcaapi.ResourceChecker{}.CheckResource(ctx, namespace, r, secrets)
}

// recurse calls itself without end.
func recurse(n int) int {
	var pad [64]byte

	pad[n%len(pad)] = byte(n)

	return recurse(n+1) + int(pad[0])
}

// riggerLeader is the leader of the cluster of s, its Raft term, and
// whether s still leads: a stack overflow or an allocation past the memory
// of the evaluation process ends that process, not the server, so the
// leader and its term stay.
func riggerLeader(t *testing.T, s *TestAgent) (string, string, bool) {
	t.Helper()

	leader, err := s.Client().Status().Leader()
	must.NoError(t, err)

	return leader, s.Agent.Server().Stats()["raft"]["term"], s.Agent.Server().IsLeader()
}

// riggerLeaderStays fails t unless the leader of s, its term and its
// leadership are those of before.
func riggerLeaderStays(t *testing.T, s *TestAgent, leader, term string) {
	t.Helper()

	nowLeader, nowTerm, leads := riggerLeader(t, s)
	must.Eq(t, leader, nowLeader, must.Sprint("the leader changed"))
	must.Eq(t, term, nowTerm, must.Sprint("the Raft term changed"))
	must.True(t, leads, must.Sprint("the server no longer leads"))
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

	files, err := packageArchive(st)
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

// A stack overflow in the evaluation of a module fails the plan of its stack
// with the cause and the stack it went past, and only that: the server stays
// the leader of the same term and plans the next stack in a new process. The
// overflow is that of the checker of these tests (overflowChecker): the
// language has none.
func TestHTTP_RiggerChild_StackOverflow(t *testing.T) {
	ci.Parallel(t)

	// 256 MiB: a stack of 32 MiB, which overflows within a second.
	httpACLTest(t, func(c *Config) {
		c.Server.Rigger = &RiggerConfig{EvaluationMaxMemory: "256MiB"}
	}, func(s *TestAgent) {
		testutil.WaitForLeader(t, s.RPC)

		client := s.Client()
		client.SetSecretID(s.RootToken.SecretID)

		leader, term, _ := riggerLeader(t, s)

		_, _, err := client.Rigger().StackPlan(&api.RiggerStackRequest{Files: riggerChildStack(t, "overflow", nil)}, nil)
		must.ErrorContains(t, err,
			"the evaluation process ended: a stack overflow: the evaluation went deeper than a stack of 32 MiB")

		riggerLeaderStays(t, s, leader, term)

		plan, _, err := client.Rigger().StackPlan(&api.RiggerStackRequest{Files: riggerChildStack(t, "shop", nil)}, nil)
		must.NoError(t, err)
		must.Len(t, 1, plan.Plan.Releases)

		riggerLeaderStays(t, s, leader, term)
	})
}

// A module that runs past rigger.evaluation_max_time is killed with its
// process, and the plan of its stack names the limit and the setting; the
// server stays the leader and plans the next stack. The module takes far
// more steps than an evaluation may, so the steps are raised to let the
// time end it: the time of the library (30 s) would end it too, later.
func TestHTTP_RiggerChild_TimeLimit(t *testing.T) {
	ci.Parallel(t)

	httpACLTest(t, func(c *Config) {
		c.Server.Rigger = &RiggerConfig{EvaluationMaxTime: "2s", EvaluationMaxSteps: 2_000_000_000}
	}, func(s *TestAgent) {
		testutil.WaitForLeader(t, s.RPC)

		client := s.Client()
		client.SetSecretID(s.RootToken.SecretID)

		leader, term, _ := riggerLeader(t, s)

		// A billion items of for expressions (range gives at most 1024
		// values); each inner list is garbage at once, so the memory stays
		// small.
		slow := "locals {\n  slow = length([for a in range(1000) : length([for b in range(1000) : " +
			"length([for c in range(1000) : a])])])\n}\n"

		start := time.Now()

		_, _, err := client.Rigger().StackPlan(&api.RiggerStackRequest{
			Files: riggerChildStack(t, "slow", map[string]string{"locals.hcl": slow}),
		}, nil)
		must.ErrorContains(t, err,
			"the evaluation process ended: it was killed after the time limit of 2s (rigger.evaluation_max_time of the server configuration)")

		took := time.Since(start)
		t.Logf("the plan failed after %s", took)
		must.Less(t, 20*time.Second, took)

		riggerLeaderStays(t, s, leader, term)

		plan, _, err := client.Rigger().StackPlan(&api.RiggerStackRequest{Files: riggerChildStack(t, "shop", nil)}, nil)
		must.NoError(t, err)
		must.Len(t, 1, plan.Plan.Releases)

		riggerLeaderStays(t, s, leader, term)
	})
}
