// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

//go:build linux

package netpolicy

import (
	"bytes"
	"fmt"
	"io"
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
	"golang.org/x/sys/unix"
)

// testVM is a testNode whose allocation web has a VM. A network namespace stands
// for the guest. A pair of interfaces connects it to the one of web, as the
// runtime of the VMs does it with a real guest.
//
//	routed:  guest 192.0.0.2 -- vm0 192.0.0.1 [web, translates] webp 10.98.0.2 -- node
//	bridged: guest 10.98.0.2 -- vm0 [web, a bridge without an address] webp -- node
type testVM struct {
	*testNode
	guest   *testNetNS
	forward Forward
}

// testVMPort is a port of the guest that no policy of the tests allows.
const testVMPort = 22

var (
	testVMHostPort = fmt.Sprintf("10.96.0.1:%d", testHostPorts[1].host)
	guestAddr      = netip.MustParseAddr("192.0.0.2")
)

// eachForward calls f with a VM of each kind.
func eachForward(t *testing.T, f func(t *testing.T, vm *testVM)) {
	t.Helper()
	requireRootNftTests(t)
	for _, tc := range []struct {
		name    string
		forward Forward
	}{{"routed", ForwardRouted}, {"bridged", ForwardBridged}} {
		t.Run(tc.name, func(t *testing.T) {
			vm := newTestVM(t, tc.forward)
			if tc.forward == ForwardBridged {
				requireBridgeConntrack(t, vm.guest)
			}
			f(t, vm)
		})
	}
}

// requireBridgeConntrack skips the test if the kernel has no connection tracking
// for bridges (nf_conntrack_bridge). It looks in a namespace that needs no rules.
func requireBridgeConntrack(t *testing.T, ns *testNetNS) {
	t.Helper()
	conn, err := nftables.New(nftables.WithNetNSFd(int(ns.handle)))
	must.NoError(t, err)
	table := conn.AddTable(&nftables.Table{Name: "probe", Family: nftables.TableFamilyBridge})
	addConntrack(conn, conn.AddChain(&nftables.Chain{Name: "probe", Table: table}))
	if err := conn.Flush(); err != nil {
		t.Skipf("the kernel has no connection tracking for bridges: %v", err)
	}
	conn.DelTable(table)
	must.NoError(t, conn.Flush())
}

