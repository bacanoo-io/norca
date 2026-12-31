// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package hostnet

import (
	"cmp"
	"encoding/binary"
	"fmt"
	"net/netip"
	"slices"
	"strings"
	"testing"

	"github.com/bacanoo-io/norca/norca/drivers/vm/virt"
	"github.com/shoenig/test/must"
)

// The messages as the kernel lists them. Those of the kernel have more in them than what
// it takes back.

const testLink = 7

func familyOf(a netip.Addr) byte {
	if a.Is6() {
		return familyIPv6
	}
	return familyIPv4
}

func bytesOf(kind uint16, a netip.Addr) attribute { return attribute{kind, a.AsSlice()} }

func addressMessage(link uint32, cidr string, flags, preferred, valid uint32, more ...attribute) []byte {
	p := netip.MustParsePrefix(cidr)
	head := []byte{familyOf(p.Addr()), byte(p.Bits()), byte(flags), 0, 0, 0, 0, 0}
	binary.NativeEndian.PutUint32(head[4:], link)
	as := attributes{bytesOf(addressPeer, p.Addr())}
	if p.Addr().Is4() {
		as = append(as, bytesOf(addressLocal, p.Addr()))
	}
	as = append(as, more...)
	return append(as, number(addressFlags, flags), number(addressLifetimes, preferred, valid, 1234, 5678)).message(head)
}

type testRoute struct {
	link     uint32
	dest     string
	via      string
	source   string
	table    uint32
	kind     byte // unicast if it is 0
	protocol byte
	flags    uint32
	expires  uint32 // 1/100 s
	more     attributes
}

func (r testRoute) message() []byte {
	p := netip.MustParsePrefix(r.dest)
	head := make([]byte, routeHead)
	head[0], head[1], head[4], head[5], head[7] = familyOf(p.Addr()), byte(p.Bits()), byte(min(r.table, 252)), r.protocol, cmp.Or(r.kind, kindUnicast)
	if r.table < 256 {
		head[4] = byte(r.table)
	}
	binary.NativeEndian.PutUint32(head[8:], r.flags)
	as := attributes{number(routeTable, r.table)}
	if p.Bits() > 0 {
		as = append(as, bytesOf(routeDest, p.Addr()))
	}
	if r.source != "" {
		as = append(as, bytesOf(routeSource, netip.MustParseAddr(r.source)))
	}
	if r.via != "" {
		as = append(as, bytesOf(routeGateway, netip.MustParseAddr(r.via)))
	}
	if r.link != 0 {
		as = append(as, number(routeLink, r.link))
	}
	if p.Addr().Is6() {
		as = append(as, number(routeCacheInfo, 1, 2, r.expires, 0, 0, 0, 0, 0))
	}
	return append(as, r.more...).message(head)
}

func neighborMessage(link uint32, addr string, state uint16, flags byte) []byte {
	a := netip.MustParseAddr(addr)
	head := make([]byte, neighborHead)
	head[0], head[10] = familyOf(a), flags
	binary.NativeEndian.PutUint32(head[4:], link)
	binary.NativeEndian.PutUint16(head[8:], state)
	as := attributes{bytesOf(neighborDest, a), {neighborMAC, []byte{2, 1, 2, 3, 4, 5}}, number(3, 1, 2, 3, 4), number(4, 0)}
	return as.message(head)
}

func (r *route) String() string {
	return fmt.Sprintf("%s by %s table %d", r.dest, r.via, r.table)
}

func names[T any](t *testing.T, messages [][]byte, read func([]byte) (T, error), name func(T) string) (out []string) {
	t.Helper()
	all, err := readAll(messages, read)
	must.NoError(t, err)
	for _, v := range all {
		out = append(out, name(v))
	}
	return out
}

