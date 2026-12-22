// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package command

import (
	"fmt"
	"strings"
	"time"

	"github.com/bacanoo-io/norca/norca/api"
	"github.com/posener/complete"
)

// How many skips and blocked works the status shows without -verbose.
const (
	rebalancerSkipsShown = 20
	rebalancerWorkShown  = 20
)

type OperatorRebalancerStatusCommand struct {
	Meta
}

func (c *OperatorRebalancerStatusCommand) Name() string { return "operator rebalancer status" }

func (c *OperatorRebalancerStatusCommand) Synopsis() string {
	return "Display the status of the rebalancer"
}

func (c *OperatorRebalancerStatusCommand) Help() string {
	helpText := `
Usage: norca operator rebalancer status [options]

  Displays the status of the rebalancer of the region, answered by the
  leader: its mode, the settings, the last pass with the fragmentation of
  the pools, the blocked work, the drains it planned, the running rebalance
  drains, the nodes in cooldown, the replacements of drained allocations that
  run in another datacenter and the units and nodes it made no plan for.

  The blocked work is shown with trigger = "blocked" only: the groups with a
  blocked evaluation, the highest priority first, and what the pass found out
  about each:

    planned      A drain is planned for it. The reason says whether it started.
    held         A node was drained for it already. No other node is drained
                 for it while that drain runs and before "Held Until".
    fits_now     It fits on a node without a drain.
    fits_drained It fits on a node that is drained for other work, beside that
                 work, so no other node is drained for it.
    no_fit       No drain makes room for it. The reason counts the checked nodes
                 by what is missing.
    not_checked  The pass did not look for room for it. The reason says why.

  The improvement of a plan is by how much the drain enlarges the largest
  free block of CPU or of memory on one node, as a share of the drained node.
  It is 0 with after_drain = "ineligible".

  The score of a plan is the change of the scheduler's scores of its
  allocations for their preferences, negative for a loss. An allocation
  without a score counts nothing in it.

  The status is a snapshot. To watch it, run the command again.

  If ACLs are enabled, this command requires a token with the 'operator:read'
  capability.

General Options:

  ` + generalOptionsUsage(usageOptsDefault|usageOptsNoNamespace) + `

Rebalancer Status Options:

  -json
    Output the status in JSON format.

  -verbose
    Show all skips and all blocked work of the last pass, not the first 20 of
    each, and full allocation IDs.
`
	return strings.TrimSpace(helpText)
}

func (c *OperatorRebalancerStatusCommand) AutocompleteFlags() complete.Flags {
	return mergeAutocompleteFlags(c.Meta.AutocompleteFlags(FlagSetClient),
		complete.Flags{
			"-json":    complete.PredictNothing,
			"-verbose": complete.PredictNothing,
		})
}

func (c *OperatorRebalancerStatusCommand) AutocompleteArgs() complete.Predictor {
	return complete.PredictNothing
}

func (c *OperatorRebalancerStatusCommand) Run(args []string) int {
	var jsonOutput, verbose bool
	flags := c.Meta.FlagSet(c.Name(), FlagSetClient)
	flags.Usage = func() { c.Ui.Output(c.Help()) }
	flags.BoolVar(&jsonOutput, "json", false, "")
	flags.BoolVar(&verbose, "verbose", false, "")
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
	status, _, err := client.Operator().RebalancerStatus(nil)
	if err != nil {
		c.Ui.Error(fmt.Sprintf("Error querying the rebalancer status: %s", err))
		return 1
	}

	if jsonOutput {
		out, err := rebalancerJSON(status)
		if err != nil {
			c.Ui.Error(err.Error())
			return 1
		}
		c.Ui.Output(out)
		return 0
	}

	c.Ui.Output(c.Colorize().Color(formatRebalancerStatus(status, verbose, time.Now())))
	return 0
}

// rebalancerJSON formats v as JSON.
func rebalancerJSON(v any) (string, error) {
	f, err := DataFormat("json", "")
	if err != nil {
		return "", fmt.Errorf("Error getting formatter: %w", err)
	}
	out, err := f.TransformData(v)
	if err != nil {
		return "", fmt.Errorf("Error formatting the data: %w", err)
	}
	return out, nil
}