func newTestVM(t *testing.T, forward Forward) *testVM {
	t.Helper()
	runtime.LockOSThread()
	defer runtime.UnlockOSThread()
	vm := &testVM{testNode: newTestNode(t), forward: forward}

	orig, err := netns.Get()
	must.NoError(t, err)
	defer orig.Close()
	h, err := netns.New() // switches the thread
	must.NoError(t, err)
	must.NoError(t, netns.Set(orig))
	t.Cleanup(func() { h.Close() })
	vm.guest = &testNetNS{handle: h, path: fmt.Sprintf("/proc/%d/fd/%d", os.Getpid(), int(h))}

	// See newTestNode.
	proc := t.TempDir()
	must.NoError(t, unix.Mount("proc", proc, "proc", 0, ""))
	t.Cleanup(func() { _ = unix.Unmount(proc, unix.MNT_DETACH) })
	inNS(t, vm.web.handle, func() {
		if forward == ForwardRouted {
			for name, value := range map[string]string{"ip_forward": "1", "conf/all/send_redirects": "0", "conf/default/send_redirects": "0"} {
				must.NoError(t, os.WriteFile(filepath.Join(proc, "sys/net/ipv4", name), []byte(value), 0o644))
			}
			return
		}
		// Each frame meets one rule set. The files are there with br_netfilter only.
		for _, name := range []string{"bridge-nf-call-iptables", "bridge-nf-call-ip6tables"} {
			_ = os.WriteFile(filepath.Join(proc, "sys/net/bridge", name), []byte("0"), 0o644)
		}
	})

	web, err := netlink.NewHandleAt(vm.web.handle)
	must.NoError(t, err)
	defer web.Close()
	guest, err := netlink.NewHandleAt(vm.guest.handle)
	must.NoError(t, err)
	defer guest.Close()
	must.NoError(t, web.LinkAdd(&netlink.Veth{LinkAttrs: netlink.LinkAttrs{Name: VMInterface}, PeerName: "eth0",
		PeerNamespace: netlink.NsFd(int(vm.guest.handle))}))
	link := func(h *netlink.Handle, name string) netlink.Link {
		link, err := h.LinkByName(name)
		must.NoError(t, err)
		return link
	}
	up := func(h *netlink.Handle, link netlink.Link, gateways []string, cidrs ...string) {
		for _, cidr := range cidrs {
			addr, err := netlink.ParseAddr(cidr)
			must.NoError(t, err)
			addr.Flags = unix.IFA_F_NODAD
			must.NoError(t, h.AddrAdd(link, addr))
		}
		must.NoError(t, h.LinkSetUp(link))
		for _, gw := range gateways {
			must.NoError(t, h.RouteAdd(&netlink.Route{LinkIndex: link.Attrs().Index, Gw: net.ParseIP(gw)}))
		}
	}
	up(guest, link(guest, "lo"), nil)
	vm0, webp := link(web, VMInterface), link(web, vm.alloc().AllocInterface)
	if forward == ForwardRouted {
		up(web, vm0, nil, "192.0.0.1/29")
		up(guest, link(guest, "eth0"), []string{"192.0.0.1"}, "192.0.0.2/29")
		vm.translateGuest(t)
	} else {
		addrs, err := web.AddrList(webp, netlink.FAMILY_ALL)
		must.NoError(t, err)
		for _, addr := range addrs {
			if addr.Scope == unix.RT_SCOPE_UNIVERSE {
				must.NoError(t, web.AddrDel(webp, &addr))
			}
		}
		must.NoError(t, web.LinkAdd(&netlink.Bridge{LinkAttrs: netlink.LinkAttrs{Name: "vmbr"}}))
		bridge := link(web, "vmbr")
		must.NoError(t, web.LinkSetMaster(vm0, bridge))
		must.NoError(t, web.LinkSetMaster(webp, bridge))
		up(web, bridge, nil)
		up(web, vm0, nil)
		up(guest, link(guest, "eth0"), []string{"10.98.0.1", "fd98::1"}, "10.98.0.2/24", "fd98::2/64")
	}

	echo(t, vm.guest, "tcp", testPort, testVMPort)
	echo(t, vm.outside, "tcp", 9000, 9001)
	echo(t, vm.outside, "udp", 53, 5353)
	echo(t, vm.other, "tcp", 9000)
	return vm
}

// translateGuest writes the rules in the namespace of web that translate between
// the address of the allocation and the private one of the guest.
func (vm *testVM) translateGuest(t *testing.T) {
	t.Helper()
	conn, err := nftables.New(nftables.WithNetNSFd(int(vm.web.handle)))
	must.NoError(t, err)
	nat := conn.AddTable(&nftables.Table{Name: "vm", Family: nftables.TableFamilyIPv4})
	pre := conn.AddChain(&nftables.Chain{Name: "prerouting", Table: nat, Type: nftables.ChainTypeNAT,
		Hooknum: nftables.ChainHookPrerouting, Priority: nftables.ChainPriorityNATDest})
	addExprs(conn, pre, append(
		addrExprs(nat.Family, structs.NetworkPolicyDirectionEgress, netip.PrefixFrom(webAddr4, 32)),
		&expr.Immediate{Register: 1, Data: guestAddr.AsSlice()},
		&expr.NAT{Type: expr.NATTypeDestNAT, Family: unix.NFPROTO_IPV4, RegAddrMin: 1})...)
	post := conn.AddChain(&nftables.Chain{Name: "postrouting", Table: nat, Type: nftables.ChainTypeNAT,
		Hooknum: nftables.ChainHookPostrouting, Priority: nftables.ChainPriorityNATSource})
	// Also what the guest sends to the address of its own allocation.
	addExprs(conn, post, append(
		addrExprs(nat.Family, structs.NetworkPolicyDirectionIngress, netip.PrefixFrom(guestAddr, 32)),
		&expr.Masq{})...)
	must.NoError(t, conn.Flush())
}

