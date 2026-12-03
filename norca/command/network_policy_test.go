// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package command

import (
	"testing"

	"github.com/bacanoo-io/norca/norca/api"
	"github.com/bacanoo-io/norca/norca/ci"
	"github.com/mitchellh/cli"
	"github.com/shoenig/test/must"
)

func TestNetworkPolicyCommand_Implements(t *testing.T) {
	ci.Parallel(t)
	var _ cli.Command = &NetworkPolicyCommand{}
	var _ cli.Command = &NetworkPolicyApplyCommand{}
	var _ cli.Command = &NetworkPolicyListCommand{}
	var _ cli.Command = &NetworkPolicyStatusCommand{}
	var _ cli.Command = &NetworkPolicyDeleteCommand{}
}

func TestFormatNetworkPolicyRules_Except(t *testing.T) {
	ci.Parallel(t)

	out := formatNetworkPolicyRules("egress", []*api.NetworkPolicyRule{{
		Peers: []*api.NetworkPolicyPeer{{CIDR: []string{"0.0.0.0/0"}, Except: []string{"10.0.0.0/8", "169.254.169.254/32"}}},
	}})
	must.Eq(t, []string{"egress|#0|allow|0.0.0.0/0 except 10.0.0.0/8,169.254.169.254/32|<any>"}, out)
}

func TestFormatNetworkPolicyRules(t *testing.T) {
	ci.Parallel(t)

	rows := formatNetworkPolicyRules("egress", []*api.NetworkPolicyRule{
		{Peers: []*api.NetworkPolicyPeer{{CIDR: []string{"10.0.0.0/8"}}}, Ports: []string{"443/tcp"}},
		{Name: "all"},
	})
	must.Eq(t, []string{
		"egress|#0|allow|10.0.0.0/8|443/tcp",
		"egress|all|allow|<any>|<any>",
	}, rows)
	must.Eq(t, "a=1,b=2", formatNetworkPolicySelector(map[string]string{"b": "2", "a": "1"}))
}
