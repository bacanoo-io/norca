// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package netpolicy

import (
	"fmt"
	"net/netip"
	"testing"

	"github.com/bacanoo-io/norca/norca/ci"
	"github.com/bacanoo-io/norca/norca/norca/structs"
	"github.com/shoenig/test/must"
)

// specPolicy is the example of the Kubernetes features spec.
func specPolicy() *structs.NetworkPolicy {
	return &structs.NetworkPolicy{
		Name:      "db-only-from-api",
		Namespace: "prod",
		Selector:  map[string]string{"app": "postgres"},
		Ingress: []*structs.NetworkPolicyRule{{
			Peers: []*structs.NetworkPolicyPeer{{Selector: map[string]string{"app": "api"}}},
			Ports: []string{"5432/tcp"},
		}},
		Egress: []*structs.NetworkPolicyRule{{
			Peers: []*structs.NetworkPolicyPeer{{CIDR: []string{"10.20.0.0/16"}}},
			Ports: []string{"443/tcp"},
		}},
		Enforcement: structs.NetworkPolicyEnforcementRequired,
	}
}

func TestCompile_NoRules(t *testing.T) {
	ci.Parallel(t)

	rs, err := Compile(&Input{Namespace: "prod", Rules: &structs.NetworkPolicyAllocRules{}})
	must.NoError(t, err)
	must.Nil(t, rs)
	must.Eq(t, "", rs.String())

	rs, err = Compile(&Input{Namespace: "prod"})
	must.NoError(t, err)
	must.Nil(t, rs)
}

func TestCompile_SpecExample(t *testing.T) {
	ci.Parallel(t)

	in := &Input{
		Namespace: "prod",
		Rules: &structs.NetworkPolicyAllocRules{
			Policies: []*structs.NetworkPolicy{specPolicy()},
			Peers: []*structs.NetworkPolicyPeerAlloc{
				{ID: "api-1", Namespace: "prod", Meta: map[string]string{"app": "api"}, Address: "172.26.64.5"},
				{ID: "api-other-ns", Namespace: "dev", Meta: map[string]string{"app": "api"}, Address: "172.26.64.6"},
				{ID: "web", Namespace: "prod", Meta: map[string]string{"app": "web"}, Address: "172.26.64.7"},
			},
		},
		NodeAddrs: []netip.Addr{netip.MustParseAddr("172.26.64.1")},
	}
	rs, err := Compile(in)
	must.NoError(t, err)
	must.NotNil(t, rs)

	expected := `table inet norca {
	counter ingress_default {
	}
	counter egress_default {
	}
	chain ingress {
		type filter hook input priority filter; policy accept;
		iifname "lo" accept
		ct state established,related accept
		ct state invalid drop
		meta l4proto ipv6-icmp icmpv6 type { nd-router-solicit, nd-router-advert, nd-neighbor-solicit, nd-neighbor-advert } accept
		ip saddr 172.26.64.1 accept
		jump ingress_ns
	}
	chain ingress_ns {
		ip saddr 172.26.64.5 tcp dport 5432 accept comment "prod/db-only-from-api/ingress/0"
		counter name "ingress_default" drop
	}
	chain egress {
		type filter hook output priority filter; policy accept;
		oifname "lo" accept
		ct state established,related accept
		ct state invalid drop
		meta l4proto ipv6-icmp icmpv6 type { nd-router-solicit, nd-router-advert, nd-neighbor-solicit, nd-neighbor-advert } accept
		jump egress_ns
	}
	chain egress_ns {
		ip daddr 10.20.0.0/16 tcp dport 443 accept comment "prod/db-only-from-api/egress/0"
		counter name "egress_default" drop
	}
}
`
	must.Eq(t, expected, rs.String())

	must.Len(t, 2, rs.Counters)
	must.Eq(t, &Counter{Name: "ingress_default", Direction: "ingress", Kind: "default-deny", Policy: "db-only-from-api"}, rs.Counters[0])
}