func (vm *testVM) alloc() Alloc {
	alloc := vm.webAlloc("11111111-aaaa")
	alloc.AllocInterface = "webp"
	return alloc
}

func (vm *testVM) compile(t *testing.T, rules *structs.NetworkPolicyAllocRules) *Ruleset {
	t.Helper()
	addrs, err := vm.firewall().NodeAddrs(vm.alloc())
	must.NoError(t, err)
	rs, err := Compile(&Input{Namespace: "default", Rules: rules, NodeAddrs: addrs, Forward: vm.forward})
	must.NoError(t, err)
	return rs
}

// echo answers in the namespace with what it gets.
func echo(t *testing.T, ns *testNetNS, network string, ports ...int) {
	t.Helper()
	for _, port := range ports {
		var err error
		addr := fmt.Sprintf(":%d", port)
		if network == "udp" {
			var c net.PacketConn
			inNS(t, ns.handle, func() { c, err = net.ListenPacket(network, addr) })
			must.NoError(t, err)
			t.Cleanup(func() { c.Close() })
			go func() {
				buf := make([]byte, 16)
				for {
					n, from, err := c.ReadFrom(buf)
					if err != nil {
						return
					}
					_, _ = c.WriteTo(buf[:n], from)
				}
			}()
			continue
		}
		var l net.Listener
		inNS(t, ns.handle, func() { l, err = net.Listen(network, addr) })
		must.NoError(t, err)
		t.Cleanup(func() { l.Close() })
		go func() {
			for {
				c, err := l.Accept()
				if err != nil {
					return
				}
				go func() {
					defer c.Close()
					_, _ = io.Copy(c, c)
				}()
			}
		}()
	}
}

// answers reports whether what is sent over the connection comes back in time.
func answers(c net.Conn, wait time.Duration) bool {
	_ = c.SetDeadline(time.Now().Add(wait))
	if _, err := c.Write([]byte{'x'}); err != nil {
		return false
	}
	n, err := c.Read(make([]byte, 1))
	return n == 1 && err == nil
}

// connect returns a connection from the namespace, nil if there is none.
func connect(t *testing.T, from *testNetNS, network, addr string) net.Conn {
	t.Helper()
	var c net.Conn
	inNS(t, from.handle, func() {
		if conn, err := net.DialTimeout(network, addr, 500*time.Millisecond); err == nil {
			c = conn
		}
	})
	return c
}

// row is a way through the network and whether the policy of the test allows it.
type row struct {
	name    string
	from    *testNetNS
	network string
	addr    string
	allowed bool
}

func (r row) passes(t *testing.T) bool {
	t.Helper()
	c := connect(t, r.from, r.network, r.addr)
	if c == nil {
		return false
	}
	defer c.Close()
	return answers(c, 500*time.Millisecond)
}

func (r row) waitFor(t *testing.T, when string) {
	t.Helper()
	must.Wait(t, wait.InitialSuccess(wait.BoolFunc(func() bool { return r.passes(t) }),
		wait.Timeout(10*time.Second), wait.Gap(50*time.Millisecond)), must.Sprintf("%s: %s", when, r.name))
}

// check checks the rows with the policy of the test.
func check(t *testing.T, when string, rows []row) {
	t.Helper()
	for _, r := range rows {
		if r.allowed {
			r.waitFor(t, when)
		} else {
			must.False(t, r.passes(t), must.Sprintf("%s: %s", when, r.name))
		}
	}
}

