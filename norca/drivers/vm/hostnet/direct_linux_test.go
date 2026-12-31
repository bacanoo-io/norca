// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package hostnet

import (
	"bufio"
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"net"
	"net/netip"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/bacanoo-io/norca/norca/client/allocrunner/netpolicy"
	"github.com/bacanoo-io/norca/norca/drivers/vm/virt"
	"github.com/bacanoo-io/norca/norca/drivers/vm/virt/virttest"
	"github.com/bacanoo-io/norca/norca/norca/structs"
	"github.com/containernetworking/plugins/pkg/ns"
	"github.com/google/nftables"
	"github.com/google/nftables/expr"
	"github.com/hashicorp/go-hclog"
	"github.com/shoenig/test/must"
	"github.com/vishvananda/netlink"
	"golang.org/x/sys/unix"
)

// The tests of a guest that takes over the address of a CNI plugin. The interfaces are
// made as the plugins bridge, ptp, macvlan and ipvlan make them.

// direct is the card of a VM that takes over the address of the allocation. The wanted
// MAC does not count.
func (a *testAlloc) direct(name string) *virt.CardConfig {
	c := a.config(name, macB)
	c.Mode = virt.CardDirect
	return c
}

func (h *testHost) hasIPv6() bool {
	_, err := os.Stat(filepath.Join(h.proc, "sys/net/ipv6"))
	return err == nil
}

// interfaceMAC returns the MAC of an interface.
func interfaceMAC(t *testing.T, n ns.NetNS, name string) mac {
	t.Helper()
	var m mac
	in(t, n, func(l *netlink.Handle) error {
		link, err := l.LinkByName(name)
		if err == nil {
			m = mac(link.Attrs().HardwareAddr)
		}
		return err
	})
	return m
}

const (
	nodeAddr6 = "fd00:98::1"
	ownAddr6  = "fd00:98::2"
)

// giveIPv6 gives the allocation and the node addresses of IPv6.
func (h *testHost) giveIPv6(t *testing.T, a *testAlloc) {
	t.Helper()
	if !h.hasIPv6() {
		t.Skip("the kernel has no IPv6")
	}
	in(t, h.node, func(l *netlink.Handle) error { return addAddr(l, "br0", nodeAddr6+"/64", 0, 0) })
	h.giveIPv6At(t, a, ownAddr6)
}

func (h *testHost) giveIPv6At(t *testing.T, a *testAlloc, addr string) {
	t.Helper()
	in(t, a, func(l *netlink.Handle) error {
		return errors.Join(addAddr(l, "eth0", addr+"/64", 0, 0), l.RouteAdd(&netlink.Route{Gw: net.ParseIP(nodeAddr6)}))
	})
}

func addAddr(l *netlink.Handle, name, cidr string, valid, preferred int) error {
	link, err := l.LinkByName(name)
	if err != nil {
		return err
	}
	addr, err := netlink.ParseAddr(cidr)
	if err != nil {
		return err
	}
	addr.ValidLft, addr.PreferedLft = valid, preferred
	if addr.IP.To4() == nil {
		addr.Flags = unix.IFA_F_NODAD
	}
	return l.AddrAdd(link, addr)
}

// waitForIPv6 waits until eth0 has its own address of the link, and all addresses are
// good. The kernel does that in the background.
func (h *testHost) waitForIPv6(t *testing.T, n ns.NetNS) {
	t.Helper()
	eventually(t, "the addresses of IPv6", func() error {
		return inNetwork(n, func(l *netlink.Handle) error {
			if off, err := os.ReadFile(filepath.Join(h.proc, "sys/net", disableIPv6("eth0"))); err != nil || strings.TrimSpace(string(off)) != "0" {
				return nil
			}
			link, err := l.LinkByName("eth0")
			if err != nil {
				return err
			}
			k := &Network{proc: h.proc} // without it there is no IPv6
			addresses, err := k.addressesOf(link.Attrs().Index)
			if err != nil {
				return err
			}
			own := false
			for _, a := range addresses {
				own = own || a.prefix.Addr().Is6() && a.prefix.Addr().IsLinkLocalUnicast()
				if a.flags&flagTentative != 0 {
					return fmt.Errorf("the kernel still asks if %s is free", a.prefix)
				}
			}
			if !own {
				return errors.New("eth0 has no address of the link")
			}
			return hasRoutesOfAddresses(k, link)
		})
	})
}

// hasRoutesOfAddresses returns an error while the kernel has not made the route to each
// address of IPv6 that an interface has. It needs a moment, also for one that is good at
// once.
func hasRoutesOfAddresses(k *Network, link netlink.Link) error {
	index := link.Attrs().Index
	if link.Attrs().Flags&net.FlagUp == 0 {
		return nil // there are none
	}
	addresses, err := k.addressesOf(index)
	if err != nil {
		return err
	}
	routes, err := k.routesOf(index)
	if err != nil {
		return err
	}
	for _, a := range addresses {
		own := a.prefix.Addr()
		if own.Is6() && a.flags&flagTentative == 0 && !slices.ContainsFunc(routes, func(r *route) bool {
			return r.table == tableLocal && r.dest == netip.PrefixFrom(own, 128)
		}) {
			return fmt.Errorf("no route to the own address %s", own)
		}
	}
	return nil
}

// exact is all of an interface and its network that a card changes, in the order of the
// kernel and with all that the kernel says about it.
func (h *testHost) exact(t *testing.T, n ns.NetNS) []string {
	t.Helper()
	k := &Network{proc: h.proc}
	eventually(t, "the routes of the addresses", func() error {
		return inNetwork(n, func(l *netlink.Handle) error {
			link, err := l.LinkByName("eth0")
			if err != nil {
				return err
			}
			return hasRoutesOfAddresses(k, link)
		})
	})
	var out []string
	in(t, n, func(l *netlink.Handle) error {
		link, err := l.LinkByName("eth0")
		if err != nil {
			return err
		}
		a := link.Attrs()
		master := "" // by its name, because a new bridge has another index
		if a.MasterIndex != 0 {
			bridge, err := l.LinkByIndex(a.MasterIndex)
			if err != nil {
				return err
			}
			master = bridge.Attrs().Name
		}
		out = append(out, fmt.Sprintf("%s %d %s mtu %d master %q up %t", a.Name, a.Index, a.HardwareAddr, a.MTU, master, a.Flags&net.FlagUp != 0))
		addresses, err := k.addressesOf(a.Index)
		if err != nil {
			return err
		}
		for _, a := range addresses {
			out = append(out, fmt.Sprintf("address %s flags %#x ends %t others %x", a.prefix, a.flags, a.ends(),
				a.attrs.without(addressLifetimes).message(nil)))
		}
		routes, err := k.routesOf(a.Index)
		if err != nil {
			return err
		}
		var local []string
		for _, r := range routes {
			text := fmt.Sprintf("route %s by %s table %d metric %d protocol %d ends %t others %x", r.dest, r.via, r.table, r.metric,
				r.protocol, r.expires != forever, r.attrs.message(r.head))
			if r.table == tableLocal {
				local = append(local, text) // each has another target, so the order says nothing
			} else {
				out = append(out, text)
			}
		}
		slices.Sort(local)
		out = append(out, local...)
		for _, head := range []func(byte) []byte{allNeighbors, allProxies} {
			messages, err := k.list(unix.RTM_GETNEIGH, unix.RTM_NEWNEIGH, head)
			if err != nil {
				return err
			}
			var hand []string
			for _, m := range messages {
				if n, err := readNeighbor(m); err != nil {
					return err
				} else if n.hand || n.proxy {
					hand = append(hand, fmt.Sprintf("neighbor %s at %x proxy %t", n.addr, n.attrs.get(neighborMAC), n.proxy))
				}
			}
			slices.Sort(hand)
			out = append(out, hand...)
		}
		for _, s := range append([]setting{{name: disableIPv6("eth0")}}, directSettings...) {
			value, err := os.ReadFile(filepath.Join(h.proc, "sys/net", s.name))
			if err != nil && !os.IsNotExist(err) {
				return err
			}
			out = append(out, fmt.Sprintf("setting %s %s", s.name, strings.TrimSpace(string(value))))
		}
		return nil
	})
	return append(out, h.snapshot(t, n)...)
}