// Several prefixes or ports are sets, so a rule is one nftables rule for each
// address family and protocol.
func TestCompile_Sets(t *testing.T) {
	ci.Parallel(t)

	p := &structs.NetworkPolicy{Name: "p", Namespace: "prod", Ingress: []*structs.NetworkPolicyRule{{
		Peers: []*structs.NetworkPolicyPeer{{
			CIDR:   []string{"0.0.0.0/0", "fd00::/8"},
			Except: []string{"10.0.0.0/8", "169.254.169.254/32"},
		}},
		Ports: []string{"443/tcp", "80/tcp", "81/tcp", "53/udp"},
	}}}
	rs, err := Compile(&Input{Namespace: "prod", Rules: &structs.NetworkPolicyAllocRules{Policies: []*structs.NetworkPolicy{p}}})
	must.NoError(t, err)
	sets := `	set %[1]singress_ns_0_ipv4 {
		type ipv4_addr
		flags interval
		elements = { 0.0.0.0-9.255.255.255, 11.0.0.0-169.254.169.253, 169.254.169.255-255.255.255.255 }
	}
	set %[1]singress_ns_0_tcp {
		type inet_service
		flags interval
		elements = { 80-81, 443 }
	}
`
	rules := `	chain %[1]singress_ns {
		ip saddr @%[1]singress_ns_0_ipv4 tcp dport @%[1]singress_ns_0_tcp accept comment "prod/p/ingress/0"
		ip saddr @%[1]singress_ns_0_ipv4 udp dport 53 accept comment "prod/p/ingress/0"
		ip6 saddr fd00::/8 tcp dport @%[1]singress_ns_0_tcp accept comment "prod/p/ingress/0"
		ip6 saddr fd00::/8 udp dport 53 accept comment "prod/p/ingress/0"
		counter name "%[1]singress_default" drop
	}
`
	alloc := Alloc{ID: "1234", Addrs: []netip.Addr{netip.MustParseAddr("172.26.64.5")}}
	for prefix, text := range map[string]string{"": rs.String(), "alloc_1234_": rs.NodeString(alloc)} {
		must.StrContains(t, text, fmt.Sprintf(sets, prefix))
		must.StrContains(t, text, fmt.Sprintf(rules, prefix))
	}
}

func TestCompile_EgressOnlyLeavesIngressOpen(t *testing.T) {
	ci.Parallel(t)

	p := specPolicy()
	p.Ingress = nil
	rs, err := Compile(&Input{Namespace: "prod", Rules: &structs.NetworkPolicyAllocRules{Policies: []*structs.NetworkPolicy{p}}})
	must.NoError(t, err)
	must.Nil(t, rs.Ingress)
	must.NotNil(t, rs.Egress)
	must.True(t, rs.Egress.Isolated)
	must.Len(t, 1, rs.Egress.Allow)
}

func TestCompile_UnresolvedPeersStillIsolate(t *testing.T) {
	ci.Parallel(t)

	// No allocation of the node matches the ingress peer: the rule is
	// dropped, but being selected still means default deny.
	rs, err := Compile(&Input{Namespace: "prod", Rules: &structs.NetworkPolicyAllocRules{
		Policies: []*structs.NetworkPolicy{specPolicy()},
	}})
	must.NoError(t, err)
	must.True(t, rs.Ingress.Isolated)
	must.Len(t, 0, rs.Ingress.Allow)
	must.Eq(t, "ingress_default", rs.Ingress.DefaultCounter)
}

func TestCompile_RulesAddUp(t *testing.T) {
	ci.Parallel(t)

	other := &structs.NetworkPolicy{
		Name:      "dns",
		Namespace: "prod",
		Egress: []*structs.NetworkPolicyRule{{
			Peers: []*structs.NetworkPolicyPeer{{CIDR: []string{"10.0.0.53/32", "fd00::53/128"}}},
			Ports: []string{"53/udp", "53/tcp"},
		}},
	}
	rs, err := Compile(&Input{Namespace: "prod", Rules: &structs.NetworkPolicyAllocRules{
		Policies: []*structs.NetworkPolicy{specPolicy(), other},
	}})
	must.NoError(t, err)
	// Policies are evaluated in name order.
	must.Len(t, 2, rs.Egress.Allow)
	must.Eq(t, "prod/db-only-from-api/egress/0", rs.Egress.Allow[0].Origin)
	must.Eq(t, "prod/dns/egress/0", rs.Egress.Allow[1].Origin)
	must.Eq(t, []PortRange{{ProtoTCP, 53, 53}, {ProtoUDP, 53, 53}}, rs.Egress.Allow[1].Ports)
	must.Len(t, 4, rs.Egress.Allow[1].matches("dns"))
	must.Eq(t, "db-only-from-api,dns", rs.Counters[len(rs.Counters)-1].Policy)
}

func TestCompile_DefaultDenyWithoutRules(t *testing.T) {
	ci.Parallel(t)

	p := &structs.NetworkPolicy{
		Name:        "deny-ingress",
		Namespace:   "prod",
		DefaultDeny: []string{structs.NetworkPolicyDirectionIngress},
	}
	rs, err := Compile(&Input{Namespace: "prod", Rules: &structs.NetworkPolicyAllocRules{Policies: []*structs.NetworkPolicy{p}}})
	must.NoError(t, err)
	must.NotNil(t, rs.Ingress)
	must.True(t, rs.Ingress.Isolated)
	must.Nil(t, rs.Egress)
}

