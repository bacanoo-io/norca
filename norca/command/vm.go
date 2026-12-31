// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package command

import (
	"strings"

	"github.com/mitchellh/cli"
)

type VMCommand struct {
	Meta
}

func (c *VMCommand) Name() string { return "vm" }

func (c *VMCommand) Synopsis() string { return "Interact with virtual machines" }

func (c *VMCommand) Help() string {
	helpText := `
Usage: norca vm <subcommand> [options] [args]

  This command groups subcommands for virtual machines. A virtual machine (VM)
  is a task of a job with the "vm" task driver.

  Log in at the serial console of a VM:

    $ norca vm console <allocation>

  Please see the individual subcommand help for detailed usage information.
`
	return strings.TrimSpace(helpText)
}

func (c *VMCommand) Run([]string) int { return cli.RunResultHelp }
