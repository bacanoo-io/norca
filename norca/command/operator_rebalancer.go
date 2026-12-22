// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package command

import (
	"math"
	"strings"

	"github.com/mitchellh/cli"
)

type OperatorRebalancerCommand struct {
	Meta
}

func (c *OperatorRebalancerCommand) Name() string { return "operator rebalancer" }

func (c *OperatorRebalancerCommand) Run(args []string) int {
	return cli.RunResultHelp
}

func (c *OperatorRebalancerCommand) Synopsis() string {
	return "Provides tools for the rebalancer of the servers"
}

func (c *OperatorRebalancerCommand) Help() string {
	helpText := `
Usage: norca operator rebalancer <subcommand> [options]

  This command groups subcommands for the rebalancer: the loop on the leader
  that drains fragmented nodes so that their work moves to other nodes of the
  pool, and the manual move of one node.

  Show the status of the rebalancer of the region:

      $ norca operator rebalancer status

  Move the work off one node:

      $ norca operator rebalancer move -node <node ID>

  Please see the individual subcommand help for detailed usage information.
  `
	return strings.TrimSpace(helpText)
}

// shownScore returns v, or 0 when v has no digit to show with two decimals, so
// that the rest of a sum of floats does not print as -0.00.
func shownScore(v float64) float64 {
	if math.Abs(v) < 0.005 {
		return 0
	}
	return v
}