func TestCompile_EmptyRuleAllowsAll(t *testing.T) {
	ci.Parallel(t)

	p := &structs.NetworkPolicy{
		Name:      "allow-all",
		Namespace: "prod",
		Ingress:   []*structs.NetworkPolicyRule{{}},
	}
	rs, err := Compile(&Input{Namespace: "prod", Rules: &structs.NetworkPolicyAllocRules{Policies: []*structs.NetworkPolicy{p}}})
	must.NoError(t, err)
	must.Len(t, 1, rs.Ingress.Allow)
	must.Nil(t, rs.Ingress.Allow[0].Addrs)
	must.Nil(t, rs.Ingress.Allow[0].Ports)
	must.StrContains(t, rs.String(), "\t\taccept comment \"prod/allow-all/ingress/0\"\n")
}

func TestCompile_PeerNamespaces(t *testing.T) {
	ci.Parallel(t)

	peers := []*structs.NetworkPolicyPeerAlloc{
		{ID: "a", Namespace: "prod", Meta: map[string]string{"app": "api"}, Address: "10.1.0.1"},
		{ID: "b", Namespace: "dev", Meta: map[string]string{"app": "api"}, Address: "10.1.0.2"},
		{ID: "c", Namespace: "dev", Meta: map[string]string{"app": "web"}, Address: "fd00::3"},
	}
	cases := []struct {
		name string
		peer *structs.NetworkPolicyPeer
		want []string
	}{
		{"same namespace", &structs.NetworkPolicyPeer{Selector: map[string]string{"app": "api"}}, []string{"10.1.0.1"}},
		{"other namespace", &structs.NetworkPolicyPeer{Namespace: "dev"}, []string{"10.1.0.2", "fd00::3"}},
		{"all namespaces", &structs.NetworkPolicyPeer{Namespace: "*", Selector: map[string]string{"app": "api"}}, []string{"10.1.0.1-10.1.0.2"}},
		{"everything in namespace", &structs.NetworkPolicyPeer{}, []string{"10.1.0.1"}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			p := &structs.NetworkPolicy{
				Name: "p", Namespace: "prod",
				Ingress: []*structs.NetworkPolicyRule{{Peers: []*structs.NetworkPolicyPeer{tc.peer}}},
			}
			rs, err := Compile(&Input{Namespace: "prod", Rules: &structs.NetworkPolicyAllocRules{
				Policies: []*structs.NetworkPolicy{p}, Peers: peers,
			}})
			must.NoError(t, err)
			must.Len(t, 1, rs.Ingress.Allow)
			var got []string
			for _, prefix := range rs.Ingress.Allow[0].Addrs {
				got = append(got, prefix.String())
			}
			must.Eq(t, tc.want, got)
		})
	}
}

func TestCompile_PortLabels(t *testing.T) {
	ci.Parallel(t)

	p := &structs.NetworkPolicy{
		Name: "p", Namespace: "prod",
		Ingress: []*structs.NetworkPolicyRule{
			{Ports: []string{"db/tcp", "http", "8000-8100/udp"}},
			{Ports: []string{"missing/tcp"}},
		},
	}
	ports := structs.AllocatedPorts{
		{Label: "db", Value: 25432, To: 5432},
		{Label: "http", Value: 28080},
	}
	rs, err := Compile(&Input{Namespace: "prod", Ports: ports, Rules: &structs.NetworkPolicyAllocRules{
		Policies: []*structs.NetworkPolicy{p},
	}})
	must.NoError(t, err)
	// The rule with only an unknown label cannot match and is left out.
	must.Len(t, 1, rs.Ingress.Allow)
	must.Eq(t, []PortRange{{ProtoTCP, 5432, 5432}, {ProtoTCP, 28080, 28080}, {ProtoUDP, 8000, 8100}}, rs.Ingress.Allow[0].Ports)
	must.StrContains(t, rs.String(), "udp dport 8000-8100 accept")
}