// furnish gives the interface of an allocation all that a plugin or an operator can give
// it.
func (h *testHost) furnish(t *testing.T, a *testAlloc) {
	t.Helper()
	in(t, a, func(l *netlink.Handle) error {
		link, err := l.LinkByName("eth0")
		if err != nil {
			return err
		}
		index := link.Attrs().Index
		for _, cidr := range []string{"10.98.0.102/24", "10.77.0.2/16", "10.98.0.101/24"} { // two are secondary ones
			if err := addAddr(l, "eth0", cidr, 0, 0); err != nil {
				return err
			}
		}
		if err := addAddr(l, "eth0", "10.78.0.2/16", 5000, 4000); err != nil {
			return err
		}
		cidr := func(s string) *net.IPNet { _, n, _ := net.ParseCIDR(s); return n }
		for _, r := range []*netlink.Route{
			{Dst: cidr("10.50.0.0/16"), Gw: net.ParseIP("10.98.0.9"), Priority: 50},
			{Dst: cidr("10.50.0.0/16"), Gw: net.ParseIP("10.98.0.8"), Priority: 50},
			{Dst: cidr("10.50.0.0/16"), Gw: net.ParseIP("10.98.0.7"), Priority: 20, MTU: 1300},
			{Dst: cidr("10.51.0.0/16"), LinkIndex: index, Scope: netlink.SCOPE_LINK, Src: net.ParseIP("10.77.0.2")},
			{Dst: cidr("10.52.0.0/16"), Gw: net.ParseIP("169.254.1.1"), LinkIndex: index, Flags: int(netlink.FLAG_ONLINK)},
			{Dst: cidr("10.53.0.0/16"), MultiPath: []*netlink.NexthopInfo{
				{LinkIndex: index, Gw: net.ParseIP("10.98.0.6"), Hops: 2}, {LinkIndex: index, Gw: net.ParseIP("10.77.0.6")}}},
			{Dst: cidr("0.0.0.0/0"), Gw: net.ParseIP("10.77.0.1"), Table: 100, Src: net.ParseIP("10.77.0.2")},
			{Dst: cidr("0.0.0.0/0"), Gw: net.ParseIP("10.77.0.1"), Priority: 900},
			{Dst: cidr("10.60.0.0/16"), Type: unix.RTN_UNREACHABLE},
		} {
			if err := l.RouteAppend(r); err != nil {
				return fmt.Errorf("%s: %w", r, err)
			}
		}
		// The plugin does not want this one of the kernel. NOWHERE is any scope, and without
		// it the kernel finds only a route with a gateway.
		if err := l.RouteDel(&netlink.Route{Dst: cidr("10.77.0.0/16"), LinkIndex: index, Scope: netlink.SCOPE_NOWHERE}); err != nil {
			return err
		}
		for _, n := range []*netlink.Neigh{
			{LinkIndex: index, State: unix.NUD_PERMANENT, IP: net.ParseIP("10.98.0.9"), HardwareAddr: net.HardwareAddr{2, 1, 1, 1, 1, 9}},
			{LinkIndex: index, Flags: unix.NTF_PROXY, IP: net.ParseIP("10.98.0.200")},
		} {
			if err := l.NeighSet(n); err != nil {
				return fmt.Errorf("%s: %w", n, err)
			}
		}
		if !h.hasIPv6() {
			return nil
		}
		for _, cidr := range []string{ownAddr6 + "/64", "fd00:98::9/64", "fd00:99::2/64"} {
			if err := addAddr(l, "eth0", cidr, 0, 0); err != nil {
				return err
			}
		}
		if err := addAddr(l, "eth0", "fd00:97::2/64", 5000, 4000); err != nil {
			return err
		}
		for _, r := range []*netlink.Route{
			{Dst: cidr("::/0"), Gw: net.ParseIP(nodeAddr6), LinkIndex: index},
			{Dst: cidr("fd00:50::/64"), Gw: net.ParseIP("fd00:98::7"), LinkIndex: index, Src: net.ParseIP(ownAddr6), Priority: 77},
			{Dst: cidr("fd00:51::/64"), LinkIndex: index},
			{Dst: cidr("fd00:60::/64"), Type: unix.RTN_BLACKHOLE},
		} {
			if err := l.RouteAdd(r); err != nil {
				return fmt.Errorf("%s: %w", r, err)
			}
		}
		return l.NeighSet(&netlink.Neigh{LinkIndex: index, State: unix.NUD_PERMANENT, IP: net.ParseIP("fd00:98::7"),
			HardwareAddr: net.HardwareAddr{2, 1, 1, 1, 1, 7}})
	})
	h.waitForIPv6(t, a)
	// From now on the kernel asks for each new address, as it does for the plugins.
	h.setIfThere(t, a, "ipv6/conf/eth0/accept_dad", "1")
}

// checkAsPlugin looks at the interface as the plugins bridge and ptp do it for CHECK.
func checkAsPlugin(t *testing.T, a *testAlloc, hw mac, cidrs ...string) {
	t.Helper()
	in(t, a, func(l *netlink.Handle) error {
		link, err := l.LinkByName("eth0")
		if err != nil {
			return err
		}
		if link.Type() != "veth" || mac(link.Attrs().HardwareAddr) != hw {
			return fmt.Errorf("eth0 is a %s with the MAC %s", link.Type(), link.Attrs().HardwareAddr)
		}
		addrs, err := l.AddrList(link, netlink.FAMILY_ALL)
		if err != nil {
			return err
		}
		for _, cidr := range cidrs {
			want, err := netlink.ParseAddr(cidr)
			if err != nil {
				return err
			}
			if !slices.ContainsFunc(addrs, want.Equal) {
				return fmt.Errorf("eth0 does not have %s", cidr)
			}
			_, network, _ := net.ParseCIDR(cidr)
			routes, err := l.RouteListFiltered(netlink.FAMILY_V4, &netlink.Route{Dst: network}, netlink.RT_FILTER_DST)
			if err != nil || len(routes) == 0 {
				return fmt.Errorf("no route to %s: %w", network, err)
			}
		}
		routes, err := l.RouteListFiltered(netlink.FAMILY_V4, &netlink.Route{Gw: net.ParseIP(bridgeAddr)}, netlink.RT_FILTER_DST|netlink.RT_FILTER_GW)
		if err != nil || len(routes) == 0 {
			return fmt.Errorf("no default route: %w", err)
		}
		return nil
	})
}

// wire is the end of the pair at the node: what leaves the allocation and what comes to
// it.
type wire struct {
	conn *os.File
	link string

	mu   sync.Mutex
	got  [][]byte
	mark int
}

func (h *testHost) wire(t *testing.T, a *testAlloc) *wire {
	t.Helper()
	w := &wire{link: a.link}
	in(t, h.node, func(l *netlink.Handle) error {
		link, err := l.LinkByName(a.link)
		if err != nil {
			return err
		}
		fd, err := unix.Socket(unix.AF_PACKET, unix.SOCK_RAW|unix.SOCK_CLOEXEC|unix.SOCK_NONBLOCK, 0)
		if err != nil {
			return err
		}
		w.conn = os.NewFile(uintptr(fd), "wire")
		if err := unix.SetsockoptInt(fd, unix.SOL_PACKET, unix.PACKET_IGNORE_OUTGOING, 1); err != nil {
			return err
		}
		return unix.Bind(fd, &unix.SockaddrLinklayer{Ifindex: link.Attrs().Index,
			Protocol: binary.NativeEndian.Uint16(binary.BigEndian.AppendUint16(nil, unix.ETH_P_ALL))})
	})
	var done sync.WaitGroup
	done.Go(func() {
		buf := make([]byte, 1<<16)
		for {
			n, err := w.conn.Read(buf)
			if err != nil {
				return
			}
			w.mu.Lock()
			w.got = append(w.got, slices.Clone(buf[:n]))
			w.mu.Unlock()
		}
	})
	t.Cleanup(func() {
		w.conn.Close()
		done.Wait()
	})
	return w
}

func (w *wire) sees(f func(frame []byte) bool) bool {
	w.mu.Lock()
	defer w.mu.Unlock()
	return slices.ContainsFunc(w.got, f)
}

func has(part []byte) func([]byte) bool {
	return func(f []byte) bool { return bytes.Contains(f, part) }
}

// passes sends a frame of the guest and says if it leaves the allocation. A good frame
// that follows shows when that is decided.
func (w *wire) passes(t *testing.T, vm *testVM, addr string, f []byte) bool {
	t.Helper()
	w.mark++
	text := fmt.Sprintf("mark %d.", w.mark)
	vm.send(t, f)
	eventually(t, text, func() error {
		vm.send(t, frame(macB, vm.mac, etherIPv4, packet(addr, bridgeAddr, 9999, text)))
		time.Sleep(time.Millisecond)
		if !w.sees(has([]byte(text))) {
			return errors.New("not seen")
		}
		return nil
	})
	body := f[etherLen:]
	if f[12] == 0x81 {
		body = f[etherLen+4:] // the kernel takes the tag off
	}
	return w.sees(has(body))
}

// arrives is passes for the other way.
func (w *wire) arrives(t *testing.T, vm *testVM, addr string, f []byte) bool {
	t.Helper()
	w.mark++
	text := fmt.Sprintf("mark %d.", w.mark)
	write := func(f []byte) {
		if _, err := w.conn.Write(f); err != nil {
			t.Errorf("failed to send: %v", err)
		}
	}
	write(f)
	eventually(t, text, func() error {
		write(frame(vm.mac, macB, etherIPv4, packet(bridgeAddr, addr, 9999, text)))
		time.Sleep(time.Millisecond)
		if !vm.sees(has([]byte(text))) {
			return errors.New("not seen")
		}
		return nil
	})
	return vm.sees(has(f[etherLen:]))
}

// The guest is in the network with the address and the MAC of the plugin, and gets the
// address by DHCP. The way in and out is that of the allocation.
func TestDirect_GuestHasTheAddressOfThePlugin(t *testing.T) {
	h := newTestHost(t)
	a, other := h.alloc(t), h.alloc(t)
	listen(t, h.outside, "outside", 9000)
	listen(t, h.node, "node", 9000)
	listen(t, other, "other", webPort)
	h.set(t, a, map[string]string{"ipv4/ip_forward": "1"})
	for _, s := range directSettings[2:] {
		h.setIfThere(t, a, s.name, "1")
	}
	hw := interfaceMAC(t, a, "eth0")

	n := h.network(t)
	conn := mustConnect(t, n, a.direct("a"))
	must.Eq(t, virt.Card{Name: "main", Device: conn.Card.Device, MAC: net.HardwareAddr(hw[:]).String(), MTU: testMTU}, conn.Card)
	must.NotEq(t, hw, interfaceMAC(t, a, "eth0"))
	in(t, a, func(l *netlink.Handle) error {
		addrs, err := l.AddrList(nil, netlink.FAMILY_ALL)
		if err != nil {
			return err
		}
		for _, addr := range addrs {
			if !addr.IP.IsLoopback() {
				return fmt.Errorf("the namespace has the address %s", addr)
			}
		}
		for name, want := range map[string]string{
			"ipv4/ip_forward": "0", "bridge/bridge-nf-call-iptables": "0", "bridge/bridge-nf-call-ip6tables": "0", "bridge/bridge-nf-call-arptables": "0",
			disableIPv6("eth0"): "1", disableIPv6(guestInterface): "1", disableIPv6(bridgeInterface): "1",
		} {
			got, err := os.ReadFile(filepath.Join(h.proc, "sys/net", name))
			if os.IsNotExist(err) && name != "ipv4/ip_forward" {
				continue // the kernel has no IPv6 or no br_netfilter
			}
			if err != nil {
				return err
			}
			if strings.TrimSpace(string(got)) != want {
				return fmt.Errorf("%s is %s", name, got)
			}
		}
		return nil
	})

	vm := h.guest(t, conn)
	answer := askForLease(t, vm)
	must.EqOp(t, a.addr, answer.yours.String())
	must.Eq(t, []byte{255, 255, 255, 0}, answer.options[optMask])
	must.Eq(t, netip.MustParseAddr(bridgeAddr).AsSlice(), answer.options[optRouter])
	must.Eq(t, []byte{testMTU >> 8, testMTU & 0xff}, answer.options[optMTU])
	must.MapNotContainsKey(t, answer.options, optRoutes)

	reaches(t, h.outside, fmt.Sprintf("%s:%d", hostAddr, a.hostPort), "a sees "+outsideAddr)
	reaches(t, h.node, fmt.Sprintf("%s:%d", a.addr, webPort), "a sees "+bridgeAddr)
	reaches(t, other, fmt.Sprintf("%s:%d", a.addr, webPort), "a sees "+other.addr)
	reaches(t, vm, outsideAddr+":9000", "outside sees "+hostAddr)
	reaches(t, vm, bridgeAddr+":9000", "node sees "+a.addr)
	reaches(t, vm, fmt.Sprintf("%s:%d", other.addr, webPort), "other sees "+a.addr)
	got := counters(t, a)
	must.Zero(t, got[counterWrongSender])
	must.Zero(t, got[counterAsRouter])

	// More than one packet, and packets of full size.
	c, r, _, err := dial(h.outside, fmt.Sprintf("%s:%d", hostAddr, a.hostPort), 0)
	must.NoError(t, err)
	defer c.Close()
	must.NoError(t, c.SetDeadline(time.Now().Add(20*time.Second)))
	sent := bytes.Repeat([]byte("0123456789abcdef"), 1<<16)
	go func() { _, _ = c.Write(sent) }()
	echo := make([]byte, len(sent))
	_, err = io.ReadFull(r, echo)
	must.NoError(t, err)
	must.True(t, bytes.Equal(sent, echo))

	// The interface is that of the plugin again.
	must.NoError(t, n.Disconnect(t.Context(), conn))
	checkAsPlugin(t, a, hw, a.addr+"/24")
	reaches(t, a, outsideAddr+":9000", "outside sees "+hostAddr)
}

