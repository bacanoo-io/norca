// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package command

import (
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/posener/complete"

	"github.com/bacanoo-io/norca/norca/api"
)

type OperatorAutopilotHealthCommand struct {
	Meta
}

func (c *OperatorAutopilotHealthCommand) Help() string {
	helpText := `
Usage: norca operator autopilot health [options]

  Displays the health of the servers of the region, as the leader sees it, and
  whether their clocks agree with that of the leader.

  If ACLs are enabled, this command requires a token with the 'operator:read'
  capability.

General Options:

  ` + generalOptionsUsage(usageOptsDefault|usageOptsNoNamespace) + `

Health Options:

  -json
    Output the health in its JSON format.

  -t
    Format and display the health using a Go template.
`
	return strings.TrimSpace(helpText)
}

func (c *OperatorAutopilotHealthCommand) AutocompleteFlags() complete.Flags {
	return mergeAutocompleteFlags(c.Meta.AutocompleteFlags(FlagSetClient),
		complete.Flags{
			"-json": complete.PredictNothing,
			"-t":    complete.PredictAnything,
		})
}

func (c *OperatorAutopilotHealthCommand) AutocompleteArgs() complete.Predictor {
	return complete.PredictNothing
}

func (c *OperatorAutopilotHealthCommand) Synopsis() string {
	return "Display the health of the servers"
}

func (c *OperatorAutopilotHealthCommand) Name() string { return "operator autopilot health" }

func (c *OperatorAutopilotHealthCommand) Run(args []string) int {
	var json bool
	var tmpl string
	flags := c.Meta.FlagSet(c.Name(), FlagSetClient)
	flags.Usage = func() { c.Ui.Output(c.Help()) }
	flags.BoolVar(&json, "json", false, "")
	flags.StringVar(&tmpl, "t", "", "")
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
	health, _, err := client.Operator().AutopilotServerHealth(nil)
	if err != nil {
		c.Ui.Error(fmt.Sprintf("Error querying the health of the servers: %s", err))
		return 1
	}

	if json || tmpl != "" {
		out, err := Format(json, tmpl, health)
		if err != nil {
			c.Ui.Error(err.Error())
			return 1
		}
		c.Ui.Output(out)
		return 0
	}

	c.Ui.Output(formatKV([]string{
		fmt.Sprintf("Healthy|%v", health.Healthy),
		fmt.Sprintf("Failure Tolerance|%d", health.FailureTolerance),
	}))
	c.Ui.Output("")
	slices.SortFunc(health.Servers, func(a, b api.ServerHealth) int { return strings.Compare(a.Name, b.Name) })
	rows := []string{"Name|Status|Healthy|Leader|Voter|Last Contact|Last Index|Clock"}
	differing := 0
	for _, server := range health.Servers {
		if server.ClockDiffers {
			differing++
		}
		rows = append(rows, fmt.Sprintf("%s|%s|%v|%v|%v|%s|%d|%s", server.Name, server.SerfStatus, server.Healthy,
			server.Leader, server.Voter, server.LastContact, server.LastIndex, formatServerClock(server)))
	}
	c.Ui.Output(formatList(rows))
	if differing > 0 {
		c.Ui.Warn(fmt.Sprintf("\nThe clocks of %d server(s) differ from that of the leader by more than one second. "+
			"Synchronize the clocks of all servers and clients.", differing))
	}
	return 0
}

func formatServerClock(server api.ServerHealth) string {
	ahead := server.ClockAhead.Round(time.Millisecond)
	switch {
	case server.SerfStatus != "alive": // not asked for its time
		return "unknown"
	case !server.ClockDiffers:
		return "ok"
	case ahead < 0:
		return ahead.Abs().String() + " behind"
	default:
		return ahead.String() + " ahead"
	}
}