func TestCompile_AdminLayer(t *testing.T) {
	ci.Parallel(t)

	admin := []*structs.AdminNetworkPolicy{
		{
			Name:     "late",
			Priority: 50,
			Egress: []*structs.NetworkPolicyRule{{
				Name:   "rest",
				Action: structs.NetworkPolicyActionPass,
			}},
		},
		{
			Name:     "early",
			Priority: 10,
			Egress: []*structs.NetworkPolicyRule{
				{
					Name:   "metadata",
					Action: structs.NetworkPolicyActionDeny,
					Peers:  []*structs.NetworkPolicyPeer{{CIDR: []string{"169.254.169.254/32"}}},
				},
				{
					Name:   "dns",
					Action: structs.NetworkPolicyActionAllow,
					Peers:  []*structs.NetworkPolicyPeer{{CIDR: []string{"10.0.0.53/32"}}},
					Ports:  []string{"53/udp"},
				},
			},
		},
	}
	rs, err := Compile(&Input{Namespace: "prod", Rules: &structs.NetworkPolicyAllocRules{AdminPolicies: admin}})
	must.NoError(t, err)
	must.Nil(t, rs.Ingress)
	must.NotNil(t, rs.Egress)
	// Admin policies alone do not isolate the direction.
	must.False(t, rs.Egress.Isolated)
	must.Len(t, 3, rs.Egress.Admin)
	must.Eq(t, VerdictDrop, rs.Egress.Admin[0].Verdict)
	must.Eq(t, "egress_admin_0", rs.Egress.Admin[0].Counter)
	must.Eq(t, VerdictAccept, rs.Egress.Admin[1].Verdict)
	must.Eq(t, VerdictReturn, rs.Egress.Admin[2].Verdict)
	must.Eq(t, []*Counter{{Name: "egress_admin_0", Direction: "egress", Kind: "admin", Policy: "early", Rule: "metadata"}}, rs.Counters)

	out := rs.String()
	must.StrContains(t, out, "\t\tjump egress_admin\n")
	must.StrNotContains(t, out, "egress_ns")
	must.StrContains(t, out, `ip daddr 169.254.169.254 counter name "egress_admin_0" drop comment "admin/early/egress/metadata"`)
	must.StrContains(t, out, `return comment "admin/late/egress/rest"`)
}

func TestCompile_AdminDenyBeforeNamespaceAllow(t *testing.T) {
	ci.Parallel(t)

	// A namespace policy allowing everything cannot override an admin deny:
	// the admin chain is jumped to first.
	ns := &structs.NetworkPolicy{Name: "all", Namespace: "prod", Egress: []*structs.NetworkPolicyRule{{}}}
	admin := &structs.AdminNetworkPolicy{
		Name: "deny", Egress: []*structs.NetworkPolicyRule{{
			Action: structs.NetworkPolicyActionDeny,
			Peers:  []*structs.NetworkPolicyPeer{{CIDR: []string{"0.0.0.0/0"}}},
		}},
	}
	rs, err := Compile(&Input{Namespace: "prod", Rules: &structs.NetworkPolicyAllocRules{
		Policies: []*structs.NetworkPolicy{ns}, AdminPolicies: []*structs.AdminNetworkPolicy{admin},
	}})
	must.NoError(t, err)
	out := rs.String()
	must.StrContains(t, out, "\t\tjump egress_admin\n\t\tjump egress_ns\n")
	must.StrContains(t, out, `meta nfproto ipv4 counter name "egress_admin_0" drop`)
}

func TestCompile_PolicyOfOtherNamespaceIgnored(t *testing.T) {
	ci.Parallel(t)

	p := specPolicy()
	p.Namespace = "dev"
	rs, err := Compile(&Input{Namespace: "prod", Rules: &structs.NetworkPolicyAllocRules{Policies: []*structs.NetworkPolicy{p}}})
	must.NoError(t, err)
	must.Nil(t, rs)
}

func TestCompile_Deterministic(t *testing.T) {
	ci.Parallel(t)

	in := &Input{Namespace: "prod", Rules: &structs.NetworkPolicyAllocRules{
		Policies: []*structs.NetworkPolicy{specPolicy()},
		Peers: []*structs.NetworkPolicyPeerAlloc{
			{ID: "b", Namespace: "prod", Meta: map[string]string{"app": "api"}, Address: "172.26.64.9"},
			{ID: "a", Namespace: "prod", Meta: map[string]string{"app": "api"}, Address: "172.26.64.5"},
			{ID: "c", Namespace: "prod", Meta: map[string]string{"app": "api"}, Address: "172.26.64.5"},
		},
	}}
	first, err := Compile(in)
	must.NoError(t, err)
	in.Rules.Peers[0], in.Rules.Peers[1] = in.Rules.Peers[1], in.Rules.Peers[0]
	second, err := Compile(in)
	must.NoError(t, err)
	must.Eq(t, first.String(), second.String())
	// Duplicate addresses are merged.
	must.Len(t, 2, first.Ingress.Allow[0].Addrs)
}