func ip6Packet(source, dest string, next byte, body []byte) []byte {
	head := []byte{0x60, 0, 0, 0, byte(len(body) >> 8), byte(len(body)), next, 255}
	return slices.Concat(head, netip.MustParseAddr(source).AsSlice(), netip.MustParseAddr(dest).AsSlice(), body)
}

// A guest sends nothing with the MAC or the address of another one, and nothing that
// makes it a router or a DHCP server in the network of the operator.
func TestDirect_WrongSender(t *testing.T) {
	const own = "10.98.0.2"
	udp := func(from, to uint16, text string) []byte {
		b := binary.BigEndian.AppendUint16(nil, from)
		b = binary.BigEndian.AppendUint16(b, to)
		b = binary.BigEndian.AppendUint16(b, uint16(8+len(text)))
		return append(append(b, 0, 0), text...)
	}
	rarp := func(hw mac) []byte {
		b := arp(3, hw, "0.0.0.0", "0.0.0.0")
		copy(b[18:], hw[:])
		return b
	}
	about := func(kind byte, target string) []byte {
		return append([]byte{kind, 0, 0, 0, 0x60, 0, 0, 0}, netip.MustParseAddr(target).AsSlice()...)
	}
	icmp := func(kind byte) []byte { return []byte{kind, 0, 0, 0, 1, 2, 0, 9, 10, 98, 0, 2, 0, 0, 0, 7} }
	router := []byte{134, 0, 0, 0, 64, 0, 7, 8, 0, 0, 0, 0, 0, 0, 0, 0}
	// As a machine sends it: to one hop, and with the option that says that a router reads it.
	groups := func(source, dest string, kind byte) []byte {
		ip := ipPacket(source, dest, unix.IPPROTO_IGMP, []byte{kind, 0, 0, 0, 239, 1, 2, 3})
		ip = slices.Insert(ip, ipLen, 0x94, 4, 0, 0)
		ip[0], ip[8], ip[10], ip[11] = 0x46, 1, 0, 0
		binary.BigEndian.PutUint16(ip[2:], uint16(len(ip)))
		binary.BigEndian.PutUint16(ip[10:], ^onesSum(ip[:ipLen+4]))
		return ip
	}
	part := func(ip []byte, offset byte, more bool) []byte { // of a packet without options
		ip[6], ip[7], ip[10], ip[11] = 0, offset, 0, 0
		if more {
			ip[6] = 0x20
		}
		binary.BigEndian.PutUint16(ip[10:], ^onesSum(ip[:ipLen]))
		return ip
	}
	groups6 := func(source string, kind byte) []byte {
		body := append([]byte{unix.IPPROTO_ICMPV6, 0, 5, 2, 0, 0, 1, 0}, kind, 0, 0, 0, 0, 0, 0, 1, 4, 0, 0, 0)
		p := ip6Packet(source, "ff02::16", unix.IPPROTO_HOPOPTS, append(body, netip.MustParseAddr("ff05::7").AsSlice()...))
		p[7] = 1
		return p
	}
	hops := func(ip6 []byte, n byte) []byte { ip6[7] = n; return ip6 }
	const otherLink = "fe80::a1b2:c3d4:e5f6:789" // not made from the MAC

	for _, withIPv6 := range []bool{false, true} {
		t.Run(fmt.Sprintf("IPv6 %t", withIPv6), func(t *testing.T) {
			h := newTestHost(t)
			a := h.alloc(t)
			must.EqOp(t, own, a.addr)
			if withIPv6 {
				h.giveIPv6(t, a)
			}
			vm := h.guest(t, mustConnect(t, h.network(t), a.direct("a")))
			w := h.wire(t, a)
			linkOwn := linkLocal(vm.mac).String()
			four := func(body []byte) []byte { return frame(macB, vm.mac, unix.ETH_P_IP, body) }
			six := func(body []byte) []byte { return frame(macB, vm.mac, unix.ETH_P_IPV6, body) }
			tagged := func(f []byte) []byte { return slices.Insert(slices.Clone(f), 12, 0x81, 0, 0, 7) }

			for _, tc := range []struct {
				name   string
				frame  []byte
				passes bool
				count  string
			}{
				{"the own address", four(packet(own, bridgeAddr, 1000, "own")), true, ""},
				{"asks with ARP", frame(broadcast, vm.mac, unix.ETH_P_ARP, arp(arpAsk, vm.mac, own, bridgeAddr)), true, ""},
				{"asks if an address is free", frame(broadcast, vm.mac, unix.ETH_P_ARP, arp(arpAsk, vm.mac, "0.0.0.0", own)), true, ""},
				{"says which group it wants", four(groups(own, "239.1.2.3", 0x16)), true, ""},
				{"the same as version 1", four(groups(own, "239.1.2.3", 0x12)), true, ""},
				{"the same as version 3", four(groups(own, "224.0.0.22", 0x22)), true, ""},
				{"leaves a group", four(groups(own, "224.0.0.2", 0x17)), true, ""},
				{"announces its MAC", frame(broadcast, vm.mac, unix.ETH_P_RARP, rarp(vm.mac)), true, ""},
				{"a ping", four(ipPacket(own, bridgeAddr, unix.IPPROTO_ICMP, icmp(8))), true, ""},
				{"asks for a router", four(ipPacket(own, bridgeAddr, unix.IPPROTO_ICMP, icmp(10))), true, ""},

				{"another address", four(packet("10.98.0.9", bridgeAddr, 1000, "other")), false, counterWrongSender},
				{"another MAC", frame(macB, macA, unix.ETH_P_IP, packet(own, bridgeAddr, 1000, "mac")), false, counterWrongSender},
				{"ARP for another address", frame(broadcast, vm.mac, unix.ETH_P_ARP, arp(arpAnswer, vm.mac, bridgeAddr, "10.98.0.9")), false, counterWrongSender},
				{"ARP for another MAC", frame(broadcast, vm.mac, unix.ETH_P_ARP, arp(arpAnswer, macA, own, "10.98.0.9")), false, counterWrongSender},
				{"asks if another address is free", frame(broadcast, vm.mac, unix.ETH_P_ARP, arp(arpAsk, vm.mac, "0.0.0.0", "10.98.0.9")), false, counterWrongSender},
				{"names a group with another address", four(groups("10.98.0.9", "239.1.2.3", 0x16)), false, counterWrongSender},
				{"announces another MAC", frame(broadcast, vm.mac, unix.ETH_P_RARP, rarp(macA)), false, counterNotIPv4},
				{"a tag of a VLAN", tagged(four(packet(own, bridgeAddr, 1000, "tagged"))), false, counterNotIPv4},
				{"says it is a router", four(ipPacket(own, "224.0.0.1", unix.IPPROTO_ICMP, icmp(9))), false, counterAsRouter},
				{"says there is a shorter way", four(ipPacket(own, bridgeAddr, unix.IPPROTO_ICMP, icmp(5))), false, counterAsRouter},
				{"asks for the groups", four(groups(own, "224.0.0.1", 0x11)), false, counterAsRouter},
				{"says that it routes groups", four(groups(own, "224.0.0.106", 0x30)), false, counterAsRouter},
				{"asks who routes groups", four(groups(own, "224.0.0.2", 0x31)), false, counterAsRouter},
				{"does not route groups any more", four(groups(own, "224.0.0.106", 0x32)), false, counterAsRouter},
				{"the groups of an old router", four(groups(own, "224.0.0.2", 0x14)), false, counterAsRouter},
				{"a later part about groups", four(part(ipPacket(own, "224.0.0.1", unix.IPPROTO_IGMP, []byte{0x16, 0, 0, 0, 239, 1, 2, 4}), 1, false)), false, counterAsRouter},
				{"PIM", four(ipPacket(own, "224.0.0.13", 103, []byte{0x20, 0, 0, 0, 0, 1, 0, 2, 0, 105})), false, counterAsRouter},
				{"PIM in parts", four(part(ipPacket(own, "224.0.0.13", 103, []byte{0x20, 0, 0, 0, 0, 1, 0, 3}), 0, true)), false, counterAsRouter},
				{"VRRP", four(ipPacket(own, "224.0.0.18", 112, []byte{0x21, 7, 255, 1, 0, 1, 0, 0, 10, 98, 0, 1})), false, counterAsRouter},
				{"OSPF", four(ipPacket(own, "224.0.0.5", 89, []byte{2, 1, 0, 44, 10, 98, 0, 2, 0, 0, 0, 0})), false, counterAsRouter},
				{"EIGRP", four(ipPacket(own, "224.0.0.10", 88, []byte{2, 5, 0, 0, 0, 0, 0, 0, 0, 0, 0, 1})), false, counterAsRouter},
				{"answers DHCP", four(ipPacket(own, "255.255.255.255", unix.IPPROTO_UDP, udp(67, 68, "offer"))), false, counterAsRouter},
				{"asks another DHCP server", four(ipPacket(own, bridgeAddr, unix.IPPROTO_UDP, udp(68, 67, "request"))), false, ""},
			} {
				before := counters(t, a)
				must.Eq(t, tc.passes, w.passes(t, vm, own, tc.frame), must.Sprint(tc.name))
				if tc.count != "" {
					must.Greater(t, before[tc.count], counters(t, a)[tc.count], must.Sprint(tc.name))
				}
			}

			hopByHop := []byte{unix.IPPROTO_ICMPV6, 0, 1, 4, 0, 0, 0, 0}
			fragment := func(next, offset, more byte) []byte { return []byte{next, 0, 0, offset<<3 | more, 1, 2, 3, 4} }
			for _, tc := range []struct {
				name   string
				body   []byte
				passes bool
				count  string
			}{
				{"the own address", ip6Packet(ownAddr6, nodeAddr6, unix.IPPROTO_UDP, udp(5000, 1000, "own")), true, ""},
				{"a ping", icmp6(ownAddr6, nodeAddr6, []byte{128, 0, 0, 0, 0, 3, 0, 1}), true, ""},
				{"asks for a neighbor", icmp6(ownAddr6, "ff02::1:ff00:1", about(135, nodeAddr6)), true, ""},
				{"asks with the address of the link", icmp6(linkOwn, "ff02::1:ff00:1", about(135, nodeAddr6)), true, ""},
				{"says where it is", icmp6(ownAddr6, nodeAddr6, about(136, ownAddr6)), true, ""},
				{"asks if its address is free", icmp6("::", "ff02::1:ff00:2", about(135, ownAddr6)), true, ""},
				{"names its groups", groups6("::", 143), true, ""},
				{"names its groups with the address of the link", groups6(linkOwn, 143), true, ""},
				{"names its groups with an address of the link that it made itself", groups6(otherLink, 143), true, ""},
				{"names one group so", groups6(otherLink, 131), true, ""},
				{"leaves a group so", groups6(otherLink, 132), true, ""},
				{"asks for a router", icmp6(linkOwn, "ff02::2", []byte{133, 0, 0, 0, 0, 0, 0, 0}), true, ""},
				{"a later part", ip6Packet(ownAddr6, nodeAddr6, unix.IPPROTO_FRAGMENT, append(fragment(unix.IPPROTO_ICMPV6, 1, 0), router...)), true, ""},

				{"another address", ip6Packet("fd00:98::9", nodeAddr6, unix.IPPROTO_UDP, udp(5000, 1001, "other")), false, counterWrongIPv6},
				{"another address of the link", icmp6("fe80::1", "ff02::1", []byte{128, 0, 0, 0, 0, 4, 0, 1}), false, counterWrongIPv6},
				{"names its groups with an address of another network", groups6("fd00:98::9", 143), false, counterWrongIPv6},
				{"names its groups to more than one hop", hops(groups6(otherLink, 143), 2), false, counterWrongIPv6},
				{"names its groups to more than one hop without an address", hops(groups6("::", 143), 2), false, counterWrongIPv6},
				{"asks for the groups with another address", groups6(otherLink, 130), false, counterWrongIPv6},
				{"asks for a neighbor with another address of the link", icmp6(otherLink, "ff02::1:ff00:1", about(135, nodeAddr6)), false, counterWrongIPv6},
				{"says where another address of the link is", icmp6(linkOwn, "ff02::1", about(136, otherLink)), false, counterWrongIPv6},
				{"says where another one is", icmp6(ownAddr6, nodeAddr6, about(136, "fd00:98::9")), false, counterWrongIPv6},
				{"asks if another address is free", icmp6("::", "ff02::1:ff00:9", about(135, "fd00:98::9")), false, counterWrongIPv6},
				{"no address", ip6Packet("::", nodeAddr6, unix.IPPROTO_UDP, udp(5000, 1002, "none")), false, counterWrongIPv6},
				{"says it is a router", icmp6(linkOwn, "ff02::1", router), false, counterAsRouter},
				{"the same behind another header", ip6Packet(linkOwn, "ff02::1", 0, append(hopByHop, router...)), false, counterAsRouter},
				{"the same as a first part", ip6Packet(linkOwn, "ff02::1", unix.IPPROTO_FRAGMENT, append(fragment(unix.IPPROTO_ICMPV6, 0, 1), router...)), false, counterAsRouter},
				{"a first part that does not say what it is", ip6Packet(linkOwn, "ff02::1", unix.IPPROTO_FRAGMENT,
					append(fragment(unix.IPPROTO_DSTOPTS, 0, 1), hopByHop...)), false, counterAsRouter},
				{"says there is a shorter way", icmp6(linkOwn, ownAddr6, about(137, nodeAddr6)), false, counterAsRouter},
				{"PIM", ip6Packet(linkOwn, "ff02::d", 103, []byte{0x20, 0, 0, 0, 0, 1, 0, 4}), false, counterAsRouter},
				{"PIM behind another header", ip6Packet(linkOwn, "ff02::d", 0, append(slices.Concat([]byte{103}, hopByHop[1:]), 0x20, 0, 0, 0, 0, 1, 0, 5)), false, counterAsRouter},
				{"VRRP", ip6Packet(linkOwn, "ff02::12", 112, []byte{0x31, 7, 255, 1, 0, 100, 0, 6}), false, counterAsRouter},
				{"OSPF", ip6Packet(linkOwn, "ff02::5", 89, []byte{3, 1, 0, 36, 0, 0, 0, 7}), false, counterAsRouter},
				{"EIGRP", ip6Packet(linkOwn, "ff02::a", 88, []byte{2, 5, 0, 0, 0, 0, 0, 0, 0, 0, 0, 2}), false, counterAsRouter},
				{"OSPF as a first part", ip6Packet(linkOwn, "ff02::5", unix.IPPROTO_FRAGMENT, append(fragment(89, 0, 1), 3, 1, 0, 36, 0, 0, 0, 8)), false, counterAsRouter},
				{"asks for the groups", icmp6(linkOwn, "ff02::1", about(130, "::")), false, counterAsRouter},
				{"answers DHCP", ip6Packet(linkOwn, nodeAddr6, unix.IPPROTO_UDP, udp(547, 546, "offer6")), false, counterAsRouter},
				{"asks for DHCP", ip6Packet(linkOwn, "ff02::1:2", unix.IPPROTO_UDP, udp(546, 547, "request6")), false, ""},
				{"a tag of a VLAN", nil, false, counterNotIPv4},
			} {
				f := six(tc.body)
				if tc.body == nil {
					f = tagged(six(ip6Packet(ownAddr6, nodeAddr6, unix.IPPROTO_UDP, udp(5000, 1000, "tagged6"))))
				}
				if !withIPv6 {
					tc.passes, tc.count = false, counterNotIPv4
				}
				before := counters(t, a)
				must.Eq(t, tc.passes, w.passes(t, vm, own, f), must.Sprintf("IPv6: %s", tc.name))
				if tc.count != "" {
					must.Greater(t, before[tc.count], counters(t, a)[tc.count], must.Sprintf("IPv6: %s", tc.name))
				}
			}
		})
	}
}

