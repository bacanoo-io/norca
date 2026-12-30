// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

//go:build linux

package netpolicy

import (
	"fmt"
	"net"
	"net/netip"
	"os"
	"runtime"
	"slices"
	"testing"
	"time"

	"github.com/bacanoo-io/norca/norca/norca/structs"
	"github.com/shoenig/test/must"
	"github.com/shoenig/test/wait"
	"github.com/vishvananda/netlink"
	"github.com/vishvananda/netns"
)

// The tests in this file program nftables in throw-away network namespaces
// and need root. They only run with NORCA_NFT_ROOT_TESTS=1 as root; they
// never touch the network namespace of the host.

func requireRootNftTests(t *testing.T) {
	t.Helper()
	if os.Getenv("NORCA_NFT_ROOT_TESTS") != "1" {
		t.Skip("set NORCA_NFT_ROOT_TESTS=1 and run as root to run the nftables integration tests")
	}
	if os.Geteuid() != 0 {
		t.Skip("the nftables integration tests need root")
	}
}

// testNetNS is a network namespace connected to a peer namespace with a
// veth pair.
type testNetNS struct {
	handle netns.NsHandle
	path   string
}

// inNS runs f with the calling goroutine's thread in the namespace.
func inNS(t *testing.T, ns netns.NsHandle, f func()) {
	t.Helper()
	runtime.LockOSThread()
	defer runtime.UnlockOSThread()
	orig, err := netns.Get()
	must.NoError(t, err)
	defer orig.Close()
	must.NoError(t, netns.Set(ns))
	defer func() { must.NoError(t, netns.Set(orig)) }()
	f()
}

// newNSPair creates two namespaces linked by a veth pair: a (10.99.0.1)
// and b (10.99.0.2). Connections from a to b pass when it returns.
func newNSPair(t *testing.T) (a, b *testNetNS) {
	t.Helper()
	runtime.LockOSThread()
	defer runtime.UnlockOSThread()

	orig, err := netns.Get()
	must.NoError(t, err)
	defer orig.Close()

	mk := func() *testNetNS {
		h, err := netns.New() // switches the thread
		must.NoError(t, err)
		must.NoError(t, netns.Set(orig))
		t.Cleanup(func() { h.Close() })
		return &testNetNS{handle: h, path: fmt.Sprintf("/proc/%d/fd/%d", os.Getpid(), int(h))}
	}
	a, b = mk(), mk()

	ha, err := netlink.NewHandleAt(a.handle)
	must.NoError(t, err)
	defer ha.Close()
	hb, err := netlink.NewHandleAt(b.handle)
	must.NoError(t, err)
	defer hb.Close()

	veth := &netlink.Veth{LinkAttrs: netlink.LinkAttrs{Name: "npa"}, PeerName: "npb"}
	must.NoError(t, ha.LinkAdd(veth))
	peer, err := ha.LinkByName("npb")
	must.NoError(t, err)
	must.NoError(t, ha.LinkSetNsFd(peer, int(b.handle)))

	setup := func(h *netlink.Handle, name, addr string) {
		link, err := h.LinkByName(name)
		must.NoError(t, err)
		ip, err := netlink.ParseAddr(addr)
		must.NoError(t, err)
		must.NoError(t, h.AddrAdd(link, ip))
		must.NoError(t, h.LinkSetUp(link))
		lo, err := h.LinkByName("lo")
		must.NoError(t, err)
		must.NoError(t, h.LinkSetUp(lo))
	}
	setup(ha, "npa", "10.99.0.1/24")
	setup(hb, "npb", "10.99.0.2/24")

	// npa went up while its peer was down. The kernel starts its queue in the
	// background when the peer is up too, and drops what is sent before. A lost
	// packet is sent again after a second only, which is longer than dial waits.
	var l net.Listener
	inNS(t, b.handle, func() { l, err = net.Listen("tcp", "10.99.0.2:0") })
	must.NoError(t, err)
	defer l.Close()
	waitFor(t, a, l.Addr().String(), must.Sprint("the pair of interfaces is not ready"))
	return a, b
}

// listen starts TCP listeners in the namespace that accept and close
// connections.
func listen(t *testing.T, ns *testNetNS, ports ...int) {
	t.Helper()
	for _, port := range ports {
		var l net.Listener
		inNS(t, ns.handle, func() {
			var err error
			l, err = net.Listen("tcp", fmt.Sprintf("0.0.0.0:%d", port))
			must.NoError(t, err)
		})
		t.Cleanup(func() { l.Close() })
		go func() {
			for {
				c, err := l.Accept()
				if err != nil {
					return
				}
				c.Close()
			}
		}()
	}
}

// dial reports whether a TCP connection from the namespace succeeds.
func dial(t *testing.T, ns *testNetNS, addr string) bool {
	t.Helper()
	var ok bool
	inNS(t, ns.handle, func() {
		c, err := net.DialTimeout("tcp", addr, 500*time.Millisecond)
		if err == nil {
			c.Close()
			ok = true
		}
	})
	return ok
}