func TestCompile_CIDRExcept(t *testing.T) {
	ci.Parallel(t)

	compile := func(peer *structs.NetworkPolicyPeer) *Ruleset {
		p := &structs.NetworkPolicy{
			Name:      "ext",
			Namespace: "prod",
			Egress:    []*structs.NetworkPolicyRule{{Peers: []*structs.NetworkPolicyPeer{peer}}},
		}
		rs, err := Compile(&Input{Namespace: "prod", Rules: &structs.NetworkPolicyAllocRules{Policies: []*structs.NetworkPolicy{p}}})
		must.NoError(t, err)
		return rs
	}
	prefixes := func(rs *Ruleset) []string {
		var out []string
		for _, p := range rs.Egress.Allow[0].Addrs {
			out = append(out, p.String())
		}
		return out
	}

	// an except prefix inside the block: the rest of the block
	rs := compile(&structs.NetworkPolicyPeer{CIDR: []string{"10.0.0.0/8"}, Except: []string{"10.1.0.0/16"}})
	got := prefixes(rs)
	must.Eq(t, []string{"10.0.0.0/16", "10.2.0.0-10.255.255.255"}, got)
	covered := func(addr string) bool {
		a := netip.MustParseAddr(addr)
		for _, p := range rs.Egress.Allow[0].Addrs {
			if p.From.Compare(a) <= 0 && a.Compare(p.To) <= 0 {
				return true
			}
		}
		return false
	}
	must.True(t, covered("10.0.255.255"))
	must.True(t, covered("10.2.0.0"))
	must.True(t, covered("10.255.255.255"))
	must.False(t, covered("10.1.0.0"))
	must.False(t, covered("10.1.200.3"))
	must.False(t, covered("10.1.255.255"))
	must.False(t, covered("11.0.0.1"))

	// the classic: everything but the private ranges and metadata
	rs = compile(&structs.NetworkPolicyPeer{
		CIDR:   []string{"0.0.0.0/0"},
		Except: []string{"10.0.0.0/8", "172.16.0.0/12", "192.168.0.0/16", "169.254.169.254/32"},
	})
	covered = func(addr string) bool {
		a := netip.MustParseAddr(addr)
		for _, p := range rs.Egress.Allow[0].Addrs {
			if p.From.Compare(a) <= 0 && a.Compare(p.To) <= 0 {
				return true
			}
		}
		return false
	}
	must.True(t, covered("8.8.8.8"))
	must.True(t, covered("169.254.169.253"))
	must.True(t, covered("172.32.0.1"))
	must.False(t, covered("169.254.169.254"))
	must.False(t, covered("172.20.1.1"))
	must.False(t, covered("192.168.1.1"))
	must.False(t, covered("10.9.9.9"))

	// an except prefix of another family or outside the block changes nothing
	rs = compile(&structs.NetworkPolicyPeer{CIDR: []string{"10.0.0.0/8"}, Except: []string{"fd00::/8", "11.0.0.0/8"}})
	must.Eq(t, []string{"10.0.0.0/8"}, prefixes(rs))

	// IPv6
	rs = compile(&structs.NetworkPolicyPeer{CIDR: []string{"fd00::/8"}, Except: []string{"fd00:1::/32"}})
	covered = func(addr string) bool {
		a := netip.MustParseAddr(addr)
		for _, p := range rs.Egress.Allow[0].Addrs {
			if p.From.Compare(a) <= 0 && a.Compare(p.To) <= 0 {
				return true
			}
		}
		return false
	}
	must.True(t, covered("fd00::1"))
	must.False(t, covered("fd00:1::5"))
	must.True(t, covered("fd00:2::5"))

	// excepting the whole block leaves the rule without a match: the
	// direction stays isolated but nothing is allowed
	rs = compile(&structs.NetworkPolicyPeer{CIDR: []string{"10.0.0.0/8"}, Except: []string{"10.0.0.0/8"}})
	must.True(t, rs.Egress.Isolated)
	must.Len(t, 0, rs.Egress.Allow)

	// the rendered rules never contain the excepted address space
	rs = compile(&structs.NetworkPolicyPeer{CIDR: []string{"10.0.0.0/30"}, Except: []string{"10.0.0.1/32"}})
	must.Eq(t, []string{"10.0.0.0", "10.0.0.2/31"}, prefixes(rs))
}

// everyRule is an input whose rule set has every form of a rule: both layers and
// directions, sets, single addresses and ports, a whole address family, and any
// peer and port.
func everyRule() *Input {
	ingress := []*structs.NetworkPolicyRule{
		{Name: "many", Ports: []string{"web", "443/tcp", "53/udp"}, Peers: []*structs.NetworkPolicyPeer{{
			CIDR: []string{"10.0.0.0/8", "192.168.1.1/32", "fd00::/64", "fd01::/64"}, Except: []string{"10.1.0.0/16"}}}},
		{Ports: []string{"9000-9010/sctp"}, Peers: []*structs.NetworkPolicyPeer{{CIDR: []string{"0.0.0.0/0", "::/0"}}}},
	}
	egress := []*structs.NetworkPolicyRule{
		{Name: "db", Ports: []string{"5432/tcp"}, Peers: []*structs.NetworkPolicyPeer{{CIDR: []string{"10.20.0.0/16", "fd02::7/128"}}}},
		{Name: "dns", Ports: []string{"53/udp", "53/tcp"}, Peers: []*structs.NetworkPolicyPeer{{CIDR: []string{"0.0.0.0/0"}}}},
	}
	admin := func(name, cidr string) []*structs.NetworkPolicyRule {
		peers := []*structs.NetworkPolicyPeer{{CIDR: []string{cidr}}}
		return []*structs.NetworkPolicyRule{
			{Name: name, Action: structs.NetworkPolicyActionAllow, Peers: peers, Ports: []string{"22/tcp"}},
			{Name: "no-" + name, Action: structs.NetworkPolicyActionDeny, Peers: peers},
			{Action: structs.NetworkPolicyActionPass},
		}
	}
	return &Input{
		Namespace: "prod",
		Rules: &structs.NetworkPolicyAllocRules{
			Policies:      []*structs.NetworkPolicy{{Name: "app", Namespace: "prod", Ingress: ingress, Egress: egress}},
			AdminPolicies: []*structs.AdminNetworkPolicy{{Name: "ops", Ingress: admin("office", "10.9.0.0/24"), Egress: admin("metadata", "169.254.169.254/32")}},
		},
		Ports:     structs.AllocatedPorts{{Label: "web", Value: 25003, To: 8080}},
		NodeAddrs: []netip.Addr{netip.MustParseAddr("172.26.64.1"), netip.MustParseAddr("fd99::1")},
	}
}