// rebalancerNodeName is the name of a node, or its ID when it has no name.
func rebalancerNodeName(id, name string) string {
	if name != "" {
		return name
	}
	return id
}

// formatRebalancerStatus renders the status as text with [bold] markup; the
// age of the last pass is taken against now.
func formatRebalancerStatus(st *api.RebalancerStatus, verbose bool, now time.Time) string {
	var b strings.Builder
	cfg := st.Config

	scope := cfg.Scope
	if scope == "" {
		scope = "-"
	}
	trigger := cfg.Trigger
	if trigger == "" {
		trigger = "-"
	}
	lastPass, lastErr := "No pass yet", ""
	pass := st.LastPass
	if pass != nil {
		lastErr = pass.Error
		if !pass.Time.IsZero() {
			lastPass = fmt.Sprintf("%s (%s), took %s",
				pass.Time.Format(time.RFC3339), prettyTimeDiff(pass.Time, now), pass.Duration.Round(time.Millisecond))
		}
	}
	rows := []string{
		fmt.Sprintf("Mode|%s", st.Mode),
		fmt.Sprintf("Server|%s", st.Server),
		fmt.Sprintf("Trigger|%s", trigger),
		fmt.Sprintf("Scope|%s", scope),
		fmt.Sprintf("Interval|%s", cfg.Interval),
		fmt.Sprintf("Max Concurrent Drains|%d", cfg.MaxConcurrentDrains),
		fmt.Sprintf("Max Score Loss|%g", cfg.MaxScoreLoss),
		fmt.Sprintf("Last Pass|%s", lastPass),
	}
	if lastErr != "" {
		rows = append(rows, fmt.Sprintf("Last Error|%s", lastErr))
	}
	b.WriteString("[bold]Rebalancer[reset]\n")
	b.WriteString(formatKV(rows))

	if pass == nil {
		pass = &api.RebalancerPass{}
	}

	b.WriteString("\n\n[bold]Fragmentation[reset]\n")
	if len(pass.Fragmentation) == 0 {
		b.WriteString("None")
	} else {
		rows := []string{"Node Pool|Datacenter|CPU|Memory|F"}
		for _, f := range pass.Fragmentation {
			rows = append(rows, fmt.Sprintf("%s|%s|%.3f|%.3f|%.3f", f.NodePool, f.Datacenter, f.CPU, f.Memory, f.Max))
		}
		b.WriteString(formatList(rows))
	}

	if cfg.Trigger == "blocked" {
		b.WriteString("\n\n[bold]Blocked work[reset]\n")
		b.WriteString(formatRebalancerBlockedWork(pass, verbose))
	}

	b.WriteString("\n\n[bold]Plans[reset]\n")
	if len(pass.Plans) == 0 {
		b.WriteString("None")
	} else {
		rows := []string{"Node|Pool|Datacenter|Fragmentation|Improvement|Utilization|Score|Allocations"}
		for _, p := range pass.Plans {
			rows = append(rows, fmt.Sprintf("%s|%s|%s|%.3f -> %.3f|%.3f|%.3f|%+.2f|%d",
				rebalancerNodeName(p.NodeID, p.NodeName), p.NodePool, p.Datacenter,
				p.Before.Max, p.After.Max, p.Improvement, p.Utilization, shownScore(p.ScoreChange), len(p.Moves)))
		}
		b.WriteString(formatList(rows))
	}

	b.WriteString("\n\n[bold]Rebalance Drains[reset]\n")
	if len(pass.Drains) == 0 {
		b.WriteString("None")
	} else {
		rows := []string{"Node|Started|Requested By|Reason"}
		for _, d := range pass.Drains {
			// A drain without a requester is a drain of the loop.
			requestedBy := d.RequestedBy
			if requestedBy == "" {
				requestedBy = "rebalancer"
			}
			rows = append(rows, fmt.Sprintf("%s|%s|%s|%s",
				rebalancerNodeName(d.NodeID, d.NodeName), formatTime(d.StartedAt), requestedBy, d.Meta["norca.rebalance.reason"]))
		}
		b.WriteString(formatList(rows))
	}

	b.WriteString("\n\n[bold]Cooldowns[reset]\n")
	if len(pass.Cooldowns) == 0 {
		b.WriteString("None")
	} else {
		rows := []string{"Node|Until|Last Drain By|Backed Off"}
		for _, cd := range pass.Cooldowns {
			backedOff := "no"
			if cd.BackedOff {
				backedOff = "yes"
			}
			// No identity (ACLs off, the anonymous token) is "-", as the
			// Started By of node status shows it.
			drainBy := cd.DrainBy
			if drainBy == "" {
				drainBy = "-"
			}
			rows = append(rows, fmt.Sprintf("%s|%s|%s|%s",
				rebalancerNodeName(cd.NodeID, cd.NodeName), formatTime(cd.Until), drainBy, backedOff))
		}
		b.WriteString(formatList(rows))
	}

	b.WriteString("\n\n[bold]Moved To Another Datacenter[reset]\n")
	if len(pass.DatacenterChanges) == 0 {
		b.WriteString("None")
	} else {
		length := shortId
		if verbose {
			length = fullId
		}
		rows := []string{"Allocation|Job|From|To|Replacement"}
		for _, c := range pass.DatacenterChanges {
			rows = append(rows, fmt.Sprintf("%s|%s/%s|%s|%s|%s",
				limit(c.AllocID, length), c.Namespace, c.JobID, c.Datacenter, c.ReplacementDatacenter, limit(c.ReplacementAllocID, length)))
		}
		b.WriteString(formatList(rows))
	}

	b.WriteString("\n\n[bold]Skips[reset]\n")
	if len(pass.Skips) == 0 {
		b.WriteString("None")
	} else {
		skips := pass.Skips
		more := 0
		if !verbose && len(skips) > rebalancerSkipsShown {
			more = len(skips) - rebalancerSkipsShown
			skips = skips[:rebalancerSkipsShown]
		}
		rows := []string{"Pool|Datacenter|Node|Kind|Reason"}
		for _, s := range skips {
			node := ""
			if s.NodeID != "" || s.NodeName != "" {
				node = rebalancerNodeName(s.NodeID, s.NodeName)
			}
			rows = append(rows, fmt.Sprintf("%s|%s|%s|%s|%s", s.NodePool, s.Datacenter, node, s.Kind, s.Reason))
		}
		b.WriteString(formatList(rows))
		if more > 0 {
			fmt.Fprintf(&b, "\n%d more skips; -verbose shows all", more)
		}
	}
	if pass.SkipsDropped > 0 {
		fmt.Fprintf(&b, "\n%d skips not kept by the server", pass.SkipsDropped)
	}
	return b.String()
}

