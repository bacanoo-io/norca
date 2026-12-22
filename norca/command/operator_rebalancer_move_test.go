// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package command

import (
	"encoding/json"
	"fmt"
	"regexp"
	"testing"

	"github.com/bacanoo-io/norca/norca/api"
	"github.com/bacanoo-io/norca/norca/ci"
	"github.com/bacanoo-io/norca/norca/command/agent"
	"github.com/bacanoo-io/norca/norca/norca/mock"
	"github.com/bacanoo-io/norca/norca/testutil"
	"github.com/mitchellh/cli"
	"github.com/shoenig/test/must"
)

func TestOperatorRebalancerMoveCommand(t *testing.T) {
	ci.Parallel(t)
	var _ cli.Command = &OperatorRebalancerMoveCommand{}

	s, client, addr := testServer(t, true, nil)
	defer s.Shutdown()

	var nodeID string
	testutil.WaitForResult(func() (bool, error) {
		nodes, _, err := client.Nodes().List(nil)
		if err != nil {
			return false, err
		}
		if len(nodes) == 0 || nodes[0].Status != "ready" {
			return false, fmt.Errorf("node not ready")
		}
		nodeID = nodes[0].ID
		return true, nil
	}, func(err error) { must.NoError(t, err) })

	ui := cli.NewMockUi()
	cmd := &OperatorRebalancerMoveCommand{Meta: Meta{Ui: ui}}
	must.Eq(t, 2, cmd.Run([]string{"-address=" + addr, "-node", nodeID}), must.Sprint(ui.ErrorWriter.String()))
	must.StrContains(t, ui.OutputWriter.String(), "Refused to move node")
	must.StrContains(t, ui.OutputWriter.String(), "no allocation to move")

	ui = cli.NewMockUi()
	cmd = &OperatorRebalancerMoveCommand{Meta: Meta{Ui: ui}}
	must.Eq(t, 2, cmd.Run([]string{"-address=" + addr, "-node", nodeID, "-json", "-dry-run"}), must.Sprint(ui.ErrorWriter.String()))
	var res api.RebalancerMoveResult
	must.NoError(t, json.Unmarshal(ui.OutputWriter.Bytes(), &res))
	must.Eq(t, "no_allocation", res.RefusalKind)
	must.Eq(t, nodeID, res.NodeID)

	// No node.
	ui = cli.NewMockUi()
	cmd = &OperatorRebalancerMoveCommand{Meta: Meta{Ui: ui}}
	must.Eq(t, 1, cmd.Run([]string{"-address=" + addr}))

	// A bad scope.
	ui = cli.NewMockUi()
	cmd = &OperatorRebalancerMoveCommand{Meta: Meta{Ui: ui}}
	must.Eq(t, 1, cmd.Run([]string{"-address=" + addr, "-node", nodeID, "-scope", "zone"}))
	must.StrContains(t, ui.ErrorWriter.String(), `scope must be "datacenter" or "region"`)

	// An unknown prefix.
	ui = cli.NewMockUi()
	cmd = &OperatorRebalancerMoveCommand{Meta: Meta{Ui: ui}}
	must.Eq(t, 1, cmd.Run([]string{"-address=" + addr, "-node", "ffffffff"}))
}

