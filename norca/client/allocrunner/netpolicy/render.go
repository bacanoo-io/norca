// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package netpolicy

import (
	"fmt"
	"net/netip"
	"slices"
	"strings"

	"github.com/bacanoo-io/norca/norca/norca/structs"
)

// match is what one nftables rule matches: peer addresses of one family and
// destination ports of one protocol, or any if there are none. Those that are
// not in the rule itself are in the named set.
type match struct {
	addrs   []AddrRange
	addrSet string
	ports   []PortRange
	portSet string
}

// matches returns the matches of the rule, one nftables rule each. The names of
// their sets start with name.
func (r *Rule) matches(name string) []match {
	addrs := []match{{}}
	if r.Addrs != nil {
		addrs = addrs[:0]
		v6 := slices.IndexFunc(r.Addrs, func(a AddrRange) bool { return a.From.Is6() })
		if v6 < 0 {
			v6 = len(r.Addrs)
		}
		for _, m := range []match{{addrs: r.Addrs[:v6], addrSet: name + "_ipv4"}, {addrs: r.Addrs[v6:], addrSet: name + "_ipv6"}} {
			if len(m.addrs) == 0 {
				continue
			}
			if _, ok := m.addrs[0].prefix(); ok && len(m.addrs) == 1 {
				m.addrSet = ""
			}
			addrs = append(addrs, m)
		}
	}
	if r.Ports == nil {
		return addrs
	}
	var out []match
	for _, m := range addrs {
		for rest := r.Ports; len(rest) > 0; {
			proto := rest[0].Proto
			n := 1
			for n < len(rest) && rest[n].Proto == proto {
				n++
			}
			m.ports, m.portSet, rest = rest[:n], "", rest[n:]
			if n > 1 {
				m.portSet = name + "_" + protoName(proto)
			}
			out = append(out, m)
		}
	}
	return out
}

// set is a named interval set, of addresses or of ports.
type set struct {
	name  string
	addrs []AddrRange
	ports []PortRange
}

// matchSets returns the sets of the matches of a rule. Matches of both address
// families share the set of their ports.
func matchSets(matches []match) []set {
	var out []set
	add := func(s set) {
		if s.name != "" && !slices.ContainsFunc(out, func(o set) bool { return o.name == s.name }) {
			out = append(out, s)
		}
	}
	for _, m := range matches {
		add(set{name: m.addrSet, addrs: m.addrs})
		add(set{name: m.portSet, ports: m.ports})
	}
	return out
}

// ruleSetName returns the start of the names of the sets of a rule of a chain.
func ruleSetName(chain string, rule int) string { return fmt.Sprintf("%s_%d", chain, rule) }

// baseChainName, adminChainName and nsChainName name the chains of a
// direction.
func baseChainName(direction string) string  { return direction }
func adminChainName(direction string) string { return direction + "_admin" }
func nsChainName(direction string) string    { return direction + "_ns" }

// nodeChainName and nodeMapName name the chain and the maps of the table in
// the network namespace of the node. The names of the chains and counters that
// it holds of an allocation start with nodePrefix.
const (
	nodeChainName   = "forward"
	nodeAllocPrefix = "alloc_"
)

func nodeMapName(v6 bool) string {
	if v6 {
		return "ingress_v6"
	}
	return "ingress_v4"
}

func nodePrefix(allocID string) string { return nodeAllocPrefix + allocID + "_" }

// vmForwardChainName is the chain in the hook forward that decides the traffic
// of a VM, and vmChainName the one for a direction of it.
const vmForwardChainName = "vm_forward"

func vmChainName(direction string) string { return "vm_" + direction }

// String renders the rule set in nft syntax. The output is deterministic
// and is used to detect changes, in logs and in tests; Apply programs the
// same rules through netlink.
func (r *Ruleset) String() string {
	if r.Empty() {
		return ""
	}
	var b strings.Builder
	fmt.Fprintf(&b, "table inet %s {\n", TableName)
	r.renderCounters(&b, "", "")
	for _, chain := range []*Chain{r.Ingress, r.Egress} {
		if chain != nil {
			chain.renderSets(&b, "")
		}
	}
	for _, chain := range []*Chain{r.Ingress, r.Egress} {
		if chain != nil {
			chain.render(&b)
		}
	}
	b.WriteString("}\n")
	return b.String()
}

