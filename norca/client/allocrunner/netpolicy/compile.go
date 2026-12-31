// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

// Package netpolicy compiles the network policies selecting an allocation
// into an nftables rule set description and applies it in the network
// namespace of the allocation.
//
// Compile is a pure function, so the semantics of network policies can be
// tested without root; only Firewall (Linux) touches the kernel.
//
// The rule set lives in the table "inet norca" of the allocation network
// namespace and has one base chain per restricted direction (hook input for
// ingress, hook output for egress):
//
//	chain ingress {
//	  type filter hook input priority 0; policy accept;
//	  iifname "lo" accept                      # loopback
//	  ct state established,related accept     # stateful filtering
//	  ct state invalid drop
//	  icmpv6 type { nd-* } accept              # IPv6 neighbor discovery
//	  ip saddr <node> accept                   # the node itself (ingress)
//	  jump ingress_admin                       # admin layer, if any
//	  jump ingress_ns                          # namespace layer, if isolated
//	}
//
// The admin chain holds the admin rules in priority order: allow accepts,
// deny counts and drops, pass returns to the base chain, which then
// evaluates the namespace layer. The namespace chain accepts the traffic the
// rules of the namespace policies allow and counts and drops the rest.
//
// The size of a policy decides the size of its sets, not the number of rules:
// a rule of a policy is one nftables rule for each address family and protocol
// that it names. Several address or port ranges are a named interval set
// (<chain>_<number of the rule>_ipv4, _ipv6, _tcp, _udp or _sctp), a single one
// is in the rule itself.
//
// The two layers of the ingress are also in the table "inet norca_client" of
// the network namespace of the node, for the connections that the node forwards
// to the allocation. The node may masquerade them after its forward hook, and then
// they arrive with the address of the node, which the base chain accepts:
//
//	map ingress_v4 { type ipv4_addr : verdict; elements = { <address> : jump alloc_<id>_ingress } }
//	chain forward {
//	  type filter hook forward priority 0; policy accept;
//	  ct state new ip daddr vmap @ingress_v4  # the same for IPv6
//	}
//	chain alloc_<id>_ingress {
//	  ip saddr <address> accept                # the allocation itself
//	  jump alloc_<id>_ingress_admin            # as above
//	  jump alloc_<id>_ingress_ns
//	}
//
// The namespace of a VM only forwards the traffic of the guest, between the card
// of the VM (VMInterface) and that of the allocation (Alloc.AllocInterface). It
// passes neither the hook input nor the hook output there, so the rule set of a VM
// has the same layers in the hook forward too (Forward). Where the namespace
// routes:
//
//	chain vm_forward {
//	  type filter hook forward priority filter; policy drop;
//	  iifname "vm0" oifname "vm0" accept       # the VM at the address of its allocation
//	  iifname "vm0" oifname "eth0" goto vm_egress
//	  iifname "eth0" oifname "vm0" goto vm_ingress
//	}
//
// vm_egress and vm_ingress are the base chains from above as chains without a
// hook: what has a hook cannot be the target of a jump. They end with "accept",
// the policy of the base chains: the admin layer alone does not decide all the
// traffic, and the policy of vm_forward would drop the rest. A direction without
// restrictions has "accept" in place of the goto. Where a bridge joins the two
// cards, the frames pass below the family inet. Then this is in the table
// "bridge norca", with a second copy of the layers, their sets and counters.
package netpolicy

import (
	"fmt"
	"net/netip"
	"slices"
	"sort"
	"strings"

	"github.com/bacanoo-io/norca/norca/norca/structs"
)

const (
	// TableName is the name of the inet table holding the rule set.
	TableName = "norca"

	// NodeTableName is the name of the inet table in the network namespace of
	// the node. It is not TableName: norca-deployer loads the firewall of the
	// node into a table "norca", which it replaces as a whole.
	NodeTableName = "norca_client"

	// Protocol numbers.
	ProtoTCP    uint8 = 6
	ProtoUDP    uint8 = 17
	ProtoSCTP   uint8 = 132
	ProtoICMPv6 uint8 = 58

	// VMInterface is the card of a VM in the network namespace of its
	// allocation.
	VMInterface = "vm0"
)

// Forward says how the traffic of a VM passes the network namespace of its
// allocation.
type Forward int

const (
	// ForwardNone is an allocation without a VM: all of its traffic begins or
	// ends in the namespace.
	ForwardNone Forward = iota

	// ForwardRouted is a VM with a private address, which the namespace
	// translates.
	ForwardRouted

	// ForwardBridged is a VM whose card a bridge in the namespace joins with the
	// one of the allocation.
	ForwardBridged
)

// Verdict is the verdict of a rule.
type Verdict int

const (
	VerdictAccept Verdict = iota
	VerdictDrop
	// VerdictReturn ends the admin layer ("pass").
	VerdictReturn
)

