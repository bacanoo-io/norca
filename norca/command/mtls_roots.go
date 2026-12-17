// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package command

import (
	"fmt"
	"strings"

	"github.com/bacanoo-io/norca/norca/api"
	"github.com/posener/complete"
)

// MTLSRootsCommand prints the trust bundle of the native mTLS of a region.
type MTLSRootsCommand struct {
	Meta
}

func (c *MTLSRootsCommand) Name() string { return "mtls roots" }

func (c *MTLSRootsCommand) Synopsis() string {
	return "List the CAs of the native mTLS trust bundle"
}

func (c *MTLSRootsCommand) Help() string {
	helpText := `
Usage: norca mtls roots [options]

  Lists the certificate authorities of the native mTLS trust bundle of the
  region: the active CA, which signs the workload certificates, the prepared
  CA, which is trusted and signs nothing until it is activated, and the
  retired CAs, trusted until the certificates they signed have expired.

General Options:

  ` + generalOptionsUsage(usageOptsDefault|usageOptsNoNamespace) + `

Roots Options:

  -pem
    Print the certificate of every CA of the trust bundle (active, prepared
    and retired) in PEM, one after another: the bundle a peer has to trust.

  -json
    Output the trust bundle in JSON format.
`
	return strings.TrimSpace(helpText)
}

func (c *MTLSRootsCommand) AutocompleteFlags() complete.Flags {
	return mergeAutocompleteFlags(c.Meta.AutocompleteFlags(FlagSetClient),
		complete.Flags{
			"-pem":  complete.PredictNothing,
			"-json": complete.PredictNothing,
		})
}

func (c *MTLSRootsCommand) AutocompleteArgs() complete.Predictor {
	return complete.PredictNothing
}

func (c *MTLSRootsCommand) Run(args []string) int {
	var pemOutput, jsonOutput bool
	flags := c.Meta.FlagSet(c.Name(), FlagSetClient)
	flags.Usage = func() { c.Ui.Output(c.Help()) }
	flags.BoolVar(&pemOutput, "pem", false, "")
	flags.BoolVar(&jsonOutput, "json", false, "")
	if err := flags.Parse(args); err != nil {
		return 1
	}
	if len(flags.Args()) != 0 {
		c.Ui.Error("This command takes no arguments")
		c.Ui.Error(commandErrorText(c))
		return 1
	}
	if pemOutput && jsonOutput {
		c.Ui.Error("Only one of -pem and -json can be given")
		c.Ui.Error(commandErrorText(c))
		return 1
	}

	client, err := c.Meta.Client()
	if err != nil {
		c.Ui.Error(fmt.Sprintf("Error initializing client: %s", err))
		return 1
	}
	roots, _, err := client.MTLS().Roots(nil)
	if err != nil {
		c.Ui.Error(fmt.Sprintf("Error querying the trust bundle: %s", err))
		return 1
	}

	switch {
	case jsonOutput:
		out, err := Format(true, "", roots)
		if err != nil {
			c.Ui.Error(err.Error())
			return 1
		}
		c.Ui.Output(out)
		return 0

	case len(roots.Roots) == 0:
		c.Ui.Error("The region has no certificate authority yet: the leader creates it once the keyring is ready")
		return 1

	case pemOutput:
		certs := make([]string, 0, len(roots.Roots))
		for _, root := range roots.Roots {
			certs = append(certs, strings.TrimSpace(root.RootCert))
		}
		c.Ui.Output(strings.Join(certs, "\n"))
		return 0
	}

	c.Ui.Output(formatKV([]string{
		fmt.Sprintf("Trust Domain|%s", roots.TrustDomain),
		fmt.Sprintf("Active CA|%s", roots.ActiveRootID),
	}))
	c.Ui.Output("")
	rows := []string{"ID|State|Trust Domain|Not After|Prepared At|Rotated Out At"}
	for _, root := range roots.Roots {
		rows = append(rows, fmt.Sprintf("%s|%s|%s|%s|%s|%s",
			root.ID, mtlsRootState(root), root.TrustDomain, formatTime(root.NotAfter),
			formatTime(root.PreparedAt), formatTime(root.RotatedOutAt)))
	}
	c.Ui.Output(formatList(rows))
	return 0
}

// mtlsRootState names the state of a CA of the trust bundle.
func mtlsRootState(root *api.MTLSRoot) string {
	switch {
	case root.Active:
		return "active"
	case root.IsPrepared():
		return "prepared"
	default:
		return "retired"
	}
}
