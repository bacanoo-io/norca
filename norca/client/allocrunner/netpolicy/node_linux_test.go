// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

//go:build linux

package netpolicy

import (
	"fmt"
	"net"
	"net/netip"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"testing"
	"time"

	"github.com/bacanoo-io/norca/norca/norca/structs"
	"github.com/google/nftables"
	"github.com/google/nftables/binaryutil"
	"github.com/google/nftables/expr"
	"github.com/shoenig/test/must"
	"github.com/shoenig/test/wait"
	"github.com/vishvananda/netlink"
	"github.com/vishvananda/netns"
	"golang.org/x/sync/errgroup"
	"golang.org/x/sys/unix"
)

// testNode is a node with two bridges and allocations on them, as the CNI
// plugins set them up: a host port is translated to the allocation that
// publishes it, a connection from the bridge of that allocation to its host
// port is masqueraded, and so is what leaves a bridge. Outside is a machine
// beside the node.
//
//	outside 10.96.0.2 -- 10.96.0.1 node
//	                     br0 10.98.0.1, fd98::1: web .2, other .3
//	                     br1 10.97.0.1, fd97::1: third .2
type testNode struct {
	ns      *testNetNS
	outside *testNetNS
	web     *testNetNS
	other   *testNetNS
	third   *testNetNS
}

const (
	testHostPort = 20000
	testPort     = 8080
)

// testHostPorts are the ports of the node that web publishes.
var testHostPorts = []struct{ host, to uint16 }{{testHostPort, testPort}, {20022, testVMPort}}

var (
	webAddr4 = netip.MustParseAddr("10.98.0.2")
	webAddr6 = netip.MustParseAddr("fd98::2")
)

func newTestNode(t *testing.T) *testNode {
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
	n := &testNode{ns: mk(), outside: mk(), web: mk(), other: mk(), third: mk()}

	// The files of /proc/sys/net are those of the namespace of the thread. A
	// container has them read-only, so the test mounts its own.
	proc := t.TempDir()
	must.NoError(t, unix.Mount("proc", proc, "proc", 0, ""))
	t.Cleanup(func() { _ = unix.Unmount(proc, unix.MNT_DETACH) })
	inNS(t, n.ns.handle, func() {
		for _, name := range []string{"ipv4/ip_forward", "ipv6/conf/all/forwarding"} {
			must.NoError(t, os.WriteFile(filepath.Join(proc, "sys/net", name), []byte("1"), 0o644))
		}
		// Neighbours on a bridge do not pass the rules of the node.
		for _, name := range []string{"bridge-nf-call-iptables", "bridge-nf-call-ip6tables"} {
			_ = os.WriteFile(filepath.Join(proc, "sys/net/bridge", name), []byte("0"), 0o644)
		}
	})

	h, err := netlink.NewHandleAt(n.ns.handle)
	must.NoError(t, err)
	defer h.Close()
	addr := func(h *netlink.Handle, link netlink.Link, cidrs ...string) {
		for _, cidr := range cidrs {
			ip, err := netlink.ParseAddr(cidr)
			must.NoError(t, err)
			ip.Flags = unix.IFA_F_NODAD
			must.NoError(t, h.AddrAdd(link, ip))
		}
		must.NoError(t, h.LinkSetUp(link))
	}
	up := func(h *netlink.Handle, name string) netlink.Link {
		link, err := h.LinkByName(name)
		must.NoError(t, err)
		must.NoError(t, h.LinkSetUp(link))
		return link
	}
	up(h, "lo")

	// attach links a namespace to the node, through a bridge if there is one.
	attach := func(name string, to *testNetNS, bridge netlink.Link, gateways []string, cidrs ...string) {
		must.NoError(t, h.LinkAdd(&netlink.Veth{LinkAttrs: netlink.LinkAttrs{Name: name}, PeerName: name + "p"}))
		peer, err := h.LinkByName(name + "p")
		must.NoError(t, err)
		must.NoError(t, h.LinkSetNsFd(peer, int(to.handle)))
		link := up(h, name)
		if bridge != nil {
			must.NoError(t, h.LinkSetMaster(link, bridge))
		} else {
			addr(h, link, gateways[0]+"/24", gateways[1]+"/64")
		}
		th, err := netlink.NewHandleAt(to.handle)
		must.NoError(t, err)
		defer th.Close()
		up(th, "lo")
		tl, err := th.LinkByName(name + "p")
		must.NoError(t, err)
		addr(th, tl, cidrs...)
		for _, gw := range gateways {
			must.NoError(t, th.RouteAdd(&netlink.Route{LinkIndex: tl.Attrs().Index, Gw: net.ParseIP(gw)}))
		}
	}
	bridge := func(name string, cidrs ...string) netlink.Link {
		must.NoError(t, h.LinkAdd(&netlink.Bridge{LinkAttrs: netlink.LinkAttrs{Name: name}}))
		link, err := h.LinkByName(name)
		must.NoError(t, err)
		addr(h, link, cidrs...)
		return link
	}
	br0 := bridge("br0", "10.98.0.1/24", "fd98::1/64")
	br1 := bridge("br1", "10.97.0.1/24", "fd97::1/64")
	gw0, gw1 := []string{"10.98.0.1", "fd98::1"}, []string{"10.97.0.1", "fd97::1"}
	attach("web", n.web, br0, gw0, "10.98.0.2/24", "fd98::2/64")
	attach("other", n.other, br0, gw0, "10.98.0.3/24", "fd98::3/64")
	attach("third", n.third, br1, gw1, "10.97.0.2/24", "fd97::2/64")
	attach("out", n.outside, nil, []string{"10.96.0.1", "fd96::1"}, "10.96.0.2/24", "fd96::2/64")

	n.translate(t)
	n.serve(t)
	return n
}

