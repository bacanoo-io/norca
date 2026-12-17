// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package command

import (
	"fmt"
	"strings"

	"github.com/mitchellh/cli"
	"github.com/posener/complete"
)

// MTLSCACommand groups the commands that change the native mTLS CA of a
// region.
type MTLSCACommand struct {
	Meta
}

func (c *MTLSCACommand) Name() string { return "mtls ca" }

func (c *MTLSCACommand) Run(_ []string) int { return cli.RunResultHelp }

func (c *MTLSCACommand) Synopsis() string {
	return "Prepare, activate and rotate the native mTLS certificate authority"
}

func (c *MTLSCACommand) Help() string {
	helpText := `
Usage: norca mtls ca <subcommand> [options]

  This command groups subcommands that change the native mTLS certificate
  authority of the region. The leader creates the CA, prepares the next one
  at two thirds of its life and activates it ca_activation_delay later (the
  mtls block of the server configuration).

  Prepare the next CA: it enters the trust bundle and signs nothing yet:

      $ norca mtls ca prepare

  Activate the prepared CA: it signs, the previous one retires:

      $ norca mtls ca activate

  Prepare and activate in one step:

      $ norca mtls ca rotate

  Please see the individual subcommand help for detailed usage information.
`
	return strings.TrimSpace(helpText)
}

// MTLSCAPrepareCommand prepares the next native mTLS CA of a region.
type MTLSCAPrepareCommand struct {
	Meta
}

func (c *MTLSCAPrepareCommand) Name() string { return "mtls ca prepare" }

func (c *MTLSCAPrepareCommand) Synopsis() string {
	return "Prepare the next native mTLS certificate authority"
}

func (c *MTLSCAPrepareCommand) Help() string {
	helpText := `
Usage: norca mtls ca prepare [options]

  Prepares the next certificate authority of the region: it enters the trust
  bundle at once and signs nothing until it is activated ("norca mtls ca
  activate"). In between, everyone who trusts the bundle of the region, for
  example a linked region, takes the new CA ("norca mtls roots -pem"). If a
  CA is prepared already, it is printed and nothing changes.

  If ACLs are enabled, this command requires a management token.

General Options:

  ` + generalOptionsUsage(usageOptsDefault|usageOptsNoNamespace) + `
`
	return strings.TrimSpace(helpText)
}

func (c *MTLSCAPrepareCommand) AutocompleteFlags() complete.Flags {
	return c.Meta.AutocompleteFlags(FlagSetClient)
}

func (c *MTLSCAPrepareCommand) AutocompleteArgs() complete.Predictor {
	return complete.PredictNothing
}

func (c *MTLSCAPrepareCommand) Run(args []string) int {
	flags := c.Meta.FlagSet(c.Name(), FlagSetClient)
	flags.Usage = func() { c.Ui.Output(c.Help()) }
	if err := flags.Parse(args); err != nil {
		return 1
	}
	if len(flags.Args()) != 0 {
		c.Ui.Error("This command takes no arguments")
		c.Ui.Error(commandErrorText(c))
		return 1
	}
	client, err := c.Meta.Client()
	if err != nil {
		c.Ui.Error(fmt.Sprintf("Error initializing client: %s", err))
		return 1
	}
	resp, err := client.MTLS().PrepareCA(nil)
	if err != nil {
		c.Ui.Error(fmt.Sprintf("Error preparing the certificate authority: %s", err))
		return 1
	}
	c.Ui.Output(fmt.Sprintf("Prepared certificate authority %s: it is in the trust bundle and signs nothing until it is activated", resp.RootID))
	return 0
}

// MTLSCAActivateCommand activates the prepared native mTLS CA of a region.
type MTLSCAActivateCommand struct {
	Meta
}

func (c *MTLSCAActivateCommand) Name() string { return "mtls ca activate" }

func (c *MTLSCAActivateCommand) Synopsis() string {
	return "Activate the prepared native mTLS certificate authority"
}