func TestFormatRebalancerMove(t *testing.T) {
	ci.Parallel(t)

	plan := &api.RebalancerPlan{
		Before: api.RebalancerFrag{Max: 0.7}, After: api.RebalancerFrag{Max: 0.565}, Improvement: 0.35,
		Moves: []*api.RebalancerPlannedMove{{AllocID: "alloc-1234567", TargetNodeID: "node-7654321", HintDatacenter: "dc1"}},
	}
	out := formatRebalancerMove(&api.RebalancerMoveResult{
		NodeID: "n1", NodeName: "one", Scope: "datacenter", DryRun: true, Plan: plan,
	})
	must.StrContains(t, out, "Dry run: would start")
	must.StrContains(t, out, "0.700 -> 0.565, improvement 0.350, 1 allocations")
	must.StrContains(t, out, "Held In")
	// A move without scores, as of an older server.
	must.RegexMatch(t, regexp.MustCompile(`(?m)^Allocation\s+Target Node\s+Held In\s+Score$`), out)
	must.RegexMatch(t, regexp.MustCompile(`(?m)^alloc-12\s+node-765\s+dc1\s+-$`), out)

	out = formatRebalancerMove(&api.RebalancerMoveResult{
		NodeID: "n1", NodeName: "one", Scope: "region", Started: true, Plan: plan,
	})
	must.StrContains(t, out, "Started a rebalance drain of node one (n1), scope region")

	// A loss of score, above the default max_score_loss too, is shown and is
	// no refusal.
	out = formatRebalancerMove(&api.RebalancerMoveResult{
		NodeID: "n1", NodeName: "one", Scope: "datacenter", Started: true,
		Plan: &api.RebalancerPlan{
			ScoreChange: -1, MaxScoreLoss: 1,
			Moves: []*api.RebalancerPlannedMove{{
				AllocID: "alloc-1234567", TargetNodeID: "node-7654321",
				Scored: true, ScoreBefore: 1, ScoreAfter: 0,
			}, {
				AllocID: "noise-1234567", TargetNodeID: "node-7654321",
				Scored: true, ScoreBefore: -1e-10, ScoreAfter: -1e-10,
			}, {
				AllocID: "small-1234567", TargetNodeID: "node-7654321",
				Scored: true, ScoreBefore: 0.005, ScoreAfter: -0.005,
			}},
		},
	})
	must.StrContains(t, out, "Started a rebalance drain of")
	must.StrNotContains(t, out, "Refused")
	must.RegexMatch(t, regexp.MustCompile(`(?m)^alloc-12\s+node-765\s+<none>\s+1\.00 -> 0\.00$`), out)
	must.RegexMatch(t, regexp.MustCompile(`(?m)^noise-12\s+node-765\s+<none>\s+0\.00 -> 0\.00$`), out)
	must.RegexMatch(t, regexp.MustCompile(`(?m)^small-12\s+node-765\s+<none>\s+0\.01 -> -0\.01$`), out)
}

func TestOperatorRebalancerMoveCommand_RPCError(t *testing.T) {
	ci.Parallel(t)

	srv, _, addr := testServer(t, true, func(c *agent.Config) {
		c.ACL.Enabled = true
	})
	defer srv.Shutdown()

	state := srv.Agent.Server().State()
	reader := mock.CreatePolicyAndToken(t, state, 1000, "node-read", mock.NodePolicy("read"))
	writer := mock.CreatePolicyAndToken(t, state, 1002, "node-write", mock.NodePolicy("write"))

	client, err := api.NewClient(&api.Config{Address: addr, SecretID: srv.RootToken.SecretID})
	must.NoError(t, err)
	var nodeID string
	testutil.WaitForResult(func() (bool, error) {
		nodes, _, err := client.Nodes().List(nil)
		if err != nil {
			return false, err
		}
		if len(nodes) == 0 || nodes[0].Status != "ready" {
			return false, fmt.Errorf("node not ready")
		}
		nodeID = nodes[0].ID
		return true, nil
	}, func(err error) { must.NoError(t, err) })

	// The token reads nodes but cannot write them: the RPC fails, exit 1.
	ui := cli.NewMockUi()
	cmd := &OperatorRebalancerMoveCommand{Meta: Meta{Ui: ui}}
	must.Eq(t, 1, cmd.Run([]string{"-address=" + addr, "-token=" + reader.SecretID, "-node", nodeID}))
	must.StrContains(t, ui.ErrorWriter.String(), "Permission denied")

	// With node:write the token reaches the move, which is refused (exit 2).
	ui = cli.NewMockUi()
	cmd = &OperatorRebalancerMoveCommand{Meta: Meta{Ui: ui}}
	must.Eq(t, 2, cmd.Run([]string{"-address=" + addr, "-token=" + writer.SecretID, "-node", nodeID}), must.Sprint(ui.ErrorWriter.String()))
	must.StrContains(t, ui.OutputWriter.String(), "no allocation to move")
}