// vmPolicy allows the guest to connect to the outside machine on port 9000 and to
// its name server, and the outside machine to connect to the guest on testPort.
func vmPolicy() *structs.NetworkPolicyAllocRules {
	outside := []*structs.NetworkPolicyPeer{{CIDR: []string{"10.96.0.2/32", "fd96::2/128"}}}
	return &structs.NetworkPolicyAllocRules{Policies: []*structs.NetworkPolicy{{
		Name: "vm", Namespace: "default",
		Ingress: []*structs.NetworkPolicyRule{{Peers: outside, Ports: []string{fmt.Sprintf("%d/tcp", testPort)}}},
		Egress:  []*structs.NetworkPolicyRule{{Peers: outside, Ports: []string{"9000/tcp", "53/udp"}}},
	}}}
}

func denyAll() *structs.NetworkPolicyAllocRules {
	return &structs.NetworkPolicyAllocRules{Policies: []*structs.NetworkPolicy{{Name: "deny", Namespace: "default",
		DefaultDeny: []string{structs.NetworkPolicyDirectionIngress, structs.NetworkPolicyDirectionEgress}}}}
}

func (vm *testVM) rows() []row {
	rows := []row{
		{"out, allowed", vm.guest, "tcp", "10.96.0.2:9000", true},
		{"out, the name server", vm.guest, "udp", "10.96.0.2:53", true},
		{"out, another port", vm.guest, "tcp", "10.96.0.2:9001", false},
		{"out, another port of udp", vm.guest, "udp", "10.96.0.2:5353", false},
		{"out, another machine", vm.guest, "tcp", "10.98.0.3:9000", false},
		{"in, allowed, by the port of the node", vm.outside, "tcp", hostPort4, true},
		{"in, allowed, at the address of the allocation", vm.outside, "tcp", direct4, true},
		{"in, another port, by the port of the node", vm.outside, "tcp", testVMHostPort, false},
		{"in, another machine", vm.other, "tcp", direct4, false},
		{"in, health check of the node", vm.ns, "tcp", fmt.Sprintf("10.98.0.2:%d", testVMPort), true},
	}
	if vm.forward == ForwardRouted {
		return append(rows,
			row{"the VM at the address of its allocation", vm.guest, "tcp", direct4, true},
			row{"a task of the allocation, allowed", vm.web, "tcp", "10.96.0.2:9000", true},
			row{"a task of the allocation, another port", vm.web, "tcp", "10.96.0.2:9001", false})
	}
	return append(rows,
		row{"in, allowed, IPv6", vm.outside, "tcp", direct6, true},
		row{"in, another port, IPv6", vm.outside, "tcp", fmt.Sprintf("[fd98::2]:%d", testVMPort), false})
}

// The policies hold for what the network namespace only forwards.
func TestForward_Table(t *testing.T) {
	eachForward(t, func(t *testing.T, vm *testVM) {
		rows := vm.rows()
		for _, r := range rows {
			r.waitFor(t, "without a policy")
		}
		// Alone: the table of the node would stop some of the rows too.
		rs := vm.compile(t, vmPolicy())
		must.NoError(t, applyNetNS(vm.alloc(), rs))
		check(t, "with the policy", rows)

		// Nobody knows the MAC of the other any more.
		vm.forgetNeighbors(t)
		must.NoError(t, vm.firewall().Apply(vm.alloc(), rs))
		check(t, "with the policy on the node too", slices.DeleteFunc(rows, func(r row) bool { return !r.allowed }))
	})
}

func (vm *testVM) forgetNeighbors(t *testing.T) {
	t.Helper()
	for _, ns := range []*testNetNS{vm.guest, vm.ns} {
		h, err := netlink.NewHandleAt(ns.handle)
		must.NoError(t, err)
		defer h.Close()
		for _, family := range []int{netlink.FAMILY_V4, netlink.FAMILY_V6} {
			neighbors, err := h.NeighList(0, family)
			must.NoError(t, err)
			for _, n := range neighbors {
				if n.State&(unix.NUD_NOARP|unix.NUD_PERMANENT) == 0 {
					_ = h.NeighDel(&n) // it can be gone by itself
				}
			}
		}
	}
}