// waitFor waits until a connection succeeds. It is for the first one on a way
// through new interfaces: those, the bridges and the IPv6 neighbours take a moment.
func waitFor(t *testing.T, from *testNetNS, addr string, settings ...must.Setting) {
	t.Helper()
	must.Wait(t, wait.InitialSuccess(wait.BoolFunc(func() bool { return dial(t, from, addr) }),
		wait.Timeout(10*time.Second), wait.Gap(50*time.Millisecond)), settings...)
}

func TestNft_EgressRules(t *testing.T) {
	requireRootNftTests(t)

	a, b := newNSPair(t)
	listen(t, b, 8001, 8002)
	must.True(t, dial(t, a, "10.99.0.2:8001"))
	must.True(t, dial(t, a, "10.99.0.2:8002"))

	rs, err := Compile(&Input{Namespace: "default", Rules: &structs.NetworkPolicyAllocRules{
		Policies: []*structs.NetworkPolicy{{
			Name: "egress", Namespace: "default",
			Egress: []*structs.NetworkPolicyRule{{
				Peers: []*structs.NetworkPolicyPeer{{CIDR: []string{"10.99.0.0/24"}}},
				Ports: []string{"8001/tcp"},
			}},
		}},
	}})
	must.NoError(t, err)
	must.NoError(t, applyNetNS(Alloc{NSPath: a.path}, rs))

	// The allowed destination works, the other one is dropped and counted.
	must.True(t, dial(t, a, "10.99.0.2:8001"))
	must.False(t, dial(t, a, "10.99.0.2:8002"))
	counts, err := readCounters(a.path, TableName, "")
	must.NoError(t, err)
	must.Positive(t, counts["egress_default"])

	// Applying again replaces the rules atomically.
	must.NoError(t, applyNetNS(Alloc{NSPath: a.path}, rs))

	// Removing the rule set restores the unrestricted behavior.
	must.NoError(t, applyNetNS(Alloc{NSPath: a.path}, nil))
	must.True(t, dial(t, a, "10.99.0.2:8002"))
	counts, err = readCounters(a.path, TableName, "")
	must.NoError(t, err)
	must.MapEmpty(t, counts)
}

func TestNft_IngressAdminDeny(t *testing.T) {
	requireRootNftTests(t)

	a, b := newNSPair(t)
	listen(t, b, 9001, 9002)

	rs, err := Compile(&Input{
		Namespace: "default",
		Rules: &structs.NetworkPolicyAllocRules{
			// The namespace policy allows everything on 9001 and 9002...
			Policies: []*structs.NetworkPolicy{{
				Name: "ingress", Namespace: "default",
				Ingress: []*structs.NetworkPolicyRule{{Ports: []string{"9001-9002/tcp"}}},
			}},
			// ...but the admin policy denies 9002 from a.
			AdminPolicies: []*structs.AdminNetworkPolicy{{
				Name: "deny",
				Ingress: []*structs.NetworkPolicyRule{{
					Name:   "a",
					Action: structs.NetworkPolicyActionDeny,
					Peers:  []*structs.NetworkPolicyPeer{{CIDR: []string{"10.99.0.1/32"}}},
					Ports:  []string{"9002/tcp"},
				}},
			}},
		},
	})
	must.NoError(t, err)
	must.NoError(t, applyNetNS(Alloc{NSPath: b.path}, rs))

	must.True(t, dial(t, a, "10.99.0.2:9001"))
	must.False(t, dial(t, a, "10.99.0.2:9002"))
	counts, err := readCounters(b.path, TableName, "")
	must.NoError(t, err)
	must.Positive(t, counts["ingress_admin_0"])
}

func TestNft_Gateways(t *testing.T) {
	requireRootNftTests(t)

	a, _ := newNSPair(t)
	ha, err := netlink.NewHandleAt(a.handle)
	must.NoError(t, err)
	defer ha.Close()
	link, err := ha.LinkByName("npa")
	must.NoError(t, err)
	must.NoError(t, ha.RouteAdd(&netlink.Route{LinkIndex: link.Attrs().Index, Gw: net.ParseIP("10.99.0.2")}))

	gws, err := gateways(a.path)
	must.NoError(t, err)
	must.Eq(t, []netip.Addr{netip.MustParseAddr("10.99.0.2")}, gws)
}

// egressRules returns the rules of a policy with one egress rule.
func egressRules(ports int, peers ...*structs.NetworkPolicyPeer) *structs.NetworkPolicyAllocRules {
	rule := &structs.NetworkPolicyRule{Peers: peers}
	for i := range ports {
		// not adjacent, or they are one range
		rule.Ports = append(rule.Ports, fmt.Sprintf("%d/tcp", 8001+2*i))
	}
	return &structs.NetworkPolicyAllocRules{Policies: []*structs.NetworkPolicy{{
		Name: "egress", Namespace: "default", Egress: []*structs.NetworkPolicyRule{rule},
	}}}
}

