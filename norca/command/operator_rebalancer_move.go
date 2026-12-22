// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package command

import (
	"fmt"
	"strings"

	"github.com/bacanoo-io/norca/norca/api"
	"github.com/posener/complete"
)

type OperatorRebalancerMoveCommand struct {
	Meta
}

func (c *OperatorRebalancerMoveCommand) Name() string { return "operator rebalancer move" }

func (c *OperatorRebalancerMoveCommand) Synopsis() string {
	return "Move the work off a node by hand"
}

func (c *OperatorRebalancerMoveCommand) Help() string {
	helpText := `
Usage: norca operator rebalancer move -node <node ID> [options]

  Moves the allocations off one node with a rebalance drain, the same drain
  the rebalancer starts, and returns when the drain has started. The move
  needs no rebalancer configuration and works with the rebalancer disabled.

  The move is refused, without a drain, with one of these kinds:
  node_not_ready, node_draining or node_ineligible when the node is not
  ready, drains or is ineligible; dry_run_config when the rebalancer runs
  with dry_run = true and the move is not a dry run; protected when the meta
  key norca.rebalance.protect is "true"; deployment, sysbatch, pinned or
  not_opted_in when an allocation is of a job with an active deployment or
  one that does not place its current version yet, of a sysbatch job, tied to
  the node, or of a group that does not allow rebalancing;
  max_concurrent_drains when that many nodes of the region drain;
  unit_draining when another node of the unit drains; no_allocation when the
  node has no allocation to move; no_fit when the scheduler would place an
  allocation on no other node (its checks, constraints, ports, volumes and
  devices, within max_target_utilization); start_changed when the node, its
  allocations or their jobs changed before the drain started. The kind and
  the reason are printed.

  Unlike a pass, a move skips the cooldown, the fragmentation threshold,
  max_candidate_utilization, the acceptance of the plan (min_improvement,
  max_score_loss, and that the largest free block of CPU or memory on one
  node does not shrink) and the skips of a whole unit (node_pools,
  min_pool_nodes, the spread algorithm, node groups). The improvement is
  shown: by how much the largest free block grows, as a share of the node. A
  loss of score is shown and does not refuse the move either: the moves list
  the score of each allocation where it runs and on its target, or "-" when
  it has none.

  A move whose write outcome is unknown is an error (exit code 1), and a
  manual retry can then be refused with 'node_draining' (exit code 2), so
  check 'norca operator rebalancer status' or 'norca node status' first.

  Exit codes: 0 when the drain started, or when a dry run would start it;
  2 when the move was refused; 1 on an error.

  If ACLs are enabled, this command requires a token with the 'node:write'
  capability.

General Options:

  ` + generalOptionsUsage(usageOptsDefault|usageOptsNoNamespace) + `

Rebalancer Move Options:

  -node=<node ID>
    The node to move the work off. A prefix of the ID is enough. Required.

  -scope=<scope>
    Where the allocations may go: "datacenter" or "region". Defaults to the
    scope of the rebalancer configuration.

  -dry-run
    Simulate the move and print the plan, without starting the drain.

  -json
    Output the result in JSON format. The exit code stays.
`
	return strings.TrimSpace(helpText)
}

func (c *OperatorRebalancerMoveCommand) AutocompleteFlags() complete.Flags {
	return mergeAutocompleteFlags(c.Meta.AutocompleteFlags(FlagSetClient),
		complete.Flags{
			"-node":    complete.PredictAnything,
			"-scope":   complete.PredictSet("datacenter", "region"),
			"-dry-run": complete.PredictNothing,
			"-json":    complete.PredictNothing,
		})
}

func (c *OperatorRebalancerMoveCommand) AutocompleteArgs() complete.Predictor {
	return complete.PredictNothing
}