// Ports that the rules of adminPolicy name, and one that they do not.
const (
	adminAllows    = 9101
	adminDenies    = 9102
	adminPasses    = 9103
	adminPassesToo = 9104
	adminNamesNot  = 9105
)

func portRule(action string, port int) *structs.NetworkPolicyRule {
	return &structs.NetworkPolicyRule{Action: action, Ports: []string{fmt.Sprintf("%d/tcp", port)}}
}

func adminPolicy() []*structs.AdminNetworkPolicy {
	rules := []*structs.NetworkPolicyRule{
		portRule(structs.NetworkPolicyActionAllow, adminAllows),
		portRule(structs.NetworkPolicyActionDeny, adminDenies),
		portRule(structs.NetworkPolicyActionPass, adminPasses),
		portRule(structs.NetworkPolicyActionPass, adminPassesToo),
	}
	return []*structs.AdminNetworkPolicy{{Name: "ops", Ingress: rules, Egress: rules}}
}

// adminRows are the ways to the ports, of which the policies block some: out of the
// guest, to it, and out of a task beside it, which is a container.
func (vm *testVM) adminRows(ports []int, blocked ...int) []row {
	var rows []row
	for _, p := range ports {
		allowed, out := !slices.Contains(blocked, p), fmt.Sprintf("10.96.0.2:%d", p)
		rows = append(rows,
			row{fmt.Sprintf("out, port %d", p), vm.guest, "tcp", out, allowed},
			row{fmt.Sprintf("in, port %d", p), vm.outside, "tcp", fmt.Sprintf("10.98.0.2:%d", p), allowed})
		if vm.forward == ForwardRouted {
			rows = append(rows, row{fmt.Sprintf("a task of the allocation, port %d", p), vm.web, "tcp", out, allowed})
		}
	}
	return rows
}

// Traffic that the rules of the administrator do not decide passes if no policy of
// the namespace isolates the VM, as for a container.
func TestForward_AdminLayerAlone(t *testing.T) {
	eachForward(t, func(t *testing.T, vm *testVM) {
		ports := []int{adminAllows, adminDenies, adminPasses, adminNamesNot}
		echo(t, vm.guest, "tcp", ports...)
		echo(t, vm.outside, "tcp", ports...)
		for _, r := range vm.adminRows(ports) {
			r.waitFor(t, "without a policy")
		}
		must.NoError(t, applyNetNS(vm.alloc(), vm.compile(t, &structs.NetworkPolicyAllocRules{AdminPolicies: adminPolicy()})))
		check(t, "with the policy", vm.adminRows(ports, adminDenies))
		counts, err := readCounters(vm.web.path, TableName, "")
		must.NoError(t, err)
		must.MapLen(t, 2, counts)
		for name, n := range counts {
			must.Positive(t, n, must.Sprint(name))
		}
	})
}

// What the administrator passes on is for the policy of the namespace, which allows
// one of the ports here, and also the one that the administrator denies.
func TestForward_AdminLayerFirst(t *testing.T) {
	eachForward(t, func(t *testing.T, vm *testVM) {
		ports := []int{adminAllows, adminDenies, adminPasses, adminPassesToo}
		echo(t, vm.guest, "tcp", ports...)
		echo(t, vm.outside, "tcp", ports...)
		for _, r := range vm.adminRows(ports) {
			r.waitFor(t, "without a policy")
		}
		allow := []*structs.NetworkPolicyRule{portRule("", adminDenies), portRule("", adminPasses)}
		must.NoError(t, applyNetNS(vm.alloc(), vm.compile(t, &structs.NetworkPolicyAllocRules{
			AdminPolicies: adminPolicy(),
			Policies:      []*structs.NetworkPolicy{{Name: "app", Namespace: "default", Ingress: allow, Egress: allow}},
		})))
		check(t, "with the policies", vm.adminRows(ports, adminDenies, adminPassesToo))
	})
}

