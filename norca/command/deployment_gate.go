// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package command

import (
	"fmt"

	"github.com/bacanoo-io/norca/norca/api"
)

// formatDeploymentGate returns the rows of the approval gate of a deployment
// for formatKV: since when it waits, or the decision, who made it and when.
// It returns nothing for a deployment without a gate.
func formatDeploymentGate(d *api.Deployment) []string {
	if d == nil || d.Gate == nil {
		return nil
	}
	g := d.Gate
	rows := []string{fmt.Sprintf("Approval Gate|waiting since %s", formatUnixNanoTime(g.WaitingSince))}
	if g.Decision == "" {
		return rows
	}
	by := g.DecidedBy
	if by == "" {
		by = "-"
	}
	return []string{
		fmt.Sprintf("Approval Gate|%s", g.Decision),
		fmt.Sprintf("Waited Since|%s", formatUnixNanoTime(g.WaitingSince)),
		fmt.Sprintf("Decided By|%s", by),
		fmt.Sprintf("Decided At|%s", formatUnixNanoTime(g.DecidedAt)),
	}
}

// deploymentWaitsMessage is what the commands that follow a deployment say
// when it waits for approval: how to approve or reject it.
func deploymentWaitsMessage(d *api.Deployment, length int) string {
	id := limit(d.ID, length)
	return fmt.Sprintf("Deployment %q waits for approval since %s.\n"+
		"Approve it with \"norca deployment run %s\" or reject it with \"norca deployment fail %s\".",
		id, formatUnixNanoTime(d.Gate.WaitingSince), id, id)
}