// The rule set of an allocation without a VM. It is in every cluster, so a change
// for VMs must not touch one byte of it.
func TestCompile_NoVMAsBefore(t *testing.T) {
	ci.Parallel(t)

	rs, err := Compile(everyRule())
	must.NoError(t, err)
	alloc := Alloc{ID: "11111111-aaaa", Addrs: []netip.Addr{netip.MustParseAddr("172.26.64.2"), netip.MustParseAddr("fd99::2")}}
	must.Eq(t, `table inet norca {
	counter ingress_admin_0 {
	}
	counter ingress_default {
	}
	counter egress_admin_2 {
	}
	counter egress_default {
	}
	set ingress_ns_0_ipv4 {
		type ipv4_addr
		flags interval
		elements = { 10.0.0.0/16, 10.2.0.0-10.255.255.255, 192.168.1.1 }
	}
	set ingress_ns_0_tcp {
		type inet_service
		flags interval
		elements = { 443, 8080 }
	}
	set ingress_ns_0_ipv6 {
		type ipv6_addr
		flags interval
		elements = { fd00::/64, fd01::/64 }
	}
	chain ingress {
		type filter hook input priority filter; policy accept;
		iifname "lo" accept
		ct state established,related accept
		ct state invalid drop
		meta l4proto ipv6-icmp icmpv6 type { nd-router-solicit, nd-router-advert, nd-neighbor-solicit, nd-neighbor-advert } accept
		ip saddr 172.26.64.1 accept
		ip6 saddr fd99::1 accept
		jump ingress_admin
		jump ingress_ns
	}
	chain ingress_admin {
		ip saddr 10.9.0.0/24 tcp dport 22 accept comment "admin/ops/ingress/office"
		ip saddr 10.9.0.0/24 counter name "ingress_admin_0" drop comment "admin/ops/ingress/no-office"
		return comment "admin/ops/ingress/2"
	}
	chain ingress_ns {
		ip saddr @ingress_ns_0_ipv4 tcp dport @ingress_ns_0_tcp accept comment "prod/app/ingress/many"
		ip saddr @ingress_ns_0_ipv4 udp dport 53 accept comment "prod/app/ingress/many"
		ip6 saddr @ingress_ns_0_ipv6 tcp dport @ingress_ns_0_tcp accept comment "prod/app/ingress/many"
		ip6 saddr @ingress_ns_0_ipv6 udp dport 53 accept comment "prod/app/ingress/many"
		meta nfproto ipv4 sctp dport 9000-9010 accept comment "prod/app/ingress/1"
		meta nfproto ipv6 sctp dport 9000-9010 accept comment "prod/app/ingress/1"
		counter name "ingress_default" drop
	}
	chain egress {
		type filter hook output priority filter; policy accept;
		oifname "lo" accept
		ct state established,related accept
		ct state invalid drop
		meta l4proto ipv6-icmp icmpv6 type { nd-router-solicit, nd-router-advert, nd-neighbor-solicit, nd-neighbor-advert } accept
		jump egress_admin
		jump egress_ns
	}
	chain egress_admin {
		ip daddr 169.254.169.254 tcp dport 22 accept comment "admin/ops/egress/metadata"
		ip daddr 169.254.169.254 counter name "egress_admin_2" drop comment "admin/ops/egress/no-metadata"
		return comment "admin/ops/egress/2"
	}
	chain egress_ns {
		ip daddr 10.20.0.0/16 tcp dport 5432 accept comment "prod/app/egress/db"
		ip6 daddr fd02::7 tcp dport 5432 accept comment "prod/app/egress/db"
		meta nfproto ipv4 tcp dport 53 accept comment "prod/app/egress/dns"
		meta nfproto ipv4 udp dport 53 accept comment "prod/app/egress/dns"
		counter name "egress_default" drop
	}
}
table inet norca_client {
	map ingress_v4 {
		type ipv4_addr : verdict
		elements = { 172.26.64.2 : jump alloc_11111111-aaaa_ingress }
	}
	map ingress_v6 {
		type ipv6_addr : verdict
		elements = { fd99::2 : jump alloc_11111111-aaaa_ingress }
	}
	counter alloc_11111111-aaaa_ingress_admin_0 {
	}
	counter alloc_11111111-aaaa_ingress_default {
	}
	set alloc_11111111-aaaa_ingress_ns_0_ipv4 {
		type ipv4_addr
		flags interval
		elements = { 10.0.0.0/16, 10.2.0.0-10.255.255.255, 192.168.1.1 }
	}
	set alloc_11111111-aaaa_ingress_ns_0_tcp {
		type inet_service
		flags interval
		elements = { 443, 8080 }
	}
	set alloc_11111111-aaaa_ingress_ns_0_ipv6 {
		type ipv6_addr
		flags interval
		elements = { fd00::/64, fd01::/64 }
	}
	chain alloc_11111111-aaaa_ingress {
		ip saddr 172.26.64.2 accept
		ip6 saddr fd99::2 accept
		jump alloc_11111111-aaaa_ingress_admin
		jump alloc_11111111-aaaa_ingress_ns
	}
	chain alloc_11111111-aaaa_ingress_admin {
		ip saddr 10.9.0.0/24 tcp dport 22 accept comment "admin/ops/ingress/office"
		ip saddr 10.9.0.0/24 counter name "alloc_11111111-aaaa_ingress_admin_0" drop comment "admin/ops/ingress/no-office"
		return comment "admin/ops/ingress/2"
	}
	chain alloc_11111111-aaaa_ingress_ns {
		ip saddr @alloc_11111111-aaaa_ingress_ns_0_ipv4 tcp dport @alloc_11111111-aaaa_ingress_ns_0_tcp accept comment "prod/app/ingress/many"
		ip saddr @alloc_11111111-aaaa_ingress_ns_0_ipv4 udp dport 53 accept comment "prod/app/ingress/many"
		ip6 saddr @alloc_11111111-aaaa_ingress_ns_0_ipv6 tcp dport @alloc_11111111-aaaa_ingress_ns_0_tcp accept comment "prod/app/ingress/many"
		ip6 saddr @alloc_11111111-aaaa_ingress_ns_0_ipv6 udp dport 53 accept comment "prod/app/ingress/many"
		meta nfproto ipv4 sctp dport 9000-9010 accept comment "prod/app/ingress/1"
		meta nfproto ipv6 sctp dport 9000-9010 accept comment "prod/app/ingress/1"
		counter name "alloc_11111111-aaaa_ingress_default" drop
	}
}
`, rs.String()+rs.NodeString(alloc)+rs.ForwardString(alloc))
}

