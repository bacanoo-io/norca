// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package netpolicy

import (
	"net/netip"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/bacanoo-io/norca/norca/ci"
	"github.com/bacanoo-io/norca/norca/norca/structs"
	"github.com/shoenig/test/must"
)

// packet is what the rules can see of a packet.
type packet struct {
	from, to  string // interfaces, empty for a process of the namespace
	state     string // of its connection
	src, dst  netip.Addr
	proto     string
	port      uint16
	discovery bool // neighbor discovery of IPv6
}

// ruleText is a table in the text of nft, of the parts that this package renders.
type ruleText struct {
	family string
	chains map[string][]string
	sets   map[string][]string
}

// parseRules reads the tables of a family.
func parseRules(text, family string) *ruleText {
	r := &ruleText{family: family, chains: make(map[string][]string), sets: make(map[string][]string)}
	mine, chain, set := false, "", ""
	for line := range strings.Lines(text) {
		words := strings.Fields(line)
		switch {
		case words[0] == "table":
			mine = words[1] == family
		case words[0] == "}":
			chain, set = "", ""
		case !mine:
		case words[0] == "chain":
			chain = words[1]
			r.chains[chain] = []string{}
		case words[0] == "set":
			set = words[1]
		case chain != "":
			r.chains[chain] = append(r.chains[chain], strings.TrimSpace(line))
		case set != "" && words[0] == "elements":
			r.sets[set] = strings.Split(strings.Join(words[3:len(words)-1], ""), ",")
		}
	}
	return r
}

// decide returns the verdict of a chain and the counter that counted the packet.
// The verdict is empty if the chain ends without one.
func (r *ruleText) decide(t *testing.T, chain string, p packet) (verdict, counter string) {
	t.Helper()
	rules, ok := r.chains[chain]
	if !ok {
		t.Fatalf("no chain %q", chain)
	}
	policy := ""
	for _, rule := range rules {
		if _, after, ok := strings.Cut(rule, "; policy "); ok {
			policy = strings.TrimSuffix(after, ";")
			continue
		}
		verdict, counter, target := r.apply(t, rule, p)
		switch verdict {
		case "accept", "drop":
			return verdict, counter
		case "return":
			return policy, ""
		case "jump", "goto":
			if v, c := r.decide(t, target, p); v != "" {
				return v, c
			} else if verdict == "goto" {
				return policy, "" // it does not come back
			}
		}
	}
	return policy, ""
}

// apply returns the verdict of a rule, empty if it does not match.
func (r *ruleText) apply(t *testing.T, rule string, p packet) (verdict, counter, target string) {
	t.Helper()
	rule, _, _ = strings.Cut(rule, " comment ")
	words := strings.Fields(rule)
	next := func() string {
		if len(words) == 0 {
			t.Fatalf("the end of %q is missing", rule)
		}
		word := words[0]
		words = words[1:]
		return strings.Trim(word, `"`)
	}
	skipSet := func() {
		end := slices.Index(words, "}")
		if end < 0 {
			t.Fatalf("no end of the set in %q", rule)
		}
		words = words[end+1:]
	}
	elements := func(value string) []string {
		name, ok := strings.CutPrefix(value, "@")
		if !ok {
			return []string{value}
		}
		if len(r.sets[name]) == 0 {
			t.Fatalf("no set %q", name)
		}
		return r.sets[name]
	}
	isV6 := p.src.Is6()
	for len(words) > 0 {
		matches := true
		switch word := next(); word {
		case "iifname":
			matches = next() == p.from
		case "oifname":
			matches = next() == p.to
		case "ct":
			next()
			matches = slices.Contains(strings.Split(next(), ","), p.state)
		case "ether":
			next()
			skipSet()
			matches = false // the packets here are IP
		case "ip", "ip6":
			addr := p.src
			if next() == "daddr" {
				addr = p.dst
			}
			matches = isV6 == (word == "ip6") && slices.ContainsFunc(elements(next()), func(e string) bool { return hasAddr(t, e, addr) })
		case "tcp", "udp", "sctp":
			next()
			matches = p.proto == word && slices.ContainsFunc(elements(next()), func(e string) bool { return hasPort(t, e, p.port) })
		case "meta":
			switch key, value := next(), next(); key {
			case "l4proto":
				next()
				next()
				skipSet()
				matches = p.discovery
			case "nfproto": // of a frame it is the bridge
				matches = r.family == "inet" && isV6 == (value == "ipv6")
			case "protocol":
				matches = isV6 == (value == "ip6")
			default:
				t.Fatalf("unknown match in %q", rule)
			}
		case "counter":
			next()
			counter = next()
		case "accept", "drop", "return":
			return word, counter, ""
		case "jump", "goto":
			return word, counter, next()
		default:
			t.Fatalf("unknown word %q in %q", word, rule)
		}
		if !matches {
			return "", "", ""
		}
	}
	t.Fatalf("no verdict in %q", rule)
	return "", "", ""
}