func testState(t *testing.T) *linkState {
	t.Helper()
	s := &linkState{Index: testLink, MAC: "02:00:00:00:00:09", NoIPv6: "0"}
	must.NoError(t, s.keep(1000, [][]byte{
		addressMessage(1, "127.0.0.1/8", 0x80, forever, forever),
		addressMessage(testLink, "10.98.0.2/24", 0x80, forever, forever, attribute{3, []byte("eth0\x00")}),
		addressMessage(testLink, "10.98.0.3/24", 0x81, forever, forever),
		addressMessage(testLink, "fd00::2/64", 0x0, 100, 300),
		addressMessage(testLink, "fd00::abc/64", 0x1, 100, 300), // for privacy
		addressMessage(testLink, "fe80::9/64", 0x80, forever, forever),
	}, [][]byte{
		testRoute{link: testLink, dest: "0.0.0.0/0", via: "10.98.0.1", table: tableMain, protocol: 3}.message(),
		testRoute{link: testLink, dest: "10.98.0.0/24", source: "10.98.0.2", table: tableMain, protocol: protocolKernel, flags: 0x11}.message(),
		testRoute{link: testLink, dest: "10.98.0.2/32", source: "10.98.0.2", table: tableLocal, protocol: protocolKernel}.message(),
		testRoute{link: 9, dest: "172.16.0.0/16", table: tableMain}.message(),
		testRoute{link: 9, dest: "172.17.0.0/16", source: "10.98.0.3", table: tableMain}.message(),
		testRoute{link: testLink, dest: "10.5.0.0/16", via: "10.98.0.7", table: 1000}.message(),
		testRoute{link: testLink, dest: "fd01::/64", via: "fd00::1", table: tableMain, expires: 6001}.message(),
		testRoute{link: testLink, dest: "fd02::/64", table: tableMain}.message(),
		testRoute{dest: "10.60.0.0/16", kind: 6, table: tableMain}.message(),       // blackhole
		testRoute{link: 1, dest: "fd60::/64", kind: 7, table: tableMain}.message(), // unreachable
		testRoute{dest: "10.61.0.0/16", kind: 8, table: 1000}.message(),            // prohibit
		testRoute{link: 1, dest: "fd61::/64", kind: 7, table: tableMain, protocol: protocolKernel}.message(),
		testRoute{link: testLink, dest: "10.98.0.255/32", kind: 3, table: tableMain}.message(), // broadcast
	}, [][]byte{
		neighborMessage(testLink, "10.98.0.1", neighborByHand, 0),
		neighborMessage(testLink, "10.98.0.8", 2, 0), // the kernel found it
		neighborMessage(testLink, "10.98.0.9", 0, neighborFlagProxy),
		neighborMessage(9, "10.98.0.10", neighborByHand, 0),
	}))
	return s
}

func addressName(a *address) string { return a.prefix.String() }

// TestState_Keep: what belongs to the interface, also after the way into a file.
func TestState_Keep(t *testing.T) {
	conn := &virt.Connection{Config: virt.CardConfig{ID: testID, Name: "main", Network: "/run/netns/a"}}
	var err error
	conn.Restore, err = (&record{ID: testID, Card: "main", Network: "/run/netns/a", Interface: testState(t)}).restore()
	must.NoError(t, err)
	rec, err := copyOf(conn)
	must.NoError(t, err)
	s := rec.Interface
	must.Eq(t, testState(t), s)
	conn.Config.Name = "other"
	_, err = copyOf(conn)
	must.ErrorContains(t, err, "another card")
	_, err = copyOf(&virt.Connection{})
	must.ErrorContains(t, err, "does not say")

	must.EqOp(t, 1000, s.At)
	must.Eq(t, []string{"10.98.0.2/24", "10.98.0.3/24", "fd00::2/64", "fe80::9/64"}, names(t, s.Addresses, readAddress, addressName))
	must.Eq(t, []string{
		"0.0.0.0/0 by 10.98.0.1 table 254",
		"10.98.0.0/24 by invalid IP table 254",
		"172.17.0.0/16 by invalid IP table 254",
		"10.5.0.0/16 by 10.98.0.7 table 1000",
		"fd01::/64 by fd00::1 table 254",
		"fd02::/64 by invalid IP table 254",
		"10.98.0.255/32 by invalid IP table 254",
	}, names(t, s.Routes, readRoute, (*route).String))
	must.SliceEqOp(t, []netip.Prefix{netip.MustParsePrefix("10.60.0.0/16"), netip.MustParsePrefix("fd60::/64"),
		netip.MustParsePrefix("10.61.0.0/16")}, s.Refused)
	must.Eq(t, []string{"10.98.0.1", "10.98.0.9"}, names(t, s.Neighbors, readNeighbor, func(n *neighbor) string { return n.addr.String() }))

	// With nothing that ends, the time says nothing.
	s = &linkState{Index: testLink}
	must.NoError(t, s.keep(1000, [][]byte{addressMessage(testLink, "10.98.0.2/24", 0x80, forever, forever)}, nil, nil))
	must.Zero(t, s.At)
	must.Zero(t, s.passed(5000))

	for _, m := range [][]byte{{}, {2, 24, 0, 0, 7, 0, 0, 0, 200, 0, 1, 0}, {2, 24, 0, 0, 7, 0, 0, 0, 1, 0, 1, 0}} {
		must.Error(t, (&linkState{}).keep(0, [][]byte{m}, nil, nil))
		must.Error(t, (&linkState{}).keep(0, nil, [][]byte{append(make([]byte, 4), m...)}, nil))
		must.Error(t, (&linkState{}).keep(0, nil, nil, [][]byte{append(make([]byte, 4), m...)}))
	}
}