// vmInput is an input with a layer of the administrator, a set, and a rule for a
// whole address family.
func vmInput(forward Forward) *Input {
	return &Input{
		Namespace: "prod",
		Rules: &structs.NetworkPolicyAllocRules{
			Policies: []*structs.NetworkPolicy{{
				Name: "app", Namespace: "prod",
				Ingress: []*structs.NetworkPolicyRule{{
					Peers: []*structs.NetworkPolicyPeer{{CIDR: []string{"10.0.0.0/8"}}},
					Ports: []string{"web", "443/tcp"},
				}},
				Egress: []*structs.NetworkPolicyRule{{
					Peers: []*structs.NetworkPolicyPeer{{CIDR: []string{"0.0.0.0/0", "::/0"}}},
					Ports: []string{"53/udp"},
				}},
			}},
			AdminPolicies: []*structs.AdminNetworkPolicy{{
				Name: "ops",
				Egress: []*structs.NetworkPolicyRule{{
					Name: "metadata", Action: structs.NetworkPolicyActionDeny,
					Peers: []*structs.NetworkPolicyPeer{{CIDR: []string{"169.254.169.254/32"}}},
				}},
			}},
		},
		Ports:     structs.AllocatedPorts{{Label: "web", Value: 25003, To: 8080}},
		NodeAddrs: []netip.Addr{netip.MustParseAddr("172.26.64.1")},
		Forward:   forward,
	}
}

var vmAlloc = Alloc{ID: "11111111-aaaa", AllocInterface: "eth0"}