func (v Verdict) String() string {
	switch v {
	case VerdictAccept:
		return "accept"
	case VerdictDrop:
		return "drop"
	default:
		return "return"
	}
}

// Input is the input of Compile.
type Input struct {
	// Namespace of the allocation.
	Namespace string

	// Rules is the effective rule set from the servers.
	Rules *structs.NetworkPolicyAllocRules

	// Ports are the allocated ports of the allocation, used to resolve the
	// port labels of ingress rules.
	Ports structs.AllocatedPorts

	// NodeAddrs are the addresses the node itself uses towards the
	// allocation (e.g. the bridge gateway). Ingress from them is always
	// allowed so the client can run health checks.
	NodeAddrs []netip.Addr

	// Forward says how the namespace forwards the traffic of a VM.
	Forward Forward
}

// Ruleset is the compiled rule set of an allocation. A nil Ruleset means no
// restriction: the table must not exist.
type Ruleset struct {
	// Ingress and Egress are nil for unrestricted directions.
	Ingress *Chain
	Egress  *Chain

	// Counters are the drop counters of the rule set.
	Counters []*Counter

	// Forward is that of the input.
	Forward Forward
}

// Chain is the compiled rules of a direction.
type Chain struct {
	Direction string

	// NodeAddrs are always allowed (ingress only).
	NodeAddrs []netip.Addr

	// Admin is the admin layer in evaluation order.
	Admin []*Rule

	// Isolated is set when namespace policies isolate the direction: only
	// the Allow rules are accepted, the rest is dropped and counted by
	// DefaultCounter.
	Isolated       bool
	Allow          []*Rule
	DefaultCounter string
}

// Rule is a compiled rule. It matches traffic whose peer address is in one
// of the address ranges (any address if Addrs is nil) and whose destination
// port is in one of the port ranges (any port and protocol if Ports is
// nil). The ranges are sorted, and no two overlap or touch.
type Rule struct {
	Verdict Verdict
	Counter string
	Addrs   []AddrRange
	Ports   []PortRange

	// Origin describes the policy and rule the rule comes from.
	Origin string
}

// Counter is a named drop counter.
type Counter struct {
	Name      string
	Direction string

	// Kind is "admin" for admin deny rules and "default-deny" for the
	// default deny of the namespace layer.
	Kind string

	// Policy is the admin policy name, or the names of the namespace
	// policies isolating the direction (comma separated).
	Policy string

	// Rule is the rule name (or index) of admin deny rules.
	Rule string
}

// Empty reports whether the rule set has no restriction.
func (r *Ruleset) Empty() bool {
	return r == nil || (r.Ingress == nil && r.Egress == nil)
}

// Compile compiles the effective rules of an allocation. It returns nil if
// no policy restricts the traffic of the allocation.
func Compile(in *Input) (*Ruleset, error) {
	if in == nil || in.Rules.Empty() {
		return nil, nil
	}
	rs := &Ruleset{Forward: in.Forward}
	var err error
	if rs.Ingress, err = compileDirection(in, rs, structs.NetworkPolicyDirectionIngress); err != nil {
		return nil, err
	}
	if rs.Egress, err = compileDirection(in, rs, structs.NetworkPolicyDirectionEgress); err != nil {
		return nil, err
	}
	if rs.Empty() {
		return nil, nil
	}
	return rs, nil
}