// translate writes the rules that the portmap and bridge plugins write.
func (n *testNode) translate(t *testing.T) {
	t.Helper()
	conn, err := nftables.New(nftables.WithNetNSFd(int(n.ns.handle)))
	must.NoError(t, err)
	for _, v6 := range []bool{false, true} {
		family, table, web, subnet := unix.NFPROTO_IPV4, nftables.TableFamilyIPv4, webAddr4, "10.98.0.0/24"
		node := []string{"10.96.0.1/32", "10.98.0.1/32"}
		if v6 {
			family, table, web, subnet = unix.NFPROTO_IPV6, nftables.TableFamilyIPv6, webAddr6, "fd98::/64"
			node = []string{"fd96::1/128", "fd98::1/128"}
		}
		nat := conn.AddTable(&nftables.Table{Name: "plugins", Family: table})
		for name, hook := range map[string]*nftables.ChainHook{
			"prerouting": nftables.ChainHookPrerouting,
			"output":     nftables.ChainHookOutput,
		} {
			chain := conn.AddChain(&nftables.Chain{Name: name, Table: nat, Type: nftables.ChainTypeNAT,
				Hooknum: hook, Priority: nftables.ChainPriorityNATDest})
			for _, addr := range node {
				for _, port := range testHostPorts {
					exprs := append(addrExprs(nftables.TableFamilyINet, structs.NetworkPolicyDirectionEgress, netip.MustParsePrefix(addr)),
						portExprs(PortRange{Proto: ProtoTCP, From: port.host, To: port.host})...)
					conn.AddRule(&nftables.Rule{Table: nat, Chain: chain, Exprs: append(exprs,
						&expr.Immediate{Register: 1, Data: web.AsSlice()},
						&expr.Immediate{Register: 2, Data: binaryutil.BigEndian.PutUint16(port.to)},
						&expr.NAT{Type: expr.NATTypeDestNAT, Family: uint32(family), RegAddrMin: 1, RegProtoMin: 2})})
				}
			}
		}
		post := conn.AddChain(&nftables.Chain{Name: "postrouting", Table: nat, Type: nftables.ChainTypeNAT,
			Hooknum: nftables.ChainHookPostrouting, Priority: nftables.ChainPriorityNATSource})
		// From the bridge of web to its host port.
		conn.AddRule(&nftables.Rule{Table: nat, Chain: post, Exprs: append(
			addrExprs(nftables.TableFamilyINet, structs.NetworkPolicyDirectionIngress, netip.MustParsePrefix(subnet)),
			&expr.Ct{Register: 1, Key: expr.CtKeySTATUS},
			&expr.Bitwise{SourceRegister: 1, DestRegister: 1, Len: 4,
				Mask: binaryutil.NativeEndian.PutUint32(1 << 5), // IPS_DST_NAT
				Xor:  binaryutil.NativeEndian.PutUint32(0)},
			&expr.Cmp{Op: expr.CmpOpNeq, Register: 1, Data: binaryutil.NativeEndian.PutUint32(0)},
			&expr.Masq{})})
		// What leaves the bridge of third.
		conn.AddRule(&nftables.Rule{Table: nat, Chain: post, Exprs: []expr.Any{
			&expr.Meta{Key: expr.MetaKeyIIFNAME, Register: 1},
			&expr.Cmp{Op: expr.CmpOpEq, Register: 1, Data: ifname("br1")},
			&expr.Meta{Key: expr.MetaKeyOIFNAME, Register: 1},
			&expr.Cmp{Op: expr.CmpOpNeq, Register: 1, Data: ifname("br1")},
			&expr.Masq{}}})
	}
	must.NoError(t, conn.Flush())
}