// TestAddress_Message: the kernel gets back what it listed, but nothing that it sets by
// itself, and with the time that is left.
func TestAddress_Message(t *testing.T) {
	a, err := readAddress(addressMessage(testLink, "fd00::2/64", 0x80|0x40|0x20|0x08|0x200, 100, 300, attribute{9, []byte{1, 0, 0, 0}}))
	must.NoError(t, err)
	for _, tc := range []struct {
		passed, preferred, valid uint32
		ok                       bool
	}{{0, 100, 300, true}, {40, 60, 260, true}, {100, 0, 200, true}, {299, 0, 1, true}, {300, 0, 0, false}, {900, 0, 0, false}} {
		m, ok := a.message(tc.passed, 0)
		must.Eq(t, tc.ok, ok)
		if !ok {
			continue
		}
		got, err := readAddress(m)
		must.NoError(t, err)
		must.EqOp(t, "fd00::2/64", got.prefix.String())
		must.EqOp(t, tc.preferred, got.preferred)
		must.EqOp(t, tc.valid, got.valid)
		must.EqOp(t, 0x200, got.flags)
		must.Eq(t, []byte{1, 0, 0, 0}, got.attrs.get(9))
	}
	m, _ := a.message(0, flagNoDAD)
	got, err := readAddress(m)
	must.NoError(t, err)
	must.EqOp(t, 0x202, got.flags)

	a, err = readAddress(addressMessage(testLink, "10.98.0.2/24", 0x80, forever, forever))
	must.NoError(t, err)
	m, ok := a.message(1<<30, 0)
	must.True(t, ok)
	got, err = readAddress(m)
	must.NoError(t, err)
	must.False(t, got.ends())
}

func TestRoute_Message(t *testing.T) {
	mtu := attribute{8 | 0x8000, []byte{8, 0, 2, 0, 0x78, 5, 0, 0}}
	r, err := readRoute(testRoute{link: testLink, dest: "fd01::/64", via: "fd00::1", table: tableMain,
		flags: 0x200 | 0x10 | 0x4, expires: 6001, more: attributes{mtu, number(routeNextHopID, 5)}}.message())
	must.NoError(t, err)
	must.EqOp(t, 61, r.expires)
	must.EqOp(t, 4, binary.NativeEndian.Uint32(r.head[8:]))
	must.Nil(t, r.attrs.get(routeCacheInfo))
	must.Nil(t, r.attrs.get(routeNextHopID))
	must.Eq(t, mtu.value, r.attrs.get(8))

	m, ok := r.message(20)
	must.True(t, ok)
	got, err := readRoute(m)
	must.NoError(t, err)
	must.EqOp(t, 41, got.expires)
	must.True(t, r.same(got))
	_, ok = r.message(61)
	must.False(t, ok)

	// More than one way. The kernel marks those that do not work now.
	hop := func(link uint32, flags byte, via string) []byte {
		b := attributes{bytesOf(routeGateway, netip.MustParseAddr(via))}.message([]byte{0, 0, flags, 1, 0, 0, 0, 0})
		binary.NativeEndian.PutUint16(b, uint16(len(b)))
		binary.NativeEndian.PutUint32(b[4:], link)
		return b
	}
	r, err = readRoute(testRoute{dest: "10.6.0.0/16", table: tableMain,
		more: attributes{{routeHops, append(hop(3, 0x11, "10.9.0.1"), hop(testLink, 4, "10.98.0.1")...)}}}.message())
	must.NoError(t, err)
	must.Eq(t, []uint32{3, testLink}, r.links)
	must.True(t, r.gateway)
	must.EqOp(t, "10.9.0.1", r.via.String())
	must.Eq(t, append(hop(3, 0, "10.9.0.1"), hop(testLink, 4, "10.98.0.1")...), r.attrs.get(routeHops))

	_, err = readRoute(testRoute{dest: "10.6.0.0/16", table: tableMain, more: attributes{{routeHops, []byte{99, 0, 0, 0, 1, 0, 0, 0}}}}.message())
	must.Error(t, err)
}