// The largest policy that can be registered is applied.
func TestNft_LargestPolicy(t *testing.T) {
	requireRootNftTests(t)

	a, b := newNSPair(t)
	rules := func(first int) []*structs.NetworkPolicyRule {
		out := make([]*structs.NetworkPolicyRule, 64)
		for i := range out {
			out[i] = &structs.NetworkPolicyRule{Peers: []*structs.NetworkPolicyPeer{{}}}
			for j := range 128 {
				out[i].Peers[0].CIDR = append(out[i].Peers[0].CIDR, fmt.Sprintf("fd00:%x:%x::/64", first+i, j))
			}
			for j := range 22 {
				out[i].Ports = append(out[i].Ports, fmt.Sprintf("%d/tcp", 8001+2*j), fmt.Sprintf("%d/udp", 8001+2*j))
			}
		}
		return out
	}
	p := &structs.NetworkPolicy{Name: "large", Namespace: "default", Ingress: rules(0), Egress: rules(64)}
	p.Canonicalize()
	must.NoError(t, p.Validate())
	rs, err := Compile(&Input{Namespace: "default", Rules: &structs.NetworkPolicyAllocRules{Policies: []*structs.NetworkPolicy{p}}})
	must.NoError(t, err)

	fw := &Firewall{NodeNS: b.path}
	alloc := Alloc{ID: "11111111-aaaa", NSPath: a.path, Addrs: []netip.Addr{netip.MustParseAddr("10.99.0.1")}}
	for range 2 {
		must.NoError(t, fw.Apply(alloc, rs))
	}
	must.NoError(t, fw.Remove(alloc))
}

// Peers and ports of a rule in any number are applied, and match at the edges
// of their ranges.
func TestNft_ManyPrefixesAndPorts(t *testing.T) {
	requireRootNftTests(t)

	a, b := newNSPair(t)
	hb, err := netlink.NewHandleAt(b.handle)
	must.NoError(t, err)
	defer hb.Close()
	link, err := hb.LinkByName("npb")
	must.NoError(t, err)
	for i := 3; i <= 7; i++ {
		ip, err := netlink.ParseAddr(fmt.Sprintf("10.99.0.%d/24", i))
		must.NoError(t, err)
		must.NoError(t, hb.AddrAdd(link, ip))
	}
	listen(t, b, 8001, 8002, 8127)

	many := func(n int) []string {
		out := make([]string, n)
		for i := range out {
			out[i] = fmt.Sprintf("11.%d.%d.0/25", i/250, i%250)
		}
		return out
	}
	many6 := func(n int) []string {
		out := make([]string, n)
		for i := range out {
			out[i] = fmt.Sprintf("fd00:%x::/64", i)
		}
		return out
	}
	hosts := []string{"10.99.0.3/32", "10.99.0.5/32", "10.99.0.6/32"}
	cases := []struct {
		name  string
		rules *structs.NetworkPolicyAllocRules
		open  []int // the last bytes of the addresses that can be reached
	}{
		{"all but some", egressRules(64, &structs.NetworkPolicyPeer{CIDR: []string{"0.0.0.0/0"},
			Except: []string{"10.99.0.4/31", "172.16.0.0/12", "192.168.0.0/16", "169.254.169.254/32"}}), []int{2, 3, 6, 7}},
		{"hosts", egressRules(64, &structs.NetworkPolicyPeer{CIDR: append(many(253), hosts...)}), []int{3, 5, 6}},
		{"overlapping", egressRules(64, &structs.NetworkPolicyPeer{CIDR: []string{"10.99.0.2/31", "10.99.0.3/32", "10.99.0.4/32", "10.99.0.2/32"}}), []int{2, 3, 4}},
		{"one address of IPv4", egressRules(64, &structs.NetworkPolicyPeer{CIDR: append(many6(255), "10.99.0.7/32")}), []int{7}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			rs, err := Compile(&Input{Namespace: "default", Rules: tc.rules})
			must.NoError(t, err)
			must.NoError(t, applyNetNS(Alloc{NSPath: a.path}, rs))
			for i := 2; i <= 7; i++ {
				must.Eq(t, slices.Contains(tc.open, i), dial(t, a, fmt.Sprintf("10.99.0.%d:8001", i)), must.Sprint(i))
			}
			first := fmt.Sprintf("10.99.0.%d:", tc.open[0])
			must.False(t, dial(t, a, first+"8002"))
			must.True(t, dial(t, a, first+"8127"))
		})
	}
}

// A node that cannot use nftables has no rules, so there are none to remove.
func TestFirewall_NoRulesWithoutNftables(t *testing.T) {
	if Supported() == nil {
		t.Skip("nftables can be used here")
	}
	fw, alloc := &Firewall{}, Alloc{ID: "11111111-aaaa", NSPath: "/proc/self/ns/net"}
	must.NoError(t, fw.Apply(alloc, nil))
	must.NoError(t, fw.Remove(alloc))
}