// When Connect returns, the first frame does not get lost any more, in both ways.
func TestDirect_FirstFramePasses(t *testing.T) {
	h := newTestHost(t)
	n := h.network(t)
	for range 15 { // often the kernel is faster than the test
		a := h.alloc(t)
		w := h.wire(t, a)
		conn := mustConnect(t, n, a.direct("a"))
		var tap *os.File
		in(t, h.node, func(*netlink.Handle) (err error) {
			tap, err = openTap(conn.Card.Device, 0)
			return err
		})
		h.waitUntilUp(t, conn.Card.Device)
		hw, err := net.ParseMAC(conn.Card.MAC)
		must.NoError(t, err)
		_, err = tap.Write(append(make([]byte, vnetHeader), frame(macB, mac(hw), unix.ETH_P_IP, packet(a.addr, bridgeAddr, 1000, "first out"))...))
		must.NoError(t, err)
		_, err = w.conn.Write(frame(mac(hw), macB, unix.ETH_P_IP, packet(bridgeAddr, a.addr, 1000, "first in")))
		must.NoError(t, err)

		must.NoError(t, tap.SetReadDeadline(time.Now().Add(5*time.Second)))
		buf := make([]byte, 1<<16)
		for {
			size, err := tap.Read(buf)
			must.NoError(t, err, must.Sprint("the first frame to the guest"))
			if bytes.Contains(buf[:size], []byte("first in")) {
				break
			}
		}
		eventually(t, "the first frame of the guest", func() error {
			if !w.sees(has([]byte("first out"))) {
				return errors.New("not seen")
			}
			return nil
		})
		tap.Close()
		must.NoError(t, n.Disconnect(t.Context(), conn))
	}
}