// formatRebalancerBlockedWork renders the blocked work of the pass. A pass that did
// not look at it says so: another trigger, disabled, or it ended before.
func formatRebalancerBlockedWork(pass *api.RebalancerPass, verbose bool) string {
	if !pass.BlockedWorkChecked {
		return "Not looked at in this pass"
	}
	if len(pass.BlockedWork) == 0 {
		return "None"
	}
	works, more := pass.BlockedWork, 0
	if !verbose && len(works) > rebalancerWorkShown {
		works, more = works[:rebalancerWorkShown], len(works)-rebalancerWorkShown
	}
	rows := []string{"Job|Group|Version|Priority|Since|State|Node|Held Until|Reason"}
	for _, w := range works {
		node, heldUntil := "-", "-"
		if w.NodeID != "" || w.NodeName != "" {
			node = rebalancerNodeName(w.NodeID, w.NodeName)
		}
		if !w.HeldUntil.IsZero() {
			heldUntil = formatTime(w.HeldUntil)
		}
		rows = append(rows, fmt.Sprintf("%s/%s|%s|%d|%d|%s|%s|%s|%s|%s",
			w.Namespace, w.JobID, w.Group, w.JobVersion, w.Priority, formatTime(w.Since), w.State, node, heldUntil, w.Reason))
	}
	out := formatList(rows)
	if more > 0 {
		out += fmt.Sprintf("\n%d more works; -verbose shows all", more)
	}
	if pass.BlockedWorkDropped > 0 {
		out += fmt.Sprintf("\n%d works not kept by the server", pass.BlockedWorkDropped)
	}
	return out
}