// A datagram in fragments, of which only the first one has the ports, passes or
// not as a whole.
func TestForward_Fragments(t *testing.T) {
	eachForward(t, func(t *testing.T, vm *testVM) {
		passes := func(addr string) bool {
			c := connect(t, vm.guest, "udp", addr)
			must.NotNil(t, c)
			defer c.Close()
			_ = c.SetDeadline(time.Now().Add(500 * time.Millisecond))
			_, err := c.Write(make([]byte, 4000))
			must.NoError(t, err)
			_, err = c.Read(make([]byte, 16)) // echo sends the first bytes back
			return err == nil
		}
		waitFor := func(addr, when string) {
			must.Wait(t, wait.InitialSuccess(wait.BoolFunc(func() bool { return passes(addr) }),
				wait.Timeout(10*time.Second), wait.Gap(50*time.Millisecond)), must.Sprint(when))
		}
		const allowed, other = "10.96.0.2:53", "10.96.0.2:5353"
		waitFor(allowed, "without a policy")
		waitFor(other, "without a policy")
		must.NoError(t, applyNetNS(vm.alloc(), vm.compile(t, vmPolicy())))
		waitFor(allowed, "with the policy")
		must.False(t, passes(other))
	})
}

// A rule for all addresses of a family matches that family, also in a table of
// the family bridge, where "meta nfproto" is another value.
func TestForward_WholeFamily(t *testing.T) {
	eachForward(t, func(t *testing.T, vm *testVM) {
		rows := []row{
			{"IPv4", vm.guest, "tcp", "10.96.0.2:9000", true},
			{"IPv4, another port", vm.guest, "tcp", "10.96.0.2:9001", false},
		}
		if vm.forward == ForwardBridged {
			rows = append(rows,
				row{"IPv6", vm.guest, "tcp", "[fd96::2]:9000", true},
				row{"IPv6, another port", vm.guest, "tcp", "[fd96::2]:9001", false})
		}
		for _, r := range rows {
			r.waitFor(t, "without a policy")
		}
		must.NoError(t, applyNetNS(vm.alloc(), vm.compile(t, egressTo("0.0.0.0/0", "::/0"))))
		check(t, "with the policy", append(rows,
			row{"in, which no policy restricts", vm.other, "tcp", direct4, true}))
	})
}

// egressTo allows connections to port 9000 of the prefixes.
func egressTo(cidrs ...string) *structs.NetworkPolicyAllocRules {
	return &structs.NetworkPolicyAllocRules{Policies: []*structs.NetworkPolicy{{Name: "egress", Namespace: "default",
		Egress: []*structs.NetworkPolicyRule{{Peers: []*structs.NetworkPolicyPeer{{CIDR: cidrs}}, Ports: []string{"9000/tcp"}}}}}}
}

// A connection stays open when the rules change and would not allow it any more.
func TestForward_OpenStream(t *testing.T) {
	eachForward(t, func(t *testing.T, vm *testVM) {
		out := row{"out", vm.guest, "tcp", "10.96.0.2:9000", true}
		in := row{"in", vm.outside, "tcp", hostPort4, true}
		fw := vm.firewall()
		must.NoError(t, fw.Apply(vm.alloc(), vm.compile(t, vmPolicy())))
		var streams []net.Conn
		for _, r := range []row{out, in} {
			r.waitFor(t, "with the policy")
			c := connect(t, r.from, r.network, r.addr)
			must.NotNil(t, c)
			defer c.Close()
			must.True(t, answers(c, 10*time.Second), must.Sprint(r.name))
			streams = append(streams, c)
		}

		must.NoError(t, fw.Apply(vm.alloc(), vm.compile(t, denyAll())))
		must.False(t, out.passes(t))
		must.False(t, in.passes(t))
		for i, c := range streams {
			must.True(t, answers(c, 10*time.Second), must.Sprint(i))
		}
	})
}