func (c *OperatorRebalancerMoveCommand) Run(args []string) int {
	var nodeID, scope string
	var dryRun, jsonOutput bool
	flags := c.Meta.FlagSet(c.Name(), FlagSetClient)
	flags.Usage = func() { c.Ui.Output(c.Help()) }
	flags.StringVar(&nodeID, "node", "", "")
	flags.StringVar(&scope, "scope", "", "")
	flags.BoolVar(&dryRun, "dry-run", false, "")
	flags.BoolVar(&jsonOutput, "json", false, "")
	if err := flags.Parse(args); err != nil {
		return 1
	}
	if len(flags.Args()) != 0 {
		c.Ui.Error("This command takes no arguments")
		c.Ui.Error(commandErrorText(c))
		return 1
	}
	if nodeID == "" {
		c.Ui.Error("The -node flag is required")
		c.Ui.Error(commandErrorText(c))
		return 1
	}
	if scope != "" && scope != "datacenter" && scope != "region" {
		c.Ui.Error(fmt.Sprintf("The scope must be \"datacenter\" or \"region\", got %q", scope))
		return 1
	}

	client, err := c.Meta.Client()
	if err != nil {
		c.Ui.Error(fmt.Sprintf("Error initializing client: %s", err))
		return 1
	}
	fullID, err := lookupNodeID(client.Nodes(), nodeID)
	if err != nil {
		c.Ui.Error(err.Error())
		return 1
	}

	res, _, err := client.Operator().RebalancerMove(&api.RebalancerMoveRequest{
		NodeID: fullID,
		Scope:  scope,
		DryRun: dryRun,
	}, nil)
	if err != nil {
		c.Ui.Error(fmt.Sprintf("Error moving the work off node %q: %s", fullID, err))
		return 1
	}

	refused := res.RefusalKind != "" || res.Refusal != ""
	code := 0
	if refused {
		code = 2
	}

	if jsonOutput {
		out, err := rebalancerJSON(res)
		if err != nil {
			c.Ui.Error(err.Error())
			return 1
		}
		c.Ui.Output(out)
		return code
	}

	c.Ui.Output(c.Colorize().Color(formatRebalancerMove(res)))
	return code
}

// formatRebalancerMove renders the result of a manual move.
func formatRebalancerMove(res *api.RebalancerMoveResult) string {
	name := rebalancerNodeName(res.NodeID, res.NodeName)
	if res.RefusalKind != "" || res.Refusal != "" {
		var b strings.Builder
		fmt.Fprintf(&b, "Refused to move node %s: %s", name, res.Refusal)
		if res.RefusalKind != "" {
			fmt.Fprintf(&b, " (%s)", res.RefusalKind)
		}
		if p := res.Plan; p != nil {
			fmt.Fprintf(&b, "\nPlan: fragmentation %.3f -> %.3f, improvement %.3f, %d allocations",
				p.Before.Max, p.After.Max, p.Improvement, len(p.Moves))
		}
		return b.String()
	}

	verb := "Started a rebalance drain of"
	if res.DryRun {
		verb = "Dry run: would start a rebalance drain of"
	}
	var b strings.Builder
	fmt.Fprintf(&b, "%s node %s (%s), scope %s", verb, name, res.NodeID, res.Scope)
	p := res.Plan
	if p == nil {
		return b.String()
	}
	fmt.Fprintf(&b, ": fragmentation %.3f -> %.3f, improvement %.3f, %d allocations",
		p.Before.Max, p.After.Max, p.Improvement, len(p.Moves))
	if len(p.Moves) > 0 {
		rows := []string{"Allocation|Target Node|Held In|Score"}
		for _, m := range p.Moves {
			score := "-"
			if m.Scored {
				score = fmt.Sprintf("%.2f -> %.2f", shownScore(m.ScoreBefore), shownScore(m.ScoreAfter))
			}
			rows = append(rows, fmt.Sprintf("%s|%s|%s|%s",
				limit(m.AllocID, shortId), limit(m.TargetNodeID, shortId), m.HintDatacenter, score))
		}
		b.WriteString("\n\n[bold]Moves[reset]\n")
		b.WriteString(formatList(rows))
	}
	return b.String()
}
