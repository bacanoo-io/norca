// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package command

import (
	"strings"

	"github.com/mitchellh/cli"
)

// MTLSCommand groups the commands of the native mTLS certificate authority
// of a region.
type MTLSCommand struct {
	Meta
}

func (c *MTLSCommand) Name() string { return "mtls" }

func (c *MTLSCommand) Run(_ []string) int { return cli.RunResultHelp }

func (c *MTLSCommand) Synopsis() string {
	return "Provides tools for the native mTLS certificate authority"
}

func (c *MTLSCommand) Help() string {
	helpText := `
Usage: norca mtls <subcommand> [options]

  This command groups subcommands for the native mTLS certificate authority
  of the region: the CA that signs the workload certificates of the services
  with an mtls block. It is not the built-in certificate issuer ("norca
  certificate").

  List the CAs of the trust bundle of the region:

      $ norca mtls roots

  Print the trust bundle, every CA certificate in PEM:

      $ norca mtls roots -pem

  Rotate the CA in two steps: prepare the next CA, which enters the trust
  bundle and signs nothing, and activate it once everyone who trusts the
  bundle of the region (for example a linked region) has taken it:

      $ norca mtls ca prepare
      $ norca mtls ca activate

  Create the link root of region links and sign the link CA of a region,
  offline:

      $ norca mtls link-ca create-root -out ./link-ca
      $ norca mtls link-ca sign -root-cert ./link-ca/link-root.pem \
          -root-key ./link-ca/link-root.key -region us-east csr.pem

  Please see the individual subcommand help for detailed usage information.
`
	return strings.TrimSpace(helpText)
}