func TestForward_CountersCountTheGuest(t *testing.T) {
	eachForward(t, func(t *testing.T, vm *testVM) {
		out := row{"out", vm.guest, "tcp", "10.96.0.2:9000", false}
		in := row{"in", vm.other, "tcp", direct4, false} // the node does not forward it
		out.waitFor(t, "without a policy")
		in.waitFor(t, "without a policy")
		fw := vm.firewall()
		must.NoError(t, fw.Apply(vm.alloc(), vm.compile(t, denyAll())))

		before, err := fw.ReadCounters(vm.alloc())
		must.NoError(t, err)
		must.MapLen(t, 2, before)
		must.False(t, out.passes(t))
		between, err := fw.ReadCounters(vm.alloc())
		must.NoError(t, err)
		must.Greater(t, before["egress_default"], between["egress_default"])
		must.False(t, in.passes(t))
		after, err := fw.ReadCounters(vm.alloc())
		must.NoError(t, err)
		must.Greater(t, between["ingress_default"], after["ingress_default"])
	})
}

// Rules for the VM that are gone are noticed, also when no ingress rule of the
// node is, and are written again.
func TestForward_Applied(t *testing.T) {
	eachForward(t, func(t *testing.T, vm *testVM) {
		fw, alloc := vm.firewall(), vm.alloc()
		notAllowed := row{"out", vm.guest, "tcp", "10.96.0.2:9001", false}
		notAllowed.waitFor(t, "without a policy")
		conn, err := nftables.New(nftables.WithNetNSFd(int(vm.web.handle)))
		must.NoError(t, err)

		for name, rules := range map[string]*structs.NetworkPolicyAllocRules{"both directions": vmPolicy(), "egress": egressTo("0.0.0.0/0")} {
			rs := vm.compile(t, rules)
			table := forwardTable(rs)

			// Nothing passes from any other interface to another one.
			must.NoError(t, fw.Apply(alloc, rs))
			chains, err := conn.ListChainsOfTableFamily(table.Family)
			must.NoError(t, err)
			i := slices.IndexFunc(chains, func(c *nftables.Chain) bool { return c.Name == vmForwardChainName })
			must.NonNegative(t, i)
			must.Eq(t, nftables.ChainPolicyDrop, *chains[i].Policy)
			for what, remove := range map[string]func(){
				"chain": func() {
					chain := &nftables.Chain{Name: vmForwardChainName, Table: table}
					conn.FlushChain(chain)
					conn.DelChain(chain)
				},
				"table": func() { conn.DelTable(table) },
			} {
				must.NoError(t, fw.Apply(alloc, rs))
				applied, err := fw.Applied(alloc, rs)
				must.NoError(t, err)
				must.True(t, applied, must.Sprint(name, what))

				remove()
				must.NoError(t, conn.Flush())
				applied, err = fw.Applied(alloc, rs)
				must.NoError(t, err)
				must.False(t, applied, must.Sprint(name, what))
			}
			must.NoError(t, fw.Apply(alloc, rs))
			must.False(t, notAllowed.passes(t), must.Sprint(name))
		}
	})
}

// Without a policy nothing is left, in both families.
func TestForward_Removed(t *testing.T) {
	eachForward(t, func(t *testing.T, vm *testVM) {
		fw := vm.firewall()
		out := row{"out", vm.guest, "tcp", "10.96.0.2:9000", true}
		out.waitFor(t, "without a policy")
		must.NoError(t, fw.Apply(vm.alloc(), vm.compile(t, denyAll())))
		must.False(t, out.passes(t))
		must.NoError(t, fw.Apply(vm.alloc(), nil))
		out.waitFor(t, "after the policy")

		conn, err := nftables.New(nftables.WithNetNSFd(int(vm.web.handle)))
		must.NoError(t, err)
		tables, err := conn.ListTables()
		must.NoError(t, err)
		must.False(t, slices.ContainsFunc(tables, func(t *nftables.Table) bool { return t.Name == TableName }))
	})
}