func hasAddr(t *testing.T, element string, addr netip.Addr) bool {
	t.Helper()
	if from, to, ok := strings.Cut(element, "-"); ok {
		return netip.MustParseAddr(from).Compare(addr) <= 0 && addr.Compare(netip.MustParseAddr(to)) <= 0
	}
	if !strings.Contains(element, "/") {
		return netip.MustParseAddr(element) == addr
	}
	return netip.MustParsePrefix(element).Contains(addr)
}

func hasPort(t *testing.T, element string, port uint16) bool {
	t.Helper()
	from, to, ok := strings.Cut(element, "-")
	if !ok {
		to = from
	}
	first, err := strconv.Atoi(from)
	must.NoError(t, err)
	last, err := strconv.Atoi(to)
	must.NoError(t, err)
	return first <= int(port) && int(port) <= last
}

// layers are the rules of a direction: those of the administrator, and those of
// the namespace if it isolates the direction.
type layers struct {
	admin    []*structs.NetworkPolicyRule
	isolated bool
	allow    []*structs.NetworkPolicyRule
}

// allLayers returns each combination of the layers: none, one or two admin rules of
// each action, the first for a port of some addresses and the second for all of
// their traffic or for any, and no namespace policy, one without rules or one that
// allows some.
func allLayers() []layers {
	some := []*structs.NetworkPolicyPeer{{CIDR: []string{"10.1.0.0/16", "10.3.0.0/16", "fd01::/64"}}}
	actions := []string{structs.NetworkPolicyActionAllow, structs.NetworkPolicyActionDeny, structs.NetworkPolicyActionPass}
	admin := [][]*structs.NetworkPolicyRule{nil}
	for _, first := range actions {
		narrow := &structs.NetworkPolicyRule{Action: first, Peers: some, Ports: []string{"443/tcp"}}
		admin = append(admin, []*structs.NetworkPolicyRule{narrow})
		for _, second := range actions {
			admin = append(admin,
				[]*structs.NetworkPolicyRule{narrow, {Action: second, Peers: some}},
				[]*structs.NetworkPolicyRule{narrow, {Action: second}})
		}
	}
	var out []layers
	for _, a := range admin {
		out = append(out,
			layers{admin: a},
			layers{admin: a, isolated: true},
			layers{admin: a, isolated: true, allow: []*structs.NetworkPolicyRule{
				{Peers: some, Ports: []string{"443/tcp", "53/udp"}},
				{Peers: []*structs.NetworkPolicyPeer{{CIDR: []string{"0.0.0.0/0", "::/0"}}}, Ports: []string{"8000-8100/tcp"}},
			}})
	}
	return out
}