// NodeString renders what the table in the network namespace of the node
// holds of the allocation, in nft syntax.
func (r *Ruleset) NodeString(alloc Alloc) string {
	if r.Empty() || r.Ingress == nil {
		return ""
	}
	direction, prefix := r.Ingress.Direction, nodePrefix(alloc.ID)
	chain := prefix + baseChainName(direction)
	var b strings.Builder
	fmt.Fprintf(&b, "table inet %s {\n", NodeTableName)
	for _, addr := range alloc.Addrs {
		typ := "ipv4_addr"
		if addr.Is6() {
			typ = "ipv6_addr"
		}
		fmt.Fprintf(&b, "\tmap %s {\n\t\ttype %s : verdict\n\t\telements = { %s : jump %s }\n\t}\n",
			nodeMapName(addr.Is6()), typ, addr, chain)
	}
	r.renderCounters(&b, prefix, direction)
	r.Ingress.renderSets(&b, prefix)
	fmt.Fprintf(&b, "\tchain %s {\n", chain)
	for _, addr := range alloc.Addrs {
		fmt.Fprintf(&b, "\t\t%s accept\n", addrMatchText(direction, netip.PrefixFrom(addr, addr.BitLen()), false))
	}
	r.Ingress.renderJumps(&b, prefix)
	b.WriteString("\t}\n")
	r.Ingress.renderLayers(&b, prefix, false)
	b.WriteString("}\n")
	return b.String()
}

// ForwardString renders what the network namespace of the allocation holds for the
// traffic of a VM besides String, in nft syntax.
func (r *Ruleset) ForwardString(alloc Alloc) string {
	if r.Empty() || r.Forward == ForwardNone {
		return ""
	}
	bridged := r.Forward == ForwardBridged
	chains := []*Chain{r.Ingress, r.Egress}
	var b strings.Builder
	if bridged {
		fmt.Fprintf(&b, "table bridge %s {\n", TableName)
		r.renderCounters(&b, "", "")
		for _, chain := range chains {
			if chain != nil {
				chain.renderSets(&b, "")
			}
		}
	} else {
		fmt.Fprintf(&b, "table inet %s {\n", TableName)
	}
	for _, chain := range chains {
		if chain == nil {
			continue
		}
		fmt.Fprintf(&b, "\tchain %s {\n", vmChainName(chain.Direction))
		renderConntrack(&b)
		if bridged {
			renderNeighborDiscovery(&b)
		}
		chain.renderNodeAddrs(&b)
		chain.renderJumps(&b, "")
		b.WriteString("\t\taccept\n\t}\n")
		if bridged {
			chain.renderLayers(&b, "", true)
		}
	}

	fmt.Fprintf(&b, "\tchain %s {\n", vmForwardChainName)
	b.WriteString("\t\ttype filter hook forward priority filter; policy drop;\n")
	if bridged {
		b.WriteString("\t\tether type { arp, 0x8035 } accept\n")
	} else {
		fmt.Fprintf(&b, "\t\tiifname %q oifname %q accept\n", VMInterface, VMInterface)
	}
	pair := func(from, to string, chain *Chain) {
		verdict := "accept"
		if chain != nil {
			verdict = "goto " + vmChainName(chain.Direction)
		}
		fmt.Fprintf(&b, "\t\tiifname %q oifname %q %s\n", from, to, verdict)
	}
	pair(VMInterface, alloc.AllocInterface, r.Egress)
	pair(alloc.AllocInterface, VMInterface, r.Ingress)
	b.WriteString("\t}\n}\n")
	return b.String()
}

// renderCounters renders the counters of a direction, or of both if it is
// empty.
func (r *Ruleset) renderCounters(b *strings.Builder, prefix, direction string) {
	for _, c := range r.Counters {
		if direction == "" || c.Direction == direction {
			fmt.Fprintf(b, "\tcounter %s {\n\t}\n", prefix+c.Name)
		}
	}
}

// renderSets renders the sets of the rules of a direction.
func (c *Chain) renderSets(b *strings.Builder, prefix string) {
	layer := func(chain string, rules []*Rule) {
		for i, rule := range rules {
			for _, s := range matchSets(rule.matches(ruleSetName(prefix+chain, i))) {
				s.render(b)
			}
		}
	}
	layer(adminChainName(c.Direction), c.Admin)
	layer(nsChainName(c.Direction), c.Allow)
}

func (s *set) render(b *strings.Builder) {
	typ := "inet_service"
	elements := make([]string, 0, len(s.addrs)+len(s.ports))
	for _, a := range s.addrs {
		typ = "ipv4_addr"
		if a.From.Is6() {
			typ = "ipv6_addr"
		}
		elements = append(elements, a.String())
	}
	for _, p := range s.ports {
		elements = append(elements, p.String())
	}
	fmt.Fprintf(b, "\tset %s {\n\t\ttype %s\n\t\tflags interval\n\t\telements = { %s }\n\t}\n", s.name, typ, strings.Join(elements, ", "))
}

func (c *Chain) render(b *strings.Builder) {
	hook, ifname := "input", "iifname"
	if c.Direction == structs.NetworkPolicyDirectionEgress {
		hook, ifname = "output", "oifname"
	}
	fmt.Fprintf(b, "\tchain %s {\n", baseChainName(c.Direction))
	fmt.Fprintf(b, "\t\ttype filter hook %s priority filter; policy accept;\n", hook)
	fmt.Fprintf(b, "\t\t%s \"lo\" accept\n", ifname)
	renderConntrack(b)
	renderNeighborDiscovery(b)
	c.renderNodeAddrs(b)
	c.renderJumps(b, "")
	b.WriteString("\t}\n")
	c.renderLayers(b, "", false)
}