// The guest gets what is for it or for all, and no announcement of a router.
func TestDirect_ToTheGuest(t *testing.T) {
	router := []byte{134, 0, 0, 0, 64, 0, 7, 8, 0, 0, 0, 0, 0, 0, 0, 0}
	for _, withIPv6 := range []bool{false, true} {
		t.Run(fmt.Sprintf("IPv6 %t", withIPv6), func(t *testing.T) {
			h := newTestHost(t)
			a := h.alloc(t)
			if withIPv6 {
				h.giveIPv6(t, a)
			}
			vm := h.guest(t, mustConnect(t, h.network(t), a.direct("a")))
			w := h.wire(t, a)
			for _, tc := range []struct {
				name    string
				frame   []byte
				arrives bool
			}{
				{"for the guest", frame(vm.mac, macB, unix.ETH_P_IP, packet(bridgeAddr, a.addr, 1000, "own")), true},
				{"for all", frame(broadcast, macB, unix.ETH_P_ARP, arp(arpAsk, macB, bridgeAddr, a.addr)), true},
				{"for another machine", frame(macA, macB, unix.ETH_P_IP, packet(bridgeAddr, "10.98.0.9", 1000, "other")), false},
				{"for the interface of the allocation", frame(interfaceMAC(t, a, "eth0"), macB, unix.ETH_P_IP,
					packet(bridgeAddr, a.addr, 1000, "its own")), false},
				{"IPv6 for all", frame(mac{0x33, 0x33, 0, 0, 0, 1}, macB, unix.ETH_P_IPV6, neighborAsk(macB, nodeAddr6, ownAddr6)), withIPv6},
				{"a router", frame(mac{0x33, 0x33, 0, 0, 0, 1}, macB, unix.ETH_P_IPV6, icmp6("fe80::1", "ff02::1", router)), false},
			} {
				must.Eq(t, tc.arrives, w.arrives(t, vm, a.addr, tc.frame), must.Sprint(tc.name))
			}
			must.Positive(t, counters(t, a)[counterNotForGuest])
		})
	}
}

// The guest uses the IPv6 address and the gateway of the plugin, as Connect returns them.
func TestDirect_IPv6(t *testing.T) {
	// A guest makes its address of the link from its MAC, or in a way that nobody knows.
	// With the second one it cannot send, but its other addresses work.
	for name, way := range map[string]string{"link address by MAC": "0", "another link address": "3"} {
		t.Run(name, func(t *testing.T) { testIPv6(t, way) })
	}
}

func testIPv6(t *testing.T, linkAddressBy string) {
	h := newTestHost(t)
	a := h.alloc(t)
	h.giveIPv6(t, a)
	const behind = "fd00:90::1" // the guest needs the gateway for it
	in(t, h.node, func(l *netlink.Handle) error { return addAddr(l, "lo", behind+"/128", 0, 0) })
	conn := mustConnect(t, h.network(t), a.direct("a"))
	must.SliceEqOp(t, []netip.Prefix{netip.MustParsePrefix(ownAddr6 + "/64")}, conn.IPv6)
	must.EqOp(t, nodeAddr6, conn.IPv6Gateway.String())
	vm := h.guest(t, conn)
	h.setIfThere(t, vm, "ipv6/conf/eth0/addr_gen_mode", linkAddressBy)
	h.setIfThere(t, vm, disableIPv6("eth0"), "0")
	in(t, vm, func(l *netlink.Handle) error {
		return errors.Join(addAddr(l, "eth0", conn.IPv6[0].String(), 0, 0), l.RouteAdd(&netlink.Route{Gw: conn.IPv6Gateway.AsSlice()}))
	})
	serve := func(n ns.NetNS) {
		in(t, n, func(*netlink.Handle) error {
			l, err := net.Listen("tcp6", ":9001")
			if err != nil {
				return err
			}
			t.Cleanup(func() { l.Close() })
			go func() {
				for {
					c, err := l.Accept()
					if err != nil {
						return
					}
					_, _ = fmt.Fprintln(c, "hello")
					c.Close()
				}
			}()
			return nil
		})
	}
	serve(h.node)
	serve(vm)
	for addr, from := range map[string]ns.NetNS{nodeAddr6: vm, behind: vm, ownAddr6: h.node} {
		eventually(t, "to "+addr, func() error {
			return inNetwork(from, func(*netlink.Handle) error {
				c, err := net.DialTimeout("tcp6", net.JoinHostPort(addr, "9001"), 500*time.Millisecond)
				if err != nil {
					return err
				}
				defer c.Close()
				_ = c.SetReadDeadline(time.Now().Add(time.Second))
				_, err = bufio.NewReader(c).ReadString('\n')
				return err
			})
		})
	}
}

// The namespace is no machine in the network of the operator, whatever address somebody
// gives it.
func TestDirect_NamespaceIsSilent(t *testing.T) {
	h := newTestHost(t)
	a := h.alloc(t)
	// Nothing else keeps the kernel from an answer.
	h.set(t, a, map[string]string{"ipv4/conf/all/rp_filter": "0", "ipv4/conf/default/rp_filter": "0",
		"ipv4/conf/all/arp_ignore": "0", "ipv4/conf/default/arp_ignore": "0"})
	vm := h.guest(t, mustConnect(t, h.network(t), a.direct("a")))
	in(t, a, func(l *netlink.Handle) error { return addAddr(l, "lo", "10.98.0.77/32", 0, 0) })
	w := h.wire(t, a)
	must.True(t, w.arrives(t, vm, a.addr, frame(broadcast, macB, unix.ETH_P_ARP, arp(arpAsk, macB, bridgeAddr, "10.98.0.77"))))
	must.True(t, w.passes(t, vm, a.addr, frame(macB, vm.mac, unix.ETH_P_IP, packet(a.addr, bridgeAddr, 1000, "own"))))
	must.False(t, w.sees(isARPAnswerFrom("10.98.0.77")))
	must.False(t, vm.sees(isARPAnswerFrom("10.98.0.77")))
}

// allowed is a policy that lets the guest connect to port 9000, and the outside to its
// port 8080.
func allowed() *structs.NetworkPolicyAllocRules {
	from := []*structs.NetworkPolicyPeer{{CIDR: []string{outsideAddr + "/32"}}}
	return &structs.NetworkPolicyAllocRules{Policies: []*structs.NetworkPolicy{{Name: "a", Namespace: "default",
		Ingress: []*structs.NetworkPolicyRule{{Peers: from, Ports: []string{"8080/tcp"}}},
		Egress:  []*structs.NetworkPolicyRule{{Peers: from, Ports: []string{"9000/tcp"}}},
	}}}
}

// A policy holds for the frames that cross the bridge, and an answer passes because its
// connection is known.
func TestDirect_PolicyHolds(t *testing.T) {
	h := newTestHost(t)
	a, other := h.alloc(t), h.alloc(t)
	for _, port := range []int{9000, 9001} {
		listen(t, h.outside, "outside", port)
	}
	listen(t, other, "other", 9000)
	conn := mustConnect(t, h.network(t), a.direct("a"))
	vm := h.guest(t, conn)
	listen(t, vm, "a", 8081)
	web, second := fmt.Sprintf("%s:%d", a.addr, webPort), a.addr+":8081"
	in(t, h.outside, func(l *netlink.Handle) error { return addRoute(l, "10.98.0.0/24", hostAddr) })

	reaches(t, vm, outsideAddr+":9001", "outside sees "+hostAddr)
	reaches(t, vm, other.addr+":9000", "other sees "+a.addr)
	reaches(t, h.outside, second, "a sees "+outsideAddr)
	reaches(t, other, web, "a sees "+other.addr)

	rules, err := netpolicy.Compile(&netpolicy.Input{Namespace: "default", Rules: allowed(), Forward: netpolicy.ForwardBridged,
		NodeAddrs: []netip.Addr{netip.MustParseAddr(bridgeAddr)}})
	must.NoError(t, err)
	firewall := &netpolicy.Firewall{NodeNS: pathOf(h.node)}
	alloc := netpolicy.Alloc{ID: "11111111-2222-3333-4444-555555555555", NSPath: pathOf(a), AllocInterface: "eth0",
		Addrs: []netip.Addr{netip.MustParseAddr(a.addr)}}
	must.NoError(t, firewall.Apply(alloc, rules))

	reaches(t, vm, outsideAddr+":9000", "outside sees "+hostAddr)
	reaches(t, h.outside, web, "a sees "+outsideAddr)
	reaches(t, h.node, second, "a sees "+bridgeAddr) // a health check of the node
	blocked(t, vm, outsideAddr+":9001")
	blocked(t, vm, other.addr+":9000")
	blocked(t, h.outside, second)
	blocked(t, other, web)

	// The other rules of the namespace go and come, and those of the policy stay.
	must.NoError(t, h.network(t).Resume(t.Context(), conn))
	applied, err := firewall.Applied(alloc, rules)
	must.NoError(t, err)
	must.True(t, applied)
	blocked(t, vm, outsideAddr+":9001")
	reaches(t, vm, outsideAddr+":9000", "outside sees "+hostAddr)
}

// With macspoofchk the plugin "bridge" lets only the MAC pass that it gave. Nothing else
// is ever sent, also not while the card is made and taken away.
func TestDirect_MacSpoofCheck(t *testing.T) {
	h := newTestHost(t)
	a := h.alloc(t)
	hw := interfaceMAC(t, a, "eth0")
	rules, err := rulesOf(h.node)
	must.NoError(t, err)
	r := ruleset{rules, rules.AddTable(&nftables.Table{Name: "nat", Family: nftables.TableFamilyBridge})}
	r.counter("spoofed")
	chain := rules.AddChain(&nftables.Chain{Name: "PREROUTING", Table: r.table, Type: nftables.ChainTypeFilter,
		Hooknum: nftables.ChainHookPrerouting, Priority: nftables.ChainPriorityRef(-300)})
	r.add(chain, comesFrom(a.link), field(expr.PayloadBaseLLHeader, 6, expr.CmpOpEq, hw[:]), verdict(expr.VerdictReturn))
	r.add(chain, comesFrom(a.link), count("spoofed"), verdict(expr.VerdictDrop))
	must.NoError(t, rules.Flush())

	n := h.network(t)
	conn := mustConnect(t, n, a.direct("a"))
	vm := h.guest(t, conn)
	reaches(t, h.outside, fmt.Sprintf("%s:%d", hostAddr, a.hostPort), "a sees "+outsideAddr)
	must.True(t, h.wire(t, a).passes(t, vm, a.addr, frame(broadcast, vm.mac, unix.ETH_P_ARP, arp(arpAsk, vm.mac, a.addr, bridgeAddr))))
	must.NoError(t, n.Disconnect(t.Context(), conn))
	o, err := rules.GetObject(&nftables.CounterObj{Table: r.table, Name: "spoofed"})
	must.NoError(t, err)
	must.Zero(t, o.(*nftables.CounterObj).Packets)
}