// Each combination of the layers decides the traffic of a VM, which the namespace
// forwards, as that of a container, which begins and ends there. The same counter
// counts what is dropped.
func TestForward_DecidesAsForAContainer(t *testing.T) {
	ci.Parallel(t)

	const direction = structs.NetworkPolicyDirectionEgress
	node, own4, own6 := netip.MustParseAddr("172.26.64.1"), netip.MustParseAddr("172.26.64.2"), netip.MustParseAddr("fd99::2")
	var packets []packet // egress; ingress is the way back
	for _, peer := range []string{"10.1.0.5", "10.2.0.5", "fd01::5", "fd02::5", node.String()} {
		addr, own := netip.MustParseAddr(peer), own4
		if addr.Is6() {
			own = own6
			packets = append(packets, packet{state: "untracked", src: own, dst: addr, discovery: true})
		}
		for _, state := range []string{"new", "established", "related", "invalid"} {
			for _, port := range []uint16{443, 53, 22, 8050} {
				for _, proto := range []string{"tcp", "udp"} {
					packets = append(packets, packet{state: state, src: own, dst: addr, proto: proto, port: port})
				}
			}
		}
	}

	verdicts := make(map[string]int)
	compare := func(ingress, egress layers) {
		rules := &structs.NetworkPolicyAllocRules{}
		if ingress.admin != nil || egress.admin != nil {
			rules.AdminPolicies = []*structs.AdminNetworkPolicy{{Name: "ops", Ingress: ingress.admin, Egress: egress.admin}}
		}
		if ingress.isolated || egress.isolated {
			policy := &structs.NetworkPolicy{Name: "app", Namespace: "prod", Ingress: ingress.allow, Egress: egress.allow}
			if ingress.isolated {
				policy.DefaultDeny = append(policy.DefaultDeny, structs.NetworkPolicyDirectionIngress)
			}
			if egress.isolated {
				policy.DefaultDeny = append(policy.DefaultDeny, direction)
			}
			rules.Policies = []*structs.NetworkPolicy{policy}
		}
		compile := func(forward Forward) *Ruleset {
			rs, err := Compile(&Input{Namespace: "prod", Rules: rules, NodeAddrs: []netip.Addr{node}, Forward: forward})
			must.NoError(t, err)
			return rs
		}
		container := compile(ForwardNone)
		if container.Empty() {
			return // nothing is written for a VM either
		}
		containerRules := parseRules(container.String(), "inet")
		for _, forward := range []Forward{ForwardRouted, ForwardBridged} {
			rs, family := compile(forward), "inet"
			if forward == ForwardBridged {
				family = "bridge"
			}
			vmRules := parseRules(rs.String()+rs.ForwardString(vmAlloc), family)
			for _, p := range packets {
				if p.discovery && forward == ForwardRouted {
					continue // it is not forwarded
				}
				for _, chain := range []*Chain{{Direction: direction}, {Direction: structs.NetworkPolicyDirectionIngress}} {
					want, wantCounter := "accept", "" // a direction without a chain
					atContainer, atVM := p, p
					atContainer.to, atVM.from, atVM.to = "eth0", VMInterface, "eth0"
					if chain.Direction != direction {
						atContainer.src, atContainer.dst = p.dst, p.src
						atVM.src, atVM.dst = p.dst, p.src
						atContainer.from, atContainer.to, atVM.from, atVM.to = "eth0", "", "eth0", VMInterface
					}
					if _, ok := containerRules.chains[baseChainName(chain.Direction)]; ok {
						want, wantCounter = containerRules.decide(t, baseChainName(chain.Direction), atContainer)
					}
					got, counter := vmRules.decide(t, vmForwardChainName, atVM)
					if got != want || counter != wantCounter {
						t.Fatalf("%s, forward %d, %s from %s to %s, %s %d: %s %q, for a container %s %q\n%s%s", chain.Direction, forward,
							p.state, atVM.src, atVM.dst, p.proto, p.port, got, counter, want, wantCounter, rs.String(), rs.ForwardString(vmAlloc))
					}
					verdicts[want]++
				}
			}
		}
	}
	all := allLayers()
	for _, l := range all {
		compare(l, layers{})
		compare(layers{}, l)
		compare(l, l)
	}
	// The directions do not touch each other.
	for i, l := range all {
		compare(l, all[len(all)-1-i])
	}
	must.Positive(t, verdicts["accept"])
	must.Positive(t, verdicts["drop"])
	must.MapLen(t, 2, verdicts)
}

// Nothing passes from or to an interface that is not one of the VM and of the
// allocation.
func TestForward_OtherInterfaces(t *testing.T) {
	ci.Parallel(t)

	for _, forward := range []Forward{ForwardRouted, ForwardBridged} {
		rs, err := Compile(vmInput(forward))
		must.NoError(t, err)
		family := "inet"
		if forward == ForwardBridged {
			family = "bridge"
		}
		rules := parseRules(rs.String()+rs.ForwardString(vmAlloc), family)
		p := packet{state: "new", src: netip.MustParseAddr("10.0.0.5"), dst: netip.MustParseAddr("172.26.64.2"), proto: "tcp", port: 443}
		for _, way := range [][2]string{{"eth1", VMInterface}, {VMInterface, "eth1"}, {"eth0", "eth0"}, {"eth1", "eth0"}} {
			p.from, p.to = way[0], way[1]
			verdict, _ := rules.decide(t, vmForwardChainName, p)
			must.Eq(t, "drop", verdict, must.Sprint(way))
		}
		p.from, p.to = "eth0", VMInterface
		verdict, _ := rules.decide(t, vmForwardChainName, p)
		must.Eq(t, "accept", verdict)
	}
}