// TestInOrder: a gateway is known before the routes by it, and of two routes with the
// same target the first one stays the first.
func TestInOrder(t *testing.T) {
	var routes []*route
	for _, r := range []testRoute{
		{link: 1, dest: "0.0.0.0/0", via: "10.98.0.1", table: tableMain},
		{link: 1, dest: "10.5.0.0/16", via: "10.98.0.2", table: tableMain},
		{link: 1, dest: "10.5.0.0/16", table: tableMain},
		{link: 1, dest: "10.5.0.0/16", via: "10.98.0.1", table: tableMain},
		{link: 1, dest: "10.6.0.0/16", via: "10.98.0.1", table: tableMain},
		{link: 1, dest: "10.6.0.0/16", table: tableMain},
		{link: 1, dest: "10.98.0.0/24", table: tableMain},
		{link: 1, dest: "10.5.0.0/16", table: 1000},
	} {
		got, err := readRoute(r.message())
		must.NoError(t, err)
		routes = append(routes, got)
	}
	var got []string
	for _, r := range inOrder(routes) {
		got = append(got, r.String())
	}
	must.Eq(t, []string{
		"10.98.0.0/24 by invalid IP table 254",
		"10.5.0.0/16 by invalid IP table 1000",
		"0.0.0.0/0 by 10.98.0.1 table 254",
		"10.5.0.0/16 by 10.98.0.2 table 254",
		"10.5.0.0/16 by invalid IP table 254",
		"10.5.0.0/16 by 10.98.0.1 table 254",
		"10.6.0.0/16 by 10.98.0.1 table 254",
		"10.6.0.0/16 by invalid IP table 254",
	}, got)
}