func renderConntrack(b *strings.Builder) {
	b.WriteString("\t\tct state established,related accept\n")
	b.WriteString("\t\tct state invalid drop\n")
}

func renderNeighborDiscovery(b *strings.Builder) {
	b.WriteString("\t\tmeta l4proto ipv6-icmp icmpv6 type { nd-router-solicit, nd-router-advert, nd-neighbor-solicit, nd-neighbor-advert } accept\n")
}

func (c *Chain) renderNodeAddrs(b *strings.Builder) {
	for _, addr := range c.NodeAddrs {
		prefix := netip.PrefixFrom(addr, addr.BitLen())
		fmt.Fprintf(b, "\t\t%s accept\n", addrMatchText(c.Direction, prefix, false))
	}
}

// renderJumps renders the jumps to the layers of the direction.
func (c *Chain) renderJumps(b *strings.Builder, prefix string) {
	if len(c.Admin) > 0 {
		fmt.Fprintf(b, "\t\tjump %s\n", prefix+adminChainName(c.Direction))
	}
	if c.Isolated {
		fmt.Fprintf(b, "\t\tjump %s\n", prefix+nsChainName(c.Direction))
	}
}

// renderLayers renders the chains of the layers of the direction, in a table of
// the family inet or bridge.
func (c *Chain) renderLayers(b *strings.Builder, prefix string, bridge bool) {
	if len(c.Admin) > 0 {
		fmt.Fprintf(b, "\tchain %s {\n", prefix+adminChainName(c.Direction))
		for i, rule := range c.Admin {
			rule.render(b, prefix, ruleSetName(prefix+adminChainName(c.Direction), i), c.Direction, bridge)
		}
		b.WriteString("\t}\n")
	}
	if c.Isolated {
		fmt.Fprintf(b, "\tchain %s {\n", prefix+nsChainName(c.Direction))
		for i, rule := range c.Allow {
			rule.render(b, prefix, ruleSetName(prefix+nsChainName(c.Direction), i), c.Direction, bridge)
		}
		fmt.Fprintf(b, "\t\tcounter name %q drop\n", prefix+c.DefaultCounter)
		b.WriteString("\t}\n")
	}
}

func (r *Rule) render(b *strings.Builder, prefix, setName, direction string, bridge bool) {
	for _, m := range r.matches(setName) {
		var parts []string
		if m.addrSet != "" {
			parts = append(parts, addrFieldText(direction, m.addrs[0].From.Is6())+" @"+m.addrSet)
		} else if len(m.addrs) > 0 {
			prefix, _ := m.addrs[0].prefix()
			parts = append(parts, addrMatchText(direction, prefix, bridge))
		}
		if len(m.ports) > 0 {
			ports := m.ports[0].String()
			if m.portSet != "" {
				ports = "@" + m.portSet
			}
			parts = append(parts, protoName(m.ports[0].Proto)+" dport "+ports)
		}
		if r.Counter != "" {
			parts = append(parts, fmt.Sprintf("counter name %q", prefix+r.Counter))
		}
		parts = append(parts, r.Verdict.String())
		if r.Origin != "" {
			parts = append(parts, fmt.Sprintf("comment %q", truncate(r.Origin, 127)))
		}
		fmt.Fprintf(b, "\t\t%s\n", strings.Join(parts, " "))
	}
}

// addrFieldText renders the peer address of a direction: the source for
// ingress, the destination for egress.
func addrFieldText(direction string, v6 bool) string {
	family, field := "ip", "saddr"
	if v6 {
		family = "ip6"
	}
	if direction == structs.NetworkPolicyDirectionEgress {
		field = "daddr"
	}
	return family + " " + field
}

// addrMatchText renders the match of the peer address with a prefix. A /0
// prefix only matches the address family. In a table of the family bridge
// "meta nfproto" is the bridge itself, and the frame says what it holds.
func addrMatchText(direction string, prefix netip.Prefix, bridge bool) string {
	v6 := prefix.Addr().Is6()
	switch {
	case prefix.Bits() == 0 && bridge && v6:
		return "meta protocol ip6"
	case prefix.Bits() == 0 && bridge:
		return "meta protocol ip"
	case prefix.Bits() == 0 && v6:
		return "meta nfproto ipv6"
	case prefix.Bits() == 0:
		return "meta nfproto ipv4"
	case prefix.IsSingleIP():
		return addrFieldText(direction, v6) + " " + prefix.Addr().String()
	default:
		return addrFieldText(direction, v6) + " " + prefix.String()
	}
}

func truncate(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return s[:n]
}
