// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package command

import (
	"fmt"
	"sort"
	"strings"

	"github.com/bacanoo-io/norca/norca/api"
	"github.com/mitchellh/cli"
)

type NetworkPolicyCommand struct {
	Meta
}

func (c *NetworkPolicyCommand) Name() string {
	return "network-policy"
}

func (c *NetworkPolicyCommand) Synopsis() string {
	return "Interact with network policies"
}

func (c *NetworkPolicyCommand) Help() string {
	helpText := `
Usage: norca network-policy <subcommand> [options] [args]

  This command groups subcommands for interacting with network policies.
  A network policy restricts the ingress and egress traffic of the
  allocations of a namespace selected by their job and task group meta. The
  rules are enforced with nftables in the network namespace of the
  allocation (bridge and CNI network modes). With -admin, the subcommands
  manage the cluster level admin network policies, whose allow and deny
  rules namespace policies cannot override.

  Create or update a network policy:

    $ norca network-policy apply <path>

  List the network policies of a namespace:

    $ norca network-policy list -namespace prod

  Show a network policy and the allocations it selects:

    $ norca network-policy status -namespace prod <name>

  Delete a network policy:

    $ norca network-policy delete -namespace prod <name>

  Please refer to individual subcommand help for detailed usage information.
`
	return strings.TrimSpace(helpText)
}

func (c *NetworkPolicyCommand) Run(args []string) int {
	return cli.RunResultHelp
}

// formatNetworkPolicySelector formats a selector as k=v pairs.
func formatNetworkPolicySelector(selector map[string]string) string {
	if len(selector) == 0 {
		return "<all>"
	}
	keys := make([]string, 0, len(selector))
	for k := range selector {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	parts := make([]string, len(keys))
	for i, k := range keys {
		parts[i] = k + "=" + selector[k]
	}
	return strings.Join(parts, ",")
}

// formatNetworkPolicyRules formats the rules of a direction, one per line.
func formatNetworkPolicyRules(direction string, rules []*api.NetworkPolicyRule) []string {
	var out []string
	for i, rule := range rules {
		name := rule.Name
		if name == "" {
			name = fmt.Sprintf("#%d", i)
		}
		action := rule.Action
		if action == "" {
			action = api.NetworkPolicyActionAllow
		}
		peers := make([]string, 0, len(rule.Peers))
		for _, p := range rule.Peers {
			switch {
			case len(p.CIDR) > 0:
				text := strings.Join(p.CIDR, ",")
				if len(p.Except) > 0 {
					text += " except " + strings.Join(p.Except, ",")
				}
				peers = append(peers, text)
			default:
				ns := p.Namespace
				if ns == "" {
					ns = "<same>"
				}
				peers = append(peers, fmt.Sprintf("namespace=%s selector=%s", ns, formatNetworkPolicySelector(p.Selector)))
			}
		}
		peerText := "<any>"
		if len(peers) > 0 {
			peerText = strings.Join(peers, "; ")
		}
		ports := "<any>"
		if len(rule.Ports) > 0 {
			ports = strings.Join(rule.Ports, ",")
		}
		out = append(out, fmt.Sprintf("%s|%s|%s|%s|%s", direction, name, action, peerText, ports))
	}
	return out
}

// formatNetworkPolicyAllocs formats the allocation status list.
func formatNetworkPolicyAllocs(allocs []*api.NetworkPolicyAllocStatus, length int) string {
	if len(allocs) == 0 {
		return "No allocations selected"
	}
	rows := []string{"ID|Namespace|Job|Group|Node|Mode|Enforceable|Reason"}
	for _, a := range allocs {
		node := a.NodeName
		if node == "" {
			node = limit(a.NodeID, length)
		}
		rows = append(rows, fmt.Sprintf("%s|%s|%s|%s|%s|%s|%t|%s",
			limit(a.ID, length), a.Namespace, a.JobID, a.TaskGroup, node, a.NetworkMode, a.Enforceable, a.Reason))
	}
	return formatList(rows)
}