func TestState_Guest(t *testing.T) {
	g, err := testState(t).guest(netip.MustParseAddr("10.98.0.2"))
	must.NoError(t, err)
	must.EqOp(t, "10.98.0.2/24", g.addr.String())
	must.EqOp(t, "10.98.0.1", g.gateway.String())
	must.Len(t, 2, g.ipv4())
	must.Len(t, 1, g.ipv6())
	must.SliceEmpty(t, g.own6)
	must.Eq(t, []string{"address fd00::2, which ends", "neighbor 10.98.0.1", "refused route to 10.60.0.0/16",
		"refused route to fd60::/64", "refused route to 10.61.0.0/16"}, g.lost)
	must.Eq(t, testRoutes("0.0.0.0/0 10.98.0.1", "10.5.0.0/16 10.98.0.7"), g.routes)
	_, err = testState(t).guest(netip.MustParseAddr("10.98.0.4"))
	must.ErrorContains(t, err, "does not have the address 10.98.0.4")

	for name, tc := range map[string]struct {
		routes  []testRoute
		addr    string
		gateway string
		want    []guestRoute
		lost    []string
	}{
		// The plugin removes the route of the kernel and makes two others.
		"ptp": {[]testRoute{
			{link: testLink, dest: "0.0.0.0/0", via: "10.98.0.1", table: tableMain},
			{link: testLink, dest: "10.98.0.0/24", via: "10.98.0.1", table: tableMain},
			{link: testLink, dest: "10.98.0.1/32", table: tableMain},
		}, "10.98.0.2/32", "10.98.0.1", testRoutes("0.0.0.0/0 10.98.0.1", "10.98.0.0/24 10.98.0.1", "10.98.0.1/32"), nil},
		// The main table counts, and then the metric.
		"more tables": {[]testRoute{
			{link: testLink, dest: "0.0.0.0/0", via: "10.98.0.7", table: 100},
			{link: testLink, dest: "10.98.0.0/24", table: 100},
			{link: testLink, dest: "0.0.0.0/0", via: "10.98.0.8", table: tableMain, more: attributes{number(routeMetric, 200)}},
			{link: testLink, dest: "0.0.0.0/0", via: "10.98.0.9", table: tableMain, more: attributes{number(routeMetric, 100)}},
			{link: 9, dest: "0.0.0.0/0", via: "10.99.0.9", table: tableMain},
		}, "10.98.0.2/24", "10.98.0.9", testRoutes("0.0.0.0/0 10.98.0.9"), nil},
		// DHCP cannot name such a gateway.
		"a gateway of IPv6": {[]testRoute{
			{link: testLink, dest: "10.98.0.0/24", table: tableMain},
			{link: testLink, dest: "0.0.0.0/0", via: "fe80::1", table: tableMain},
		}, "10.98.0.2/24", "invalid IP", nil, []string{"route to 0.0.0.0/0"}},
		"no routes": {nil, "10.98.0.2/32", "invalid IP", nil, nil},
	} {
		s := &linkState{Index: testLink, Addresses: [][]byte{addressMessage(testLink, "10.98.0.2/24", 0x80, forever, forever)}}
		for _, r := range tc.routes {
			s.Routes = append(s.Routes, r.message())
		}
		g, err := s.guest(netip.MustParseAddr("10.98.0.2"))
		must.NoError(t, err)
		must.EqOp(t, tc.addr, g.addr.String(), must.Sprint(name))
		must.EqOp(t, tc.gateway, g.gateway.String(), must.Sprint(name))
		must.Eq(t, tc.want, g.routes, must.Sprint(name))
		must.Eq(t, tc.lost, g.lost, must.Sprint(name))
	}
}

// TestState_GuestIPv6: what the driver tells the guest of a network with IPv6.
func TestState_GuestIPv6(t *testing.T) {
	kernel := func(dest string) testRoute {
		return testRoute{link: testLink, dest: dest, table: tableMain, protocol: protocolKernel}
	}
	ownNet, linkNet := kernel("fd00::/64"), kernel("fe80::/64")
	gateway := func(via string, metric uint32) testRoute {
		return testRoute{link: testLink, dest: "::/0", via: via, table: tableMain, more: attributes{number(routeMetric, metric)}}
	}
	for name, tc := range map[string]struct {
		addresses []string
		routes    []testRoute
		want      []string
		gateway   string
		lost      []string
	}{
		"bridge": {[]string{"fd00::2/64", "fe80::9/64"}, []testRoute{ownNet, linkNet, gateway("fd00::1", 1024)},
			[]string{"fd00::2/64"}, "fd00::1", nil},
		// The plugin removes the route of the kernel and makes two others.
		"ptp": {[]string{"fd00::2/64"}, []testRoute{gateway("fd00::1", 1024), kernel("fd00::1/128"),
			{link: testLink, dest: "fd00::/64", via: "fd00::1", table: tableMain}},
			[]string{"fd00::2/128"}, "fd00::1", nil},
		"a gateway of the link, and the smaller metric": {[]string{"fd00::3/64", "2001:db8::3/64"},
			[]testRoute{ownNet, kernel("2001:db8::/64"), gateway("fd00::7", 200), gateway("fe80::1", 100)},
			[]string{"fd00::3/64", "2001:db8::3/64"}, "fe80::1", nil},
		"more routes": {[]string{"fd00::2/64"}, []testRoute{ownNet, gateway("fd00::1", 1), kernel("fd06::/64"),
			{link: testLink, dest: "fd05::/64", via: "fd00::7", table: tableMain},
			{link: testLink, dest: "fd07::/64", via: "fd00::1", table: tableMain},
			{link: 9, dest: "fd08::/64", via: "fd00::7", table: tableMain}},
			[]string{"fd00::2/64"}, "fd00::1", []string{"route to fd06::/64", "route to fd05::/64"}},
		"no gateway": {[]string{"fd00::2/64"}, []testRoute{ownNet}, []string{"fd00::2/64"}, "invalid IP", nil},
		"no address for the gateway": {[]string{"fe80::9/64"}, []testRoute{linkNet, gateway("fe80::1", 1024), kernel("fd06::/64")},
			nil, "invalid IP", nil},
		"no IPv6": {nil, []testRoute{linkNet, {link: testLink, dest: "0.0.0.0/0", via: "10.98.0.1", table: tableMain}}, nil, "invalid IP", nil},
	} {
		t.Run(name, func(t *testing.T) {
			s := &linkState{Index: testLink}
			for _, a := range append([]string{"10.98.0.2/24"}, tc.addresses...) {
				s.Addresses = append(s.Addresses, addressMessage(testLink, a, 0x80, forever, forever))
			}
			for _, r := range tc.routes {
				s.Routes = append(s.Routes, r.message())
			}
			g, err := s.guest(netip.MustParseAddr("10.98.0.2"))
			must.NoError(t, err)
			var got []string
			for _, p := range g.own6 {
				got = append(got, p.String())
			}
			must.Eq(t, tc.want, got)
			must.EqOp(t, tc.gateway, g.gateway6.String())
			must.Eq(t, tc.lost, g.lost)
		})
	}
}