func compileDirection(in *Input, rs *Ruleset, direction string) (*Chain, error) {
	chain := &Chain{Direction: direction}

	admin := slices.Clone(in.Rules.AdminPolicies)
	structs.SortAdminNetworkPolicies(admin)
	for _, policy := range admin {
		for i, rule := range policy.Rules(direction) {
			if rule == nil {
				continue
			}
			ruleName := rule.Name
			if ruleName == "" {
				ruleName = fmt.Sprint(i)
			}
			compiled, ok, err := compileRule(in, "", direction, rule)
			if err != nil {
				return nil, fmt.Errorf("admin network policy %q: %w", policy.Name, err)
			}
			if !ok {
				continue
			}
			compiled.Origin = fmt.Sprintf("admin/%s/%s/%s", policy.Name, direction, ruleName)
			switch rule.Action {
			case structs.NetworkPolicyActionAllow:
				compiled.Verdict = VerdictAccept
			case structs.NetworkPolicyActionDeny:
				compiled.Verdict = VerdictDrop
				compiled.Counter = fmt.Sprintf("%s_admin_%d", direction, len(rs.Counters))
				rs.Counters = append(rs.Counters, &Counter{
					Name:      compiled.Counter,
					Direction: direction,
					Kind:      "admin",
					Policy:    policy.Name,
					Rule:      ruleName,
				})
			case structs.NetworkPolicyActionPass:
				compiled.Verdict = VerdictReturn
			default:
				return nil, fmt.Errorf("admin network policy %q: invalid action %q", policy.Name, rule.Action)
			}
			chain.Admin = append(chain.Admin, compiled)
		}
	}

	policies := slices.Clone(in.Rules.Policies)
	sort.Slice(policies, func(i, j int) bool { return policies[i].Name < policies[j].Name })
	var isolating []string
	for _, policy := range policies {
		if policy.Namespace != in.Namespace || !policy.Isolates(direction) {
			continue
		}
		isolating = append(isolating, policy.Name)
		for i, rule := range policy.Rules(direction) {
			if rule == nil {
				continue
			}
			compiled, ok, err := compileRule(in, policy.Namespace, direction, rule)
			if err != nil {
				return nil, fmt.Errorf("network policy %q: %w", policy.Name, err)
			}
			if !ok {
				continue
			}
			ruleName := rule.Name
			if ruleName == "" {
				ruleName = fmt.Sprint(i)
			}
			compiled.Verdict = VerdictAccept
			compiled.Origin = fmt.Sprintf("%s/%s/%s/%s", policy.Namespace, policy.Name, direction, ruleName)
			chain.Allow = append(chain.Allow, compiled)
		}
	}
	if len(isolating) > 0 {
		chain.Isolated = true
		chain.DefaultCounter = direction + "_default"
		rs.Counters = append(rs.Counters, &Counter{
			Name:      chain.DefaultCounter,
			Direction: direction,
			Kind:      "default-deny",
			Policy:    strings.Join(isolating, ","),
		})
	}

	if len(chain.Admin) == 0 && !chain.Isolated {
		return nil, nil
	}
	if direction == structs.NetworkPolicyDirectionIngress {
		chain.NodeAddrs = slices.Clone(in.NodeAddrs)
	}
	return chain, nil
}

// compileRule compiles the peers and ports of a rule. It returns false if
// the rule cannot match anything, e.g. because its allocation peers select
// no allocation of the node or its port labels do not exist.
func compileRule(in *Input, policyNamespace, direction string, rule *structs.NetworkPolicyRule) (*Rule, bool, error) {
	out := &Rule{}

	if len(rule.Peers) > 0 {
		out.Addrs = []AddrRange{}
		for _, peer := range rule.Peers {
			if peer == nil {
				continue
			}
			if len(peer.CIDR) > 0 {
				var blocks, excepts []AddrRange
				for _, cidr := range peer.CIDR {
					prefix, err := netip.ParsePrefix(cidr)
					if err != nil {
						return nil, false, fmt.Errorf("invalid CIDR %q: %w", cidr, err)
					}
					blocks = append(blocks, prefixRange(prefix))
				}
				for _, ex := range peer.Except {
					prefix, err := netip.ParsePrefix(ex)
					if err != nil {
						return nil, false, fmt.Errorf("invalid except prefix %q: %w", ex, err)
					}
					excepts = append(excepts, prefixRange(prefix))
				}
				out.Addrs = append(out.Addrs, subtractAddrs(mergeAddrs(blocks), mergeAddrs(excepts))...)
				continue
			}
			for _, alloc := range in.Rules.Peers {
				if !peer.Matches(policyNamespace, alloc.Namespace, alloc.Meta) {
					continue
				}
				addr, err := netip.ParseAddr(alloc.Address)
				if err != nil {
					continue
				}
				addr = addr.Unmap()
				out.Addrs = append(out.Addrs, AddrRange{From: addr, To: addr})
			}
		}
		out.Addrs = mergeAddrs(out.Addrs)
		if len(out.Addrs) == 0 {
			return nil, false, nil
		}
	}

	if len(rule.Ports) > 0 {
		out.Ports = []PortRange{}
		for _, spec := range rule.Ports {
			port, err := structs.ParseNetworkPolicyPort(spec)
			if err != nil {
				return nil, false, err
			}
			proto := protoNumber(port.Protocol)
			if port.Label == "" {
				out.Ports = append(out.Ports, PortRange{Proto: proto, From: port.From, To: port.To})
				continue
			}
			if direction != structs.NetworkPolicyDirectionIngress {
				return nil, false, fmt.Errorf("port label %q in an egress rule", port.Label)
			}
			if mapping, ok := in.Ports.Get(port.Label); ok {
				to := mapping.To
				if to < 1 {
					to = mapping.Value
				}
				if to > 0 && to <= 65535 {
					out.Ports = append(out.Ports, PortRange{Proto: proto, From: uint16(to), To: uint16(to)})
				}
			}
		}
		out.Ports = mergePorts(out.Ports)
		if len(out.Ports) == 0 {
			return nil, false, nil
		}
	}
	return out, true, nil
}

func protoNumber(proto string) uint8 {
	switch proto {
	case "udp":
		return ProtoUDP
	case "sctp":
		return ProtoSCTP
	default:
		return ProtoTCP
	}
}

func protoName(proto uint8) string {
	switch proto {
	case ProtoUDP:
		return "udp"
	case ProtoSCTP:
		return "sctp"
	default:
		return "tcp"
	}
}