// pointToPoint is an allocation as the plugin ptp makes it: the node is its only
// neighbor.
func (h *testHost) pointToPoint(t *testing.T) *testAlloc {
	t.Helper()
	const node = "10.66.0.1"
	a := &testAlloc{NetNS: newNetNS(t), addr: "10.66.0.2", link: "ptp0"}
	h.set(t, a, allocSettings)
	h.setIfThere(t, a, "ipv6/conf/default/accept_dad", "0")
	in(t, h.node, func(l *netlink.Handle) error {
		if err := connectTo(l, a.link, "eth0", a, testMTU); err != nil {
			return err
		}
		if err := setUp(l, a.link, node+"/32"); err != nil {
			return err
		}
		link, err := l.LinkByName(a.link)
		if err != nil {
			return err
		}
		return l.RouteAdd(&netlink.Route{LinkIndex: link.Attrs().Index, Scope: netlink.SCOPE_LINK,
			Dst: &net.IPNet{IP: net.ParseIP(a.addr).To4(), Mask: net.CIDRMask(32, 32)}})
	})
	in(t, a, func(l *netlink.Handle) error {
		if err := setUp(l, "eth0", a.addr+"/24"); err != nil {
			return err
		}
		link, err := l.LinkByName("eth0")
		if err != nil {
			return err
		}
		index, own := link.Attrs().Index, net.ParseIP(a.addr)
		subnet := &net.IPNet{IP: net.ParseIP("10.66.0.0").To4(), Mask: net.CIDRMask(24, 32)}
		if err := l.RouteDel(&netlink.Route{LinkIndex: index, Dst: subnet, Scope: netlink.SCOPE_NOWHERE}); err != nil {
			return err
		}
		for _, r := range []*netlink.Route{
			{LinkIndex: index, Dst: &net.IPNet{IP: net.ParseIP(node).To4(), Mask: net.CIDRMask(32, 32)}, Scope: netlink.SCOPE_LINK, Src: own},
			{LinkIndex: index, Dst: subnet, Gw: net.ParseIP(node), Src: own},
			{LinkIndex: index, Gw: net.ParseIP(node)},
		} {
			if err := l.RouteAdd(r); err != nil {
				return err
			}
		}
		if !h.hasIPv6() {
			return nil
		}
		if err := addAddr(l, "eth0", "fd00:66::2/64", 0, 0); err != nil {
			return err
		}
		six, gateway := net.ParseIP("fd00:66::"), net.ParseIP("fd00:66::1")
		return errors.Join(
			l.RouteDel(&netlink.Route{LinkIndex: index, Dst: &net.IPNet{IP: six, Mask: net.CIDRMask(64, 128)}}),
			l.RouteAdd(&netlink.Route{LinkIndex: index, Dst: &net.IPNet{IP: gateway, Mask: net.CIDRMask(128, 128)}, Scope: netlink.SCOPE_LINK}),
			l.RouteAdd(&netlink.Route{LinkIndex: index, Dst: &net.IPNet{IP: six, Mask: net.CIDRMask(64, 128)}, Gw: gateway}),
			l.RouteAdd(&netlink.Route{LinkIndex: index, Gw: gateway}))
	})
	h.waitForIPv6(t, a)
	return a
}

// The guest does not look for its neighbors in a network that has none, and knows how it
// reaches its gateway.
func TestDirect_PointToPointGetsPrefix32(t *testing.T) {
	h := newTestHost(t)
	a := h.pointToPoint(t)
	listen(t, h.outside, "outside", 9000)
	in(t, h.outside, func(l *netlink.Handle) error { return addRoute(l, "10.66.0.0/24", hostAddr) })
	before := [][]string{h.exact(t, a), h.snapshot(t, h.node)}
	n := h.network(t)
	config := a.direct("a")
	conn := mustConnect(t, n, config)
	if h.hasIPv6() {
		must.SliceEqOp(t, []netip.Prefix{netip.MustParsePrefix("fd00:66::2/128")}, conn.IPv6)
		must.EqOp(t, "fd00:66::1", conn.IPv6Gateway.String())
	}

	conn.Config.Addresses = []netip.Prefix{netip.MustParsePrefix(a.addr + "/32")} // for the guest of the test
	vm := h.guest(t, conn)
	answer := askForLease(t, vm)
	must.EqOp(t, a.addr, answer.yours.String())
	must.Eq(t, []byte{255, 255, 255, 255}, answer.options[optMask])
	must.Eq(t, []byte{10, 66, 0, 1}, answer.options[optRouter])
	must.Eq(t, "\x20\x0a\x42\x00\x01\x00\x00\x00\x00"+"\x00\x0a\x42\x00\x01"+"\x18\x0a\x42\x00\x0a\x42\x00\x01", string(answer.options[optRoutes]))

	// The guest does what the answer says.
	in(t, vm, func(l *netlink.Handle) error {
		link, err := l.LinkByName("eth0")
		if err != nil {
			return err
		}
		gateway := net.IP(answer.options[optRouter])
		err = l.RouteAdd(&netlink.Route{LinkIndex: link.Attrs().Index, Scope: netlink.SCOPE_LINK, Dst: &net.IPNet{IP: gateway, Mask: net.CIDRMask(32, 32)}})
		if err != nil {
			return err
		}
		return addRoute(l, "", gateway.String())
	})
	reaches(t, vm, outsideAddr+":9000", "outside sees "+a.addr)
	reaches(t, h.outside, fmt.Sprintf("%s:%d", a.addr, webPort), "a sees "+outsideAddr)
	must.NoError(t, n.Disconnect(t.Context(), conn))
	must.Eq(t, before, [][]string{h.exact(t, a), h.snapshot(t, h.node)})
}

// Where the guest cannot take over the interface, Connect says so and changes nothing.
func TestDirect_RefusesMacvlanAndIpvlan(t *testing.T) {
	h := newTestHost(t)
	n := h.network(t)
	// An interface can have children of one of the two types only.
	parents := map[string]string{"macvlan": "br0", "ipvlan": "out0"}
	for name, link := range map[string]func(attrs netlink.LinkAttrs) netlink.Link{
		"macvlan": func(attrs netlink.LinkAttrs) netlink.Link {
			return &netlink.Macvlan{LinkAttrs: attrs, Mode: netlink.MACVLAN_MODE_BRIDGE}
		},
		"ipvlan": func(attrs netlink.LinkAttrs) netlink.Link {
			return &netlink.IPVlan{LinkAttrs: attrs, Mode: netlink.IPVLAN_MODE_L2}
		},
	} {
		t.Run(name, func(t *testing.T) {
			a := &testAlloc{NetNS: newNetNS(t), addr: "10.99.0.2"}
			h.set(t, a, allocSettings)
			err := inNetwork(h.node, func(l *netlink.Handle) error {
				parent, err := l.LinkByName(parents[name])
				if err != nil {
					return err
				}
				attrs := netlink.NewLinkAttrs()
				attrs.Name, attrs.ParentIndex, attrs.Namespace = "eth0", parent.Attrs().Index, netlink.NsFd(int(a.Fd()))
				return l.LinkAdd(link(attrs))
			})
			if errors.Is(err, unix.EOPNOTSUPP) {
				t.Skipf("the kernel has no %s", name)
			}
			must.NoError(t, err)
			in(t, a, func(l *netlink.Handle) error { return setUp(l, "eth0", a.addr+"/24") })
			before := [][]string{h.snapshot(t, a), h.snapshot(t, h.node)}
			conn, err := n.Connect(t.Context(), a.direct("a"))
			must.ErrorContains(t, err, "an interface of the type "+name)
			must.Nil(t, conn)
			must.Eq(t, before, [][]string{h.snapshot(t, a), h.snapshot(t, h.node)})
			must.SliceEmpty(t, h.files(t))
		})
	}
}

func TestDirect_RefusesInterfaceInUse(t *testing.T) {
	h := newTestHost(t)
	n := h.network(t)
	for want, change := range map[string]func(l *netlink.Handle, link netlink.Link, config *virt.CardConfig) error{
		"part of another interface": func(l *netlink.Handle, link netlink.Link, _ *virt.CardConfig) error {
			attrs := netlink.NewLinkAttrs()
			attrs.Name = "theirs"
			bridge := &netlink.Bridge{LinkAttrs: attrs}
			return errors.Join(l.LinkAdd(bridge), l.LinkSetMaster(link, bridge))
		},
		"eth0 is down": func(l *netlink.Handle, link netlink.Link, _ *virt.CardConfig) error { return l.LinkSetDown(link) },
		"does not have the address 10.98.0.222": func(_ *netlink.Handle, _ netlink.Link, c *virt.CardConfig) error {
			c.Addresses = []netip.Prefix{netip.MustParsePrefix("10.98.0.222/24")}
			return nil
		},
	} {
		a := h.alloc(t)
		config := a.direct("a")
		in(t, a, func(l *netlink.Handle) error {
			link, err := l.LinkByName("eth0")
			if err != nil {
				return err
			}
			return change(l, link, config)
		})
		before := [][]string{h.exact(t, a), h.snapshot(t, h.node)}
		conn, err := n.Connect(t.Context(), config)
		must.ErrorContains(t, err, want)
		must.Nil(t, conn)
		must.Eq(t, before, [][]string{h.exact(t, a), h.snapshot(t, h.node)})
		must.SliceEmpty(t, h.files(t))
	}

	// A second VM in the same network, of any kind.
	a := h.alloc(t)
	mustConnect(t, n, a.direct("a"))
	before := [][]string{h.exact(t, a), h.snapshot(t, h.node), h.files(t)}
	for _, config := range []*virt.CardConfig{a.direct("b"), a.config("b", macB)} {
		_, err := n.Connect(t.Context(), config)
		must.ErrorIs(t, err, errTaken)
		must.NoError(t, n.Disconnect(t.Context(), onlyID(config)))
		must.Eq(t, before, [][]string{h.exact(t, a), h.snapshot(t, h.node), h.files(t)})
	}
}

