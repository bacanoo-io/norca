// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package hostnet

import (
	"fmt"
	"net/netip"
	"testing"

	"github.com/bacanoo-io/norca/norca/drivers/vm/virt"
	"github.com/shoenig/test/must"
)

func testRoutes(texts ...string) (out []guestRoute) {
	for _, text := range texts {
		var dest, via string
		_, _ = fmt.Sscan(text, &dest, &via)
		r := guestRoute{dest: netip.MustParsePrefix(dest)}
		if via != "" {
			r.via = netip.MustParseAddr(via)
		}
		out = append(out, r)
	}
	return out
}

// TestNewLease_Routes: what a guest is told of the network of an operator.
func TestNewLease_Routes(t *testing.T) {
	const gateway = "10.98.0.1"
	var many []string
	for i := range 40 {
		many = append(many, fmt.Sprintf("172.16.%d.0/24 %s", i, gateway))
	}
	for _, tc := range []struct {
		name    string
		addr    string
		routes  []string
		mask    []byte
		routers []byte
		want    string // option 121
		left    int
	}{
		{"address and gateway are enough", "10.98.0.2/24", []string{"0.0.0.0/0 " + gateway},
			[]byte{255, 255, 255, 0}, []byte{10, 98, 0, 1}, "", 0},
		{"no gateway", "10.98.0.2/24", nil, []byte{255, 255, 255, 0}, nil, "", 0},
		{"a pair of interfaces to the node", "10.98.0.2/32", []string{gateway + "/32", "10.98.0.0/24 " + gateway, "0.0.0.0/0 " + gateway},
			[]byte{255, 255, 255, 255}, []byte{10, 98, 0, 1},
			"\x20\x0a\x62\x00\x01\x00\x00\x00\x00" + "\x18\x0a\x62\x00\x0a\x62\x00\x01" + "\x00\x0a\x62\x00\x01", 0},
		{"a gateway outside of the network", "10.98.0.2/24", []string{"0.0.0.0/0 169.254.1.1"},
			[]byte{255, 255, 255, 0}, []byte{169, 254, 1, 1}, "\x20\xa9\xfe\x01\x01\x00\x00\x00\x00" + "\x00\xa9\xfe\x01\x01", 0},
		{"one more route", "10.98.0.2/24", []string{"0.0.0.0/0 " + gateway, "172.16.128.0/17 10.98.0.9", "10.3.0.0/20"},
			[]byte{255, 255, 255, 0}, []byte{10, 98, 0, 1},
			"\x14\x0a\x03\x00\x00\x00\x00\x00" + "\x00\x0a\x62\x00\x01" + "\x11\xac\x10\x80\x0a\x62\x00\x09", 0},
		{"more than there is room for", "10.98.0.2/24", append([]string{"0.0.0.0/0 " + gateway}, many...),
			[]byte{255, 255, 255, 0}, []byte{10, 98, 0, 1}, "-", 40 - (255-5)/8},
	} {
		t.Run(tc.name, func(t *testing.T) {
			g := &guestNetwork{addr: netip.MustParsePrefix(tc.addr), routes: testRoutes(tc.routes...)}
			for _, r := range g.routes {
				if r.dest.Bits() == 0 {
					g.gateway = r.via
				}
			}
			l, left := newLease(testGuest, testGateway, testNetwork.gateway, g, 1500, &virt.CardConfig{})
			must.Len(t, tc.left, left)
			f, ok := reply(newRequest(discover).frame(), l)
			must.True(t, ok)
			a := readAnswer(t, f)
			must.EqOp(t, "10.98.0.2", a.yours.String())
			must.EqOp(t, "192.0.0.1", a.source.String())
			must.Eq(t, testNetwork.gateway.AsSlice(), a.options[54])
			must.Eq(t, tc.mask, a.options[1])
			must.Eq(t, tc.routers, a.options[3])
			switch tc.want {
			case "":
				must.MapNotContainsKey(t, a.options, 121)
			case "-":
				must.Positive(t, len(a.options[121]))
			default:
				must.Eq(t, tc.want, string(a.options[121]))
			}
		})
	}
}

// TestNewLease_MoreAddresses: DHCP gives one address of IPv4, and the others are named.
// Those of IPv6 are not missing, because the driver tells them to the guest, but not each
// route.
func TestNewLease_MoreAddresses(t *testing.T) {
	g := &guestNetwork{addr: netip.MustParsePrefix("10.98.0.2/24"),
		own:  []netip.Addr{netip.MustParseAddr("10.98.0.2"), netip.MustParseAddr("10.98.0.3"), netip.MustParseAddr("fd00::2")},
		own6: []netip.Prefix{netip.MustParsePrefix("fd00::2/64")}, more: []netip.Prefix{netip.MustParsePrefix("fd05::/64")}}
	_, left := newLease(testGuest, testGateway, testNetwork.gateway, g, 1500, &virt.CardConfig{})
	must.Eq(t, []string{"address 10.98.0.3", "route to fd05::/64"}, left)
}

// TestReply_ByTheGateway: the server is in no network of the guest, so a guest that
// renews its lease sends to the MAC of its gateway.
func TestReply_ByTheGateway(t *testing.T) {
	g := &guestNetwork{addr: netip.MustParsePrefix("10.98.0.2/24"), gateway: netip.MustParseAddr("10.98.0.1")}
	l, _ := newLease(testGuest, testGateway, testNetwork.gateway, g, 1500, &virt.CardConfig{})
	r := newRequest(ask)
	r.to, r.ciaddr, r.source, r.dest = mac{2, 9, 9, 9, 9, 9}, "10.98.0.2", "10.98.0.2", "192.0.0.1"
	f, ok := reply(r.frame(), l)
	must.True(t, ok)
	must.EqOp(t, "10.98.0.2", readAnswer(t, f).yours.String())

	r.dest = "10.98.0.1" // another server
	_, ok = reply(r.frame(), l)
	must.False(t, ok)
	r.dest = "255.255.255.255" // no guest does this
	_, ok = reply(r.frame(), l)
	must.False(t, ok)
}