// An address that ends is not told, and one that the kernel only prefers no more is.
func TestState_GuestLifetimes(t *testing.T) {
	net := func(dest string) []byte {
		return testRoute{link: testLink, dest: dest, table: tableMain, protocol: protocolKernel}.message()
	}
	s := &linkState{Index: testLink, Addresses: [][]byte{
		addressMessage(testLink, "10.98.0.2/24", 0x80, forever, forever),
		addressMessage(testLink, "fd00::2/64", 0x80, 0, forever),
		addressMessage(testLink, "fd01::2/64", 0, 100, 300),
	}, Routes: [][]byte{net("fd00::/64"), net("fd01::/64")}}
	g, err := s.guest(netip.MustParseAddr("10.98.0.2"))
	must.NoError(t, err)
	must.SliceEqOp(t, []netip.Prefix{netip.MustParsePrefix("fd00::2/64")}, g.own6)
	must.Eq(t, []string{"address fd01::2, which ends"}, g.lost)
	must.Len(t, 2, g.ipv6()) // it can use both

	// With only such addresses, a gateway is of no use.
	s.Addresses = slices.Delete(s.Addresses, 1, 2)
	s.Routes = append(s.Routes, testRoute{link: testLink, dest: "::/0", via: "fe80::1", table: tableMain}.message())
	g, err = s.guest(netip.MustParseAddr("10.98.0.2"))
	must.NoError(t, err)
	must.SliceEmpty(t, g.own6)
	must.False(t, g.gateway6.IsValid())
}

func TestLinkLocal(t *testing.T) {
	must.EqOp(t, "fe80::5054:ff:fe01:203", linkLocal(testGuest).String())
	must.True(t, strings.HasPrefix(linkLocal(mac{2}).String(), "fe80::ff:fe00"))
}

// FuzzMessages: whatever is in a message, there is no panic, and what was read is read
// again as the same.
func FuzzMessages(f *testing.F) {
	f.Add(addressMessage(testLink, "fd00::2/64", 0, 100, 300))
	f.Add(testRoute{link: testLink, dest: "0.0.0.0/0", via: "10.98.0.1", table: tableMain}.message())
	f.Add(neighborMessage(testLink, "10.98.0.1", neighborByHand, 0))
	f.Fuzz(func(t *testing.T, m []byte) {
		if a, err := readAddress(m); err == nil {
			if out, ok := a.message(0, 0); ok {
				_, err = readAddress(out)
				must.NoError(t, err)
			}
		}
		if r, err := readRoute(m); err == nil {
			if out, ok := r.message(0); ok {
				again, err := readRoute(out)
				must.NoError(t, err)
				must.True(t, r.same(again))
			}
		}
		if n, err := readNeighbor(m); err == nil {
			_, err = readNeighbor(n.message())
			must.NoError(t, err)
		}
	})
}