// The agent ended after any step of Connect. The next one finds the interface without its
// address, and takes all from what the first one wrote down.
func TestDirect_ConnectAfterRestart(t *testing.T) {
	h := newTestHost(t)
	a := h.alloc(t)
	h.furnish(t, a)
	config := a.direct("a")
	before := h.exact(t, a)
	first := mustConnect(t, h.network(t), config)
	connected := h.exact(t, a)
	must.NotEq(t, before, connected)
	web := fmt.Sprintf("%s:%d", hostAddr, a.hostPort)

	for steps := range len((&card{direct: true}).steps()) + 1 {
		ended := h.network(t)
		must.NoError(t, ended.Disconnect(t.Context(), first))
		k, err := ended.newCard(config)
		must.NoError(t, err)
		for _, s := range k.steps()[:steps] {
			must.NoError(t, s.do(), must.Sprint(s.name))
		}
		k.network.Close()
		die(ended)

		conn := mustConnect(t, h.network(t), config)
		must.Eq(t, first.Card, conn.Card, must.Sprintf("after %d steps", steps))
		must.Eq(t, connected, h.exact(t, a), must.Sprintf("after %d steps", steps))
		got, err := copyOf(conn)
		must.NoError(t, err)
		want, err := copyOf(first)
		must.NoError(t, err)
		s, wanted := got.Interface, want.Interface
		// What ends has a little less time each time.
		must.Eq(t, len(wanted.Addresses), len(s.Addresses))
		must.Eq(t, len(wanted.Routes), len(s.Routes))
		must.Eq(t, wanted.Neighbors, s.Neighbors)
	}
	vm := h.guest(t, first)
	reaches(t, h.outside, web, "a sees "+outsideAddr)
	must.EqOp(t, a.addr, askForLease(t, vm).yours.String())
	must.NoError(t, h.network(t).Disconnect(t.Context(), onlyID(config)))
	must.Eq(t, before, h.exact(t, a))
}

// After Disconnect the interface is exactly as the plugin and the operator had made it,
// also if Disconnect is called again, and the plugin finds and removes it.
func TestDirect_RestoredOnDisconnect(t *testing.T) {
	h := newTestHost(t)
	a := h.alloc(t)
	h.furnish(t, a)
	config := a.direct("a")
	hw := interfaceMAC(t, a, "eth0")
	before := [][]string{h.exact(t, a), h.snapshot(t, h.node), h.files(t)}
	conn := mustConnect(t, h.network(t), config)
	reaches(t, h.outside, fmt.Sprintf("%s:%d", hostAddr, a.hostPort), h.guest(t, conn).name+" sees "+outsideAddr)
	rec, err := copyOf(conn)
	must.NoError(t, err)
	refused := []netip.Prefix{netip.MustParsePrefix("10.60.0.0/16")}
	if h.hasIPv6() {
		refused = append(refused, netip.MustParsePrefix("fd00:60::/64"))
	}
	must.SliceEqOp(t, refused, rec.Interface.Refused)
	for range 2 {
		must.NoError(t, h.network(t).Disconnect(t.Context(), conn))
		must.Eq(t, before, [][]string{h.exact(t, a), h.snapshot(t, h.node), h.files(t)})
	}
	checkAsPlugin(t, a, hw, a.addr+"/24", "10.98.0.101/24")

	// DEL reads the addresses, for the rules of the node that it removes with them.
	in(t, a, func(l *netlink.Handle) error {
		link, err := l.LinkByName("eth0")
		if err != nil {
			return err
		}
		addrs, err := l.AddrList(link, netlink.FAMILY_ALL)
		if err != nil {
			return err
		}
		if len(addrs) < 5 || addrs[0].IPNet.String() != a.addr+"/24" {
			return fmt.Errorf("the plugin finds the addresses %v", addrs)
		}
		return l.LinkDel(link)
	})
}

// The agent ended after any step of Disconnect, or somebody gave up Connect.
func TestDirect_RestoredAfterAnyStep(t *testing.T) {
	h := newTestHost(t)
	a := h.alloc(t)
	h.furnish(t, a)
	config := a.direct("a")
	before := [][]string{h.exact(t, a), h.snapshot(t, h.node), h.files(t)}
	for steps := range len((&Network{}).disconnectSteps(config.ID, config.Name, "", nil)) {
		ended := h.network(t)
		mustConnect(t, ended, config)
		rec, err := ended.records.read(config.ID, config.Name)
		must.NoError(t, err)
		for _, s := range ended.disconnectSteps(config.ID, config.Name, "", rec)[:steps] {
			must.NoError(t, s.do(), must.Sprint(s.name))
		}
		die(ended)
		n := h.network(t)
		var said bytes.Buffer
		n.log = hclog.New(&hclog.LoggerOptions{Output: &said, Level: hclog.Warn})
		must.NoError(t, n.Disconnect(t.Context(), onlyID(config)))
		must.Eq(t, before, [][]string{h.exact(t, a), h.snapshot(t, h.node), h.files(t)}, must.Sprintf("after %d steps", steps))
		must.EqOp(t, "", said.String(), must.Sprintf("after %d steps, and nothing is missing", steps))
	}
}

// The same if somebody gives up Connect after any of its steps.
func TestDirect_GivenUp(t *testing.T) {
	h := newTestHost(t)
	a := h.alloc(t)
	h.furnish(t, a)
	n := h.network(t)
	before := [][]string{h.exact(t, a), h.snapshot(t, h.node), h.files(t)}
	for after := range len((&card{direct: true}).steps()) + 2 {
		conn, err := n.Connect(&givenUp{t.Context(), after}, a.direct("a"))
		must.ErrorIs(t, err, context.Canceled, must.Sprintf("after %d", after))
		must.Nil(t, conn)
		must.MapEmpty(t, n.servers)
		must.Eq(t, before, [][]string{h.exact(t, a), h.snapshot(t, h.node), h.files(t)}, must.Sprintf("after %d", after))
	}
}

// What the plugin or the operator changed while the guest had the address stays, and the
// rest comes back.
func TestDirect_ChangedMeanwhile(t *testing.T) {
	h := newTestHost(t)
	const (
		theirs = "10.55.0.1/24"
		route  = "10.56.0.0/16"
	)
	theirMAC := net.HardwareAddr{2, 5, 5, 5, 5, 5}
	for name, change := range map[string]func(l *netlink.Handle, link netlink.Link) error{
		"an address, a route and the MTU": func(l *netlink.Handle, link netlink.Link) error {
			if err := addAddr(l, "eth0", theirs, 0, 0); err != nil {
				return err
			}
			return errors.Join(addRoute(l, route, "10.55.0.9"), l.LinkSetMTU(link, 1300))
		},
		"a neighbor": func(l *netlink.Handle, link netlink.Link) error {
			return l.NeighSet(&netlink.Neigh{LinkIndex: link.Attrs().Index, State: unix.NUD_PERMANENT, IP: net.ParseIP("10.98.0.9"), HardwareAddr: theirMAC})
		},
		"the MAC":       func(l *netlink.Handle, link netlink.Link) error { return l.LinkSetHardwareAddr(link, theirMAC) },
		"down":          func(l *netlink.Handle, link netlink.Link) error { return l.LinkSetDown(link) },
		"the address":   func(l *netlink.Handle, _ netlink.Link) error { return addAddr(l, "eth0", "10.98.0.2/24", 0, 0) },
		"its interface": func(l *netlink.Handle, link netlink.Link) error { return l.LinkDel(link) },
	} {
		t.Run(name, func(t *testing.T) {
			a := h.allocAt(t, "10.98.0.2")
			h.furnish(t, a)
			hw := interfaceMAC(t, a, "eth0")
			before := h.exact(t, a)
			n := h.network(t)
			conn := mustConnect(t, n, a.direct("a"))
			in(t, a, func(l *netlink.Handle) error {
				link, err := l.LinkByName("eth0")
				if err != nil {
					return err
				}
				return change(l, link)
			})
			for range 2 {
				must.NoError(t, n.Disconnect(t.Context(), conn))
			}
			must.SliceEmpty(t, h.files(t))
			if name == "its interface" {
				must.StrNotContains(t, strings.Join(h.snapshot(t, a), " "), bridgeInterface)
				return
			}
			after := h.exact(t, a)
			missing := slices.DeleteFunc(slices.Clone(before), func(line string) bool { return slices.Contains(after, line) })
			has := func(text string) bool {
				return slices.ContainsFunc(after, func(line string) bool { return strings.Contains(line, text) })
			}
			switch name {
			case "an address, a route and the MTU":
				must.True(t, has("address "+theirs))
				must.True(t, has("route "+route+" by 10.55.0.9"))
				must.True(t, has("mtu 1300"))
				must.Len(t, 2, missing, must.Sprint(missing)) // the interface, in each list
			case "a neighbor":
				must.True(t, has("neighbor 10.98.0.9 at "+strings.ReplaceAll(theirMAC.String(), ":", "")))
				must.False(t, has("neighbor 10.98.0.9 at 020101010109"))
			case "the MAC":
				checkAsPlugin(t, a, mac(theirMAC), a.addr+"/24")
			case "down":
				must.True(t, has("address "+a.addr+"/24"))
				must.True(t, has("up false"))
			case "the address":
				checkAsPlugin(t, a, hw, a.addr+"/24", "10.98.0.101/24")
			}
		})
	}
}