func (c *MTLSCAActivateCommand) Help() string {
	helpText := `
Usage: norca mtls ca activate [options]

  Activates the prepared certificate authority of the region: it signs the
  workload certificates from now on, and the clients issue the certificates
  of their tasks again with it. The previous CA retires: it stays in the
  trust bundle until the certificates it signed have expired.

  If ACLs are enabled, this command requires a management token.

General Options:

  ` + generalOptionsUsage(usageOptsDefault|usageOptsNoNamespace) + `

Activate Options:

  -root-id=<ID>
    The ID of the prepared CA, as "norca mtls ca prepare" or "norca mtls
    roots" shows it. If another CA is prepared, nothing changes.
`
	return strings.TrimSpace(helpText)
}

func (c *MTLSCAActivateCommand) AutocompleteFlags() complete.Flags {
	return mergeAutocompleteFlags(c.Meta.AutocompleteFlags(FlagSetClient),
		complete.Flags{"-root-id": complete.PredictAnything})
}

func (c *MTLSCAActivateCommand) AutocompleteArgs() complete.Predictor {
	return complete.PredictNothing
}

func (c *MTLSCAActivateCommand) Run(args []string) int {
	var rootID string
	flags := c.Meta.FlagSet(c.Name(), FlagSetClient)
	flags.Usage = func() { c.Ui.Output(c.Help()) }
	flags.StringVar(&rootID, "root-id", "", "")
	if err := flags.Parse(args); err != nil {
		return 1
	}
	if len(flags.Args()) != 0 {
		c.Ui.Error("This command takes no arguments")
		c.Ui.Error(commandErrorText(c))
		return 1
	}
	client, err := c.Meta.Client()
	if err != nil {
		c.Ui.Error(fmt.Sprintf("Error initializing client: %s", err))
		return 1
	}
	resp, err := client.MTLS().ActivateCA(rootID, nil)
	if err != nil {
		c.Ui.Error(fmt.Sprintf("Error activating the certificate authority: %s", err))
		return 1
	}
	c.Ui.Output(fmt.Sprintf("Activated certificate authority %s", resp.RootID))
	return 0
}

// MTLSCARotateCommand rotates the native mTLS CA of a region in one step.
type MTLSCARotateCommand struct {
	Meta
}

func (c *MTLSCARotateCommand) Name() string { return "mtls ca rotate" }

func (c *MTLSCARotateCommand) Synopsis() string {
	return "Replace the native mTLS certificate authority in one step"
}

func (c *MTLSCARotateCommand) Help() string {
	helpText := `
Usage: norca mtls ca rotate [options]

  Replaces the certificate authority of the region in one step: it activates
  the prepared CA, or a new one if none is prepared. The previous CA retires
  and stays in the trust bundle until the certificates it signed have
  expired. Peers that trust the bundle of the region but have not taken the
  new CA yet refuse the certificates it signs; "norca mtls ca prepare" and
  "norca mtls ca activate" give them the time.

  If ACLs are enabled, this command requires a management token.

General Options:

  ` + generalOptionsUsage(usageOptsDefault|usageOptsNoNamespace) + `
`
	return strings.TrimSpace(helpText)
}

func (c *MTLSCARotateCommand) AutocompleteFlags() complete.Flags {
	return c.Meta.AutocompleteFlags(FlagSetClient)
}

func (c *MTLSCARotateCommand) AutocompleteArgs() complete.Predictor {
	return complete.PredictNothing
}

func (c *MTLSCARotateCommand) Run(args []string) int {
	flags := c.Meta.FlagSet(c.Name(), FlagSetClient)
	flags.Usage = func() { c.Ui.Output(c.Help()) }
	if err := flags.Parse(args); err != nil {
		return 1
	}
	if len(flags.Args()) != 0 {
		c.Ui.Error("This command takes no arguments")
		c.Ui.Error(commandErrorText(c))
		return 1
	}
	client, err := c.Meta.Client()
	if err != nil {
		c.Ui.Error(fmt.Sprintf("Error initializing client: %s", err))
		return 1
	}
	resp, err := client.MTLS().RotateCA(nil)
	if err != nil {
		c.Ui.Error(fmt.Sprintf("Error rotating the certificate authority: %s", err))
		return 1
	}
	c.Ui.Output(fmt.Sprintf("Rotated to certificate authority %s", resp.RootID))
	return 0
}