// The guest has a private address that the namespace translates, so its traffic
// is routed there. The chains of the layers are those of the table itself.
func TestCompile_ForwardRouted(t *testing.T) {
	ci.Parallel(t)

	rs, err := Compile(vmInput(ForwardRouted))
	must.NoError(t, err)
	must.Eq(t, `table inet norca {
	chain vm_ingress {
		ct state established,related accept
		ct state invalid drop
		ip saddr 172.26.64.1 accept
		jump ingress_ns
		accept
	}
	chain vm_egress {
		ct state established,related accept
		ct state invalid drop
		jump egress_admin
		jump egress_ns
		accept
	}
	chain vm_forward {
		type filter hook forward priority filter; policy drop;
		iifname "vm0" oifname "vm0" accept
		iifname "vm0" oifname "eth0" goto vm_egress
		iifname "eth0" oifname "vm0" goto vm_ingress
	}
}
`, rs.ForwardString(vmAlloc))
}

// A bridge in the namespace joins the card of the guest with that of the
// allocation. Its frames pass below the family inet, so the whole rule set is in
// a table of the family bridge too. There "meta nfproto" is never ipv4 or ipv6.
func TestCompile_ForwardBridged(t *testing.T) {
	ci.Parallel(t)

	rs, err := Compile(vmInput(ForwardBridged))
	must.NoError(t, err)
	must.Eq(t, `table bridge norca {
	counter ingress_default {
	}
	counter egress_admin_1 {
	}
	counter egress_default {
	}
	set ingress_ns_0_tcp {
		type inet_service
		flags interval
		elements = { 443, 8080 }
	}
	chain vm_ingress {
		ct state established,related accept
		ct state invalid drop
		meta l4proto ipv6-icmp icmpv6 type { nd-router-solicit, nd-router-advert, nd-neighbor-solicit, nd-neighbor-advert } accept
		ip saddr 172.26.64.1 accept
		jump ingress_ns
		accept
	}
	chain ingress_ns {
		ip saddr 10.0.0.0/8 tcp dport @ingress_ns_0_tcp accept comment "prod/app/ingress/0"
		counter name "ingress_default" drop
	}
	chain vm_egress {
		ct state established,related accept
		ct state invalid drop
		meta l4proto ipv6-icmp icmpv6 type { nd-router-solicit, nd-router-advert, nd-neighbor-solicit, nd-neighbor-advert } accept
		jump egress_admin
		jump egress_ns
		accept
	}
	chain egress_admin {
		ip daddr 169.254.169.254 counter name "egress_admin_1" drop comment "admin/ops/egress/metadata"
	}
	chain egress_ns {
		meta protocol ip udp dport 53 accept comment "prod/app/egress/0"
		meta protocol ip6 udp dport 53 accept comment "prod/app/egress/0"
		counter name "egress_default" drop
	}
	chain vm_forward {
		type filter hook forward priority filter; policy drop;
		ether type { arp, 0x8035 } accept
		iifname "vm0" oifname "eth0" goto vm_egress
		iifname "eth0" oifname "vm0" goto vm_ingress
	}
}
`, rs.ForwardString(vmAlloc))
}

// The hook forward decides both directions, so the one that no policy restricts
// has to be let through there.
func TestCompile_ForwardUnrestrictedDirection(t *testing.T) {
	ci.Parallel(t)

	for _, forward := range []Forward{ForwardRouted, ForwardBridged} {
		in := vmInput(forward)
		in.Rules.Policies[0].Ingress = nil
		rs, err := Compile(in)
		must.NoError(t, err)
		out := rs.ForwardString(vmAlloc)
		must.StrContains(t, out, "\t\tiifname \"eth0\" oifname \"vm0\" accept\n")
		must.StrContains(t, out, "\t\tiifname \"vm0\" oifname \"eth0\" goto vm_egress\n")
		must.StrNotContains(t, out, "ingress")

		in = vmInput(forward)
		in.Rules.Policies[0].Egress, in.Rules.AdminPolicies = nil, nil
		rs, err = Compile(in)
		must.NoError(t, err)
		out = rs.ForwardString(vmAlloc)
		must.StrContains(t, out, "\t\tiifname \"vm0\" oifname \"eth0\" accept\n")
		must.StrContains(t, out, "\t\tiifname \"eth0\" oifname \"vm0\" goto vm_ingress\n")
		must.StrNotContains(t, out, "egress")
	}
}

// What is in the table for the tasks of the namespace and in that of the node is
// the same with a VM as without one.
func TestCompile_ForwardIsAnAddition(t *testing.T) {
	ci.Parallel(t)

	without, err := Compile(vmInput(ForwardNone))
	must.NoError(t, err)
	must.Eq(t, "", without.ForwardString(vmAlloc))
	for _, forward := range []Forward{ForwardRouted, ForwardBridged} {
		with, err := Compile(vmInput(forward))
		must.NoError(t, err)
		must.Eq(t, without.String(), with.String())
		must.Eq(t, without.NodeString(vmAlloc), with.NodeString(vmAlloc))

		none, err := Compile(&Input{Namespace: "prod", Rules: &structs.NetworkPolicyAllocRules{}, Forward: forward})
		must.NoError(t, err)
		must.Eq(t, "", none.ForwardString(vmAlloc))
	}
}