// serve accepts connections in web.
func (n *testNode) serve(t *testing.T) {
	t.Helper()
	var l net.Listener
	inNS(t, n.web.handle, func() {
		var err error
		l, err = net.Listen("tcp", fmt.Sprintf(":%d", testPort))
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

// waitFor waits until a connection succeeds: the bridges and the IPv6
// neighbours of a new node take a moment.
func (n *testNode) waitFor(t *testing.T, from *testNetNS, addr string, settings ...must.Setting) {
	t.Helper()
	must.Wait(t, wait.InitialSuccess(wait.BoolFunc(func() bool { return dial(t, from, addr) }),
		wait.Timeout(10*time.Second), wait.Gap(50*time.Millisecond)), settings...)
}

func (n *testNode) firewall() *Firewall { return &Firewall{NodeNS: n.ns.path} }

func (n *testNode) webAlloc(id string) Alloc {
	return Alloc{ID: id, NSPath: n.web.path, Addrs: []netip.Addr{webAddr4, webAddr6}}
}

// compile compiles the policies for web.
func (n *testNode) compile(t *testing.T, rules *structs.NetworkPolicyAllocRules) *Ruleset {
	t.Helper()
	addrs, err := n.firewall().NodeAddrs(n.webAlloc(""))
	must.NoError(t, err)
	rs, err := Compile(&Input{Namespace: "default", Rules: rules, NodeAddrs: addrs})
	must.NoError(t, err)
	return rs
}

var (
	denyIngress = &structs.NetworkPolicyAllocRules{Policies: []*structs.NetworkPolicy{{
		Name: "deny", Namespace: "default", DefaultDeny: []string{structs.NetworkPolicyDirectionIngress},
	}}}

	hostPort4 = fmt.Sprintf("10.96.0.1:%d", testHostPort)
	hostPort6 = fmt.Sprintf("[fd96::1]:%d", testHostPort)
	direct4   = fmt.Sprintf("10.98.0.2:%d", testPort)
	direct6   = fmt.Sprintf("[fd98::2]:%d", testPort)
)

func allowIngressFrom(peers ...*structs.NetworkPolicyPeer) *structs.NetworkPolicyAllocRules {
	return &structs.NetworkPolicyAllocRules{Policies: []*structs.NetworkPolicy{{
		Name: "allow", Namespace: "default",
		Ingress: []*structs.NetworkPolicyRule{{Peers: peers, Ports: []string{fmt.Sprintf("%d/tcp", testPort)}}},
	}}}
}

func TestNode_IngressPolicyHoldsForForwardedConnections(t *testing.T) {
	requireRootNftTests(t)
	n := newTestNode(t)
	fw := n.firewall()

	all := []string{hostPort4, hostPort6, direct4, direct6}
	for _, addr := range all {
		for name, from := range map[string]*testNetNS{"node": n.ns, "web": n.web, "other": n.other, "third": n.third, "outside": n.outside} {
			n.waitFor(t, from, addr, must.Sprintf("without a policy: %s to %s", name, addr))
		}
	}

	alloc := n.webAlloc("11111111-aaaa")
	must.NoError(t, fw.Apply(alloc, n.compile(t, denyIngress)))
	for _, addr := range all {
		for name, from := range map[string]*testNetNS{"other": n.other, "third": n.third, "outside": n.outside} {
			must.False(t, dial(t, from, addr), must.Sprintf("default deny: %s to %s", name, addr))
		}
	}
	// To its own address the node connects from that address.
	for _, addr := range append(all, fmt.Sprintf("10.98.0.1:%d", testHostPort)) {
		must.True(t, dial(t, n.ns, addr), must.Sprintf("a process of the node to %s", addr))
	}
	for _, addr := range all {
		must.True(t, dial(t, n.web, addr), must.Sprintf("the allocation to itself at %s", addr))
	}

	// The policy sees the address of the neighbour, not the one that the
	// connection is masqueraded to.
	rs := n.compile(t, allowIngressFrom(&structs.NetworkPolicyPeer{CIDR: []string{"10.98.0.3/32", "fd98::3/128", "10.96.0.2/32"}}))
	must.NoError(t, fw.Apply(alloc, rs))
	for _, addr := range []string{hostPort4, hostPort6, direct4, direct6} {
		must.True(t, dial(t, n.other, addr), must.Sprintf("allowed: other to %s", addr))
		must.False(t, dial(t, n.third, addr), must.Sprintf("not allowed: third to %s", addr))
	}
	must.True(t, dial(t, n.outside, hostPort4))
	must.False(t, dial(t, n.outside, hostPort6))

	// Without policies nothing is restricted.
	must.NoError(t, fw.Apply(alloc, nil))
	must.True(t, dial(t, n.other, hostPort4))
	must.True(t, dial(t, n.third, direct6))
}

// nodeObjects returns the names of the chains, sets and counters that the table
// of the node holds of allocations.
func (n *testNode) nodeObjects(t *testing.T) []string {
	t.Helper()
	conn, err := nftables.New(nftables.WithNetNSFd(int(n.ns.handle)))
	must.NoError(t, err)
	chains, err := conn.ListChainsOfTableFamily(nftables.TableFamilyINet)
	must.NoError(t, err)
	var names []string
	for _, c := range chains {
		if c.Table.Name == NodeTableName && c.Name != nodeChainName {
			names = append(names, c.Name)
		}
	}
	if len(chains) > 0 {
		sets, err := conn.GetSets(nodeTable)
		must.NoError(t, err)
		for _, s := range sets {
			if !s.IsMap {
				names = append(names, s.Name)
			}
		}
	}
	counters, err := readCounters(n.ns.path, NodeTableName, "")
	must.NoError(t, err)
	for name := range counters {
		names = append(names, name)
	}
	slices.Sort(names)
	return names
}

func TestNode_CountersAreAddedUp(t *testing.T) {
	requireRootNftTests(t)
	n := newTestNode(t)
	fw, alloc := n.firewall(), n.webAlloc("11111111-aaaa")
	must.NoError(t, fw.Apply(alloc, n.compile(t, denyIngress)))

	must.False(t, dial(t, n.other, direct4)) // stays on the bridge
	inNamespace, err := readCounters(n.web.path, TableName, "")
	must.NoError(t, err)
	must.Positive(t, inNamespace["ingress_default"])

	must.False(t, dial(t, n.third, direct4)) // passes the node
	counts, err := fw.ReadCounters(alloc)
	must.NoError(t, err)
	must.Greater(t, inNamespace["ingress_default"], counts["ingress_default"])
	must.MapLen(t, 1, counts)
}

func TestNode_RulesOfAllocations(t *testing.T) {
	requireRootNftTests(t)
	n := newTestNode(t)
	fw := n.firewall()
	deny := n.compile(t, denyIngress)
	n.waitFor(t, n.third, hostPort4)

	// Nothing is written where nothing is restricted.
	first := n.webAlloc("11111111-aaaa")
	must.NoError(t, fw.Apply(first, nil))
	must.NoError(t, fw.Remove(first))
	must.SliceEmpty(t, n.nodeObjects(t))

	// Another allocation keeps its rules when one changes or ends.
	other := Alloc{ID: "22222222-bbbb", NSPath: n.other.path, Addrs: []netip.Addr{netip.MustParseAddr("10.98.0.3")}}
	must.NoError(t, fw.Apply(first, deny))
	must.NoError(t, fw.Apply(other, deny))
	must.NoError(t, fw.Remove(other))
	must.False(t, dial(t, n.third, hostPort4))
	must.Eq(t, []string{"alloc_11111111-aaaa_ingress", "alloc_11111111-aaaa_ingress_default",
		"alloc_11111111-aaaa_ingress_ns"}, n.nodeObjects(t))

	// Whoever loads the rules of the node anew removes ours.
	applied, err := fw.Applied(first, deny)
	must.NoError(t, err)
	must.True(t, applied)
	conn, err := nftables.New(nftables.WithNetNSFd(int(n.ns.handle)))
	must.NoError(t, err)
	conn.DelTable(nodeTable)
	must.NoError(t, conn.Flush())
	applied, err = fw.Applied(first, deny)
	must.NoError(t, err)
	must.False(t, applied)
	must.NoError(t, fw.Apply(first, deny))
	must.False(t, dial(t, n.third, hostPort4))

	// The next allocation at the address does not get the rules of one that
	// was never cleaned up, and the late end of that one leaves those of the
	// next alone.
	next := n.webAlloc("33333333-cccc")
	must.NoError(t, fw.Apply(next, nil))
	must.True(t, dial(t, n.third, hostPort4))
	must.SliceEmpty(t, n.nodeObjects(t))
	must.NoError(t, fw.Apply(next, deny))
	must.NoError(t, fw.Remove(first))
	must.False(t, dial(t, n.third, hostPort4))

	// The sets of the rules come and go with them.
	some := n.compile(t, &structs.NetworkPolicyAllocRules{Policies: []*structs.NetworkPolicy{{Name: "some", Namespace: "default", Ingress: []*structs.NetworkPolicyRule{{
		Peers: []*structs.NetworkPolicyPeer{{CIDR: []string{"10.97.0.2/32", "10.96.0.0/24", "fd97::/64"}}},
		Ports: []string{"8080/tcp", "9000/tcp"},
	}}}}})
	for range 2 {
		must.NoError(t, fw.Apply(next, some))
		must.True(t, dial(t, n.third, hostPort4))
		must.True(t, dial(t, n.third, direct6))
		must.False(t, dial(t, n.other, hostPort4))
		must.Eq(t, []string{"alloc_33333333-cccc_ingress", "alloc_33333333-cccc_ingress_default",
			"alloc_33333333-cccc_ingress_ns", "alloc_33333333-cccc_ingress_ns_0_ipv4",
			"alloc_33333333-cccc_ingress_ns_0_tcp"}, n.nodeObjects(t))
	}
	must.NoError(t, fw.Remove(next))
	must.SliceEmpty(t, n.nodeObjects(t))
}

// The administrator, or norca-deployer, has rules of its own on the node, in the
// table "inet norca" with a chain "forward". The rules of the allocations leave
// them alone, and stay when that table is loaded again.
func TestNode_TableOfTheHost(t *testing.T) {
	requireRootNftTests(t)
	n := newTestNode(t)
	fw, alloc := n.firewall(), n.webAlloc("11111111-aaaa")
	n.waitFor(t, n.third, hostPort4)

	conn, err := nftables.New(nftables.WithNetNSFd(int(n.ns.handle)))
	must.NoError(t, err)
	host := &nftables.Table{Name: "norca", Family: nftables.TableFamilyINet}
	policy := nftables.ChainPolicyAccept
	load := func() {
		conn.AddTable(host)
		conn.DelTable(host)
		conn.AddTable(host)
		forward := conn.AddChain(&nftables.Chain{Name: "forward", Table: host, Type: nftables.ChainTypeFilter,
			Hooknum: nftables.ChainHookForward, Priority: nftables.ChainPriorityFilter, Policy: &policy})
		conn.AddRule(&nftables.Rule{Table: host, Chain: forward, Exprs: append(
			addrExprs(nftables.TableFamilyINet, structs.NetworkPolicyDirectionIngress, netip.MustParsePrefix("10.200.0.0/16")),
			&expr.Verdict{Kind: expr.VerdictDrop})})
		must.NoError(t, conn.Flush())
	}
	load()

	must.NoError(t, fw.Apply(alloc, n.compile(t, denyIngress)))
	must.False(t, dial(t, n.third, hostPort4))
	rules, err := conn.GetRules(host, &nftables.Chain{Name: "forward", Table: host})
	must.NoError(t, err)
	must.Len(t, 1, rules)

	load()
	must.False(t, dial(t, n.third, hostPort4))
	applied, err := fw.Applied(alloc, n.compile(t, denyIngress))
	must.NoError(t, err)
	must.True(t, applied)
}

func TestNode_ConcurrentChanges(t *testing.T) {
	requireRootNftTests(t)
	n := newTestNode(t)
	fw := n.firewall()
	deny := n.compile(t, denyIngress)

	var g errgroup.Group
	for i := range 20 {
		alloc := Alloc{
			ID:     fmt.Sprintf("alloc-%d", i),
			NSPath: n.web.path,
			Addrs:  []netip.Addr{netip.AddrFrom4([4]byte{10, 98, 1, byte(i)})},
		}
		g.Go(func() error {
			for range 5 {
				if err := fw.applyNode(alloc, deny.Ingress, deny.Counters); err != nil {
					return err
				}
			}
			if i%2 == 0 {
				return fw.Remove(alloc)
			}
			return nil
		})
	}
	must.NoError(t, g.Wait())
	must.Len(t, 30, n.nodeObjects(t))
}
