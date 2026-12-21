// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package command

import (
	"fmt"
	"strings"

	"github.com/bacanoo-io/norca/norca/api"
)

// outputRebalance prints which task groups of the job opted in to the
// rebalancer (migrate { rebalance = true }), if any did.
func (c *JobStatusCommand) outputRebalance(job *api.Job) {
	// The name width is taken over all groups on purpose, not only the opted-in
	// ones, so the column lines up with the group names of the rest of the output.
	width := 0
	for _, tg := range job.TaskGroups {
		if tg.Name != nil && len(*tg.Name) > width {
			width = len(*tg.Name)
		}
	}

	var rows []string
	for _, tg := range job.TaskGroups {
		if tg.Name == nil || tg.Migrate == nil || tg.Migrate.Rebalance == nil || !*tg.Migrate.Rebalance {
			continue
		}

		state := "allowed"
		if s := tg.Migrate.RebalanceScope; s != nil && *s != "" {
			state += fmt.Sprintf(" (scope: %s)", *s)
		}
		rows = append(rows, fmt.Sprintf("%-*s  %s", width, *tg.Name, state))
	}
	if len(rows) == 0 {
		return
	}

	c.Ui.Output(c.Colorize().Color("\n[bold]Rebalancing[reset]"))
	c.Ui.Output(strings.Join(rows, "\n"))
}