// An address that is good for a time only gets what is left of it, and one whose time is
// over does not come back.
func TestDirect_AddressWithAnEnd(t *testing.T) {
	h := newTestHost(t)
	a := h.alloc(t)
	h.giveIPv6(t, a)
	in(t, a, func(l *netlink.Handle) error {
		return errors.Join(addAddr(l, "eth0", "10.78.0.2/16", 90, 60), addAddr(l, "eth0", "fd00:97::2/64", 90, 60))
	})
	config := a.direct("a")
	k := &Network{proc: h.proc}
	left := func() map[string]uint32 {
		out := map[string]uint32{}
		in(t, a, func(l *netlink.Handle) error {
			link, err := l.LinkByName("eth0")
			if err != nil {
				return err
			}
			addresses, err := k.addressesOf(link.Attrs().Index)
			for _, a := range addresses {
				if a.ends() {
					out[a.prefix.String()] = a.valid
				}
			}
			return err
		})
		return out
	}
	ending := left()
	must.MapLen(t, 2, ending)

	for _, passed := range []uint32{30, 90} {
		n := h.network(t)
		// The guest gets no other time for them, so nobody tells it these addresses.
		must.SliceEqOp(t, []netip.Prefix{netip.MustParsePrefix(ownAddr6 + "/64")}, mustConnect(t, n, config).IPv6)
		n.now = func() (uint32, error) {
			now, err := secondsSinceStart()
			return now + passed, err
		}
		must.NoError(t, n.Disconnect(t.Context(), onlyID(config)))
		after := left()
		if passed == 90 {
			must.MapEmpty(t, after)
			continue
		}
		must.MapLen(t, len(ending), after)
		for addr, valid := range after {
			must.LessEq(t, ending[addr]-passed, valid, must.Sprint(addr))
		}
	}
}

// The next namespace of the allocation has the same path and another interface. Nothing
// of the old one counts there.
func TestDirect_NewNetworkWithTheSamePath(t *testing.T) {
	h := newTestHost(t)
	first := h.alloc(t)
	h.furnish(t, first)
	second := h.allocAt(t, first.addr)
	before := h.exact(t, second)
	path := filepath.Join(t.TempDir(), "network")
	replace := func(a *testAlloc) {
		_ = os.Remove(path)
		must.NoError(t, os.Symlink(pathOf(a), path))
	}
	config := first.direct("a")
	config.Network = path
	for _, reconnect := range []bool{false, true} {
		replace(first)
		lost := h.network(t)
		conn := mustConnect(t, lost, config)
		die(lost)
		replace(second)
		n := h.network(t)
		must.ErrorIs(t, n.Resume(t.Context(), conn), virt.ErrCardGone)
		if reconnect {
			again := mustConnect(t, n, config)
			must.NotEq(t, conn.Card.MAC, again.Card.MAC)
			must.NotEq(t, conn.Restore, again.Restore)
		}
		must.NoError(t, n.Disconnect(t.Context(), conn))
		must.Eq(t, before, h.exact(t, second))

		// Nobody put the first one back, so the test makes a new one.
		first = h.allocAt(t, first.addr)
	}
}

// An agent that starts again serves the guest, takes nothing from the interface, which has
// no address any more, and writes its rules anew.
func TestDirect_Resume(t *testing.T) {
	h := newTestHost(t)
	a := h.alloc(t)
	ended := h.network(t)
	conn := mustConnect(t, ended, a.direct("a"))
	vm := h.guest(t, conn)
	web := fmt.Sprintf("%s:%d", hostAddr, a.hostPort)
	reaches(t, h.outside, web, "a sees "+outsideAddr)
	open, reader, _, err := dial(h.outside, web, 0)
	must.NoError(t, err)
	defer open.Close()
	die(ended)

	connected := h.exact(t, a)
	network, err := ns.GetNS(pathOf(a))
	must.NoError(t, err)
	defer network.Close()
	must.NoError(t, removeRules(network))
	// The module can come while the guest runs.
	h.setIfThere(t, a, "bridge/bridge-nf-call-iptables", "1")
	n := h.network(t)
	must.NoError(t, n.Resume(t.Context(), conn))
	must.Eq(t, connected, h.exact(t, a))
	must.EqOp(t, a.addr, askForLease(t, vm).yours.String())
	must.NoError(t, open.SetDeadline(time.Now().Add(20*time.Second)))
	_, err = open.Write([]byte("still here"))
	must.NoError(t, err)
	got := make([]byte, len("still here"))
	_, err = io.ReadFull(reader, got)
	must.NoError(t, err)

	// Without the bridge the guest is cut off, although all interfaces are there.
	for _, name := range []string{"eth0", guestInterface} {
		in(t, a, func(l *netlink.Handle) error {
			link, err := l.LinkByName(name)
			if err != nil {
				return err
			}
			return l.LinkSetNoMaster(link)
		})
		must.ErrorIs(t, n.Resume(t.Context(), conn), virt.ErrCardGone)
		conn = mustConnect(t, n, a.direct("a"))
		must.NoError(t, n.Resume(t.Context(), conn))
	}
	must.NoError(t, n.Disconnect(t.Context(), conn))
	must.ErrorIs(t, n.Resume(t.Context(), conn), virt.ErrCardGone)
}

// The record is damaged or gone. Its copy in the connection says how it was.
func TestDirect_LostRecord(t *testing.T) {
	for name, lose := range map[string]func(path string) error{
		"damaged": func(path string) error { return os.WriteFile(path, []byte("{"), 0o600) },
		"gone":    os.Remove,
	} {
		t.Run(name, func(t *testing.T) { testLostRecord(t, lose) })
	}
}

func testLostRecord(t *testing.T, lose func(path string) error) {
	h := newTestHost(t)
	a := h.alloc(t)
	h.furnish(t, a)
	n := h.network(t)
	var said bytes.Buffer
	n.log = hclog.New(&hclog.LoggerOptions{Output: &said, Level: hclog.Warn})
	const notBack = "does not get back"
	connect := func(config *virt.CardConfig) *virt.Connection {
		t.Helper()
		conn := mustConnect(t, n, config)
		must.NoError(t, lose(n.records.path(config.ID, config.Name)))
		said.Reset()
		return conn
	}
	config := a.direct("a")
	before := h.exact(t, a)
	conn := connect(config)
	must.NoError(t, n.Disconnect(t.Context(), conn))
	must.Eq(t, before, h.exact(t, a))
	must.SliceEmpty(t, h.files(t))
	must.StrContains(t, said.String(), "record")
	must.StrNotContains(t, said.String(), notBack)

	// Now there is no record because all is done, and the copy changes nothing.
	in(t, a, func(l *netlink.Handle) error {
		link, err := l.LinkByName("eth0")
		if err != nil {
			return err
		}
		return l.NeighDel(&netlink.Neigh{LinkIndex: link.Attrs().Index, IP: net.ParseIP("10.98.0.9")})
	})
	changed := h.exact(t, a)
	must.NotEq(t, before, changed)
	said.Reset()
	must.NoError(t, n.Disconnect(t.Context(), conn))
	must.Eq(t, changed, h.exact(t, a))
	must.EqOp(t, "", said.String())

	// The other mode changes only settings.
	settings := h.snapshot(t, a)
	conn = connect(a.config("a", macA))
	must.NoError(t, n.Disconnect(t.Context(), conn))
	must.Eq(t, settings, h.snapshot(t, a))

	// The interfaces of the host are gone too, but the interface has not its own MAC.
	conn = connect(config)
	must.NoError(t, n.removeLinks(deviceNames(config.ID, config.Name)))
	must.NoError(t, n.Disconnect(t.Context(), conn))
	must.Eq(t, changed, h.exact(t, a))

	// The copy is not that of this network, and says nothing about it.
	other := h.allocAt(t, a.addr)
	path := filepath.Join(t.TempDir(), "network")
	must.NoError(t, os.Symlink(pathOf(a), path))
	moved := *config
	moved.Network = path
	conn = connect(&moved)
	must.NoError(t, os.Remove(path))
	must.NoError(t, os.Symlink(pathOf(other), path))
	before = h.exact(t, other)
	must.NoError(t, n.Disconnect(t.Context(), conn))
	must.Eq(t, before, h.exact(t, other))
	must.SliceEmpty(t, h.files(t))

	// Without the copy, the bridge and the rules go, but the address is lost. No later
	// Connect takes that for the network of the plugin.
	config = other.direct("a")
	conn = connect(config)
	conn.Restore = nil
	must.NoError(t, n.Disconnect(t.Context(), conn))
	must.StrContains(t, said.String(), notBack)
	for _, line := range h.snapshot(t, other) {
		must.StrNotContains(t, line, tableName)
		must.StrNotContains(t, line, guestInterface)
	}
	must.SliceEmpty(t, h.files(t))
	_, err := n.Connect(t.Context(), config)
	must.ErrorContains(t, err, "does not have the address")
}

// The contract of virt.HostNetwork for this mode.
func TestDirect_Contract(t *testing.T) {
	requireRoot(t)
	virttest.RunNetworkTests(t, func(tb testing.TB) *virttest.NetworkHost {
		t := tb.(*testing.T)
		h := newTestHost(t)
		dir := t.TempDir()
		addrs := map[string]string{}
		var client *Network
		return &virttest.NetworkHost{
			Client: func(testing.TB) virt.HostNetwork {
				if client != nil {
					die(client)
				}
				client = h.network(t)
				return client
			},
			NewConfig: func(testing.TB) *virt.CardConfig {
				a := h.alloc(t)
				c := a.direct(fmt.Sprint(h.allocs))
				c.Network = filepath.Join(dir, fmt.Sprint(h.allocs))
				addrs[c.Network] = a.addr
				if h.hasIPv6() {
					h.giveIPv6At(t, a, fmt.Sprintf("fd00:98::%x", 1+h.allocs))
				}
				must.NoError(t, os.Symlink(pathOf(a), c.Network))
				return c
			},
			EndNetwork: func(_ testing.TB, network string) { must.NoError(t, os.Remove(network)) },
			RenewNetwork: func(_ testing.TB, network string) {
				must.NoError(t, os.Remove(network))
				must.NoError(t, os.Symlink(pathOf(h.allocAt(t, addrs[network])), network))
			},
			IPv6: func(testing.TB, *virt.CardConfig) ([]netip.Prefix, netip.Addr) {
				if !h.hasIPv6() {
					t.Skip("the kernel has no IPv6")
				}
				return []netip.Prefix{netip.MustParsePrefix(fmt.Sprintf("fd00:98::%x/64", 1+h.allocs))}, netip.MustParseAddr(nodeAddr6)
			},
		}
	})
}
