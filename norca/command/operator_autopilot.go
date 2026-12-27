// Copyright (c) HashiCorp, Inc.
// Modifications Copyright (c) 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package command

import (
	"strings"

	"github.com/mitchellh/cli"
)

type OperatorAutopilotCommand struct {
	Meta
}

func (c *OperatorAutopilotCommand) Name() string { return "operator autopilot" }

func (c *OperatorAutopilotCommand) Run(args []string) int {
	return cli.RunResultHelp
}

func (c *OperatorAutopilotCommand) Synopsis() string {
	return "Provides tools for modifying Autopilot configuration"
}

func (c *OperatorAutopilotCommand) Help() string {
	helpText := `
Usage: norca operator autopilot <subcommand> [options]

  This command groups subcommands for interacting with Norca's Autopilot
  subsystem. Autopilot provides automatic, operator-friendly management of Norca
  servers. The command can be used to view or modify the current Autopilot
  configuration.

  Get the current Autopilot configuration:

      $ norca operator autopilot get-config

  Set a new Autopilot configuration, enabling automatic dead server cleanup:

      $ norca operator autopilot set-config -cleanup-dead-servers=true

  Get the health of the servers, and whether their clocks agree:

      $ norca operator autopilot health

  Please see the individual subcommand help for detailed usage information.
  `
	return strings.TrimSpace(helpText)
}