// The announcement of a MAC (RARP) passes the rules of a bridge. Other frames that
// are not IP do not, and none with the tag of a VLAN.
func TestForward_AnnouncementOfAMAC(t *testing.T) {
	requireRootNftTests(t)
	vm := newTestVM(t, ForwardBridged)
	requireBridgeConntrack(t, vm.guest)

	// The last byte of the sender says which frame it is: a receiver does not see
	// the tag.
	sender := []byte{0x52, 0x54, 0, 0, 0}
	const announcement = 3
	vlan := []uint16{unix.ETH_P_8021Q, 5}
	frames := [][]uint16{
		{0x88b5}, // for experiments
		append(vlan[:2:2], unix.ETH_P_RARP),
		append(vlan[:2:2], unix.ETH_P_IP),
		announcement: {unix.ETH_P_RARP},
	}

	send := packetSocket(t, vm.guest, "eth0")
	receive := packetSocket(t, vm.other, "otherp")
	// received sends all frames until an announcement arrives, the last of them,
	// and returns those that arrived. They keep their order.
	received := func() []byte {
		var out []byte
		buf := make([]byte, 2048)
		for deadline := time.Now().Add(10 * time.Second); time.Now().Before(deadline); {
			for i, types := range frames {
				frame := slices.Concat([]byte{0xff, 0xff, 0xff, 0xff, 0xff, 0xff}, sender, []byte{byte(i)})
				for _, typ := range types {
					frame = append(frame, binaryutil.BigEndian.PutUint16(typ)...)
				}
				_, err := unix.Write(send, append(frame, make([]byte, 46)...))
				must.NoError(t, err)
			}
			for {
				n, err := unix.Read(receive, buf)
				if err != nil {
					break // nothing more for now
				}
				if n < 14 || !bytes.Equal(buf[6:11], sender) {
					continue
				}
				out = append(out, buf[11])
				if buf[11] == announcement {
					return out
				}
			}
		}
		t.Fatal("no announcement arrived")
		return nil
	}
	must.Wait(t, wait.InitialSuccess(wait.BoolFunc(func() bool { return bytes.Equal([]byte{0, 1, 2, announcement}, received()) }),
		wait.Timeout(10*time.Second), wait.Gap(50*time.Millisecond)), must.Sprint("without a policy"))
	must.NoError(t, applyNetNS(vm.alloc(), vm.compile(t, denyAll())))
	for { // what was under way
		if _, err := unix.Read(receive, make([]byte, 2048)); err != nil {
			break
		}
	}
	must.Eq(t, []byte{announcement}, received())
}

// packetSocket returns a socket for the frames of an interface. A read ends after
// a moment without one.
func packetSocket(t *testing.T, ns *testNetNS, name string) int {
	t.Helper()
	var fd, index int
	all := binaryutil.NativeEndian.Uint16(binaryutil.BigEndian.PutUint16(unix.ETH_P_ALL))
	inNS(t, ns.handle, func() {
		link, err := net.InterfaceByName(name)
		must.NoError(t, err)
		index = link.Index
		fd, err = unix.Socket(unix.AF_PACKET, unix.SOCK_RAW|unix.SOCK_CLOEXEC, int(all))
		must.NoError(t, err)
	})
	t.Cleanup(func() { _ = unix.Close(fd) })
	must.NoError(t, unix.Bind(fd, &unix.SockaddrLinklayer{Protocol: all, Ifindex: index}))
	must.NoError(t, unix.SetsockoptTimeval(fd, unix.SOL_SOCKET, unix.SO_RCVTIMEO, &unix.Timeval{Usec: 100_000}))
	return fd
}

// The rules of a VM name the interface of the allocation. Without it they would
// not hold for anything.
func TestFirewall_VMNeedsTheInterface(t *testing.T) {
	rs, err := Compile(&Input{Namespace: "default", Rules: denyAll(), Forward: ForwardRouted})
	must.NoError(t, err)
	fw, alloc := &Firewall{NodeNS: "/does/not/exist"}, Alloc{ID: "11111111-aaaa", NSPath: "/does/not/exist"}
	must.ErrorContains(t, fw.Apply(alloc, rs), "interface of the allocation is not known")
}
