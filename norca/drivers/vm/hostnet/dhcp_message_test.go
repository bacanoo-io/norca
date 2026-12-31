// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package hostnet

import (
	"bytes"
	"encoding/binary"
	"net/netip"
	"slices"
	"strings"
	"testing"

	"github.com/bacanoo-io/norca/norca/drivers/vm/virt"
	"github.com/shoenig/test/must"
)

const (
	discover = 1
	offer    = 2
	ask      = 3
	decline  = 4
	ack      = 5
	nak      = 6
	release  = 7
	inform   = 8
)

var (
	testGuest   = mac{0x52, 0x54, 0, 1, 2, 3}
	testGateway = mac{2, 0, 0, 0, 0, 1}
	toAll       = mac{0xff, 0xff, 0xff, 0xff, 0xff, 0xff}
	testNetwork = &guestNetwork{addr: netip.MustParsePrefix("192.0.0.2/29"), gateway: netip.MustParseAddr("192.0.0.1")}
)

func testLease() *lease {
	l, _ := newLease(testGuest, testGateway, testNetwork.gateway, testNetwork, 1450, &virt.CardConfig{
		DNS:      []netip.Addr{netip.MustParseAddr("10.0.0.53"), netip.MustParseAddr("10.0.0.54")},
		Search:   []string{"example.com", "corp.example.com."},
		Hostname: "web-0",
	})
	return l
}

// testRequest is a request as a guest sends it. The zero values are left out.
type testRequest struct {
	from, to     mac // Ethernet
	client       mac // in the message
	source, dest string
	port         uint16
	kind         byte
	requested    string // option 50
	server       string // option 54
	ciaddr       string
	broadcast    bool
	pad          int // options of one zero byte before the others
	frameEnd     int // bytes after the packet, as a short frame has them
	change       func(udp []byte)
}

func newRequest(kind byte) testRequest {
	return testRequest{from: testGuest, to: toAll, client: testGuest, source: "0.0.0.0", dest: "255.255.255.255", port: 67, kind: kind}
}

func (r testRequest) frame() []byte {
	m := make([]byte, 240)
	m[0], m[1], m[2] = 1, 1, 6
	copy(m[4:], "\xde\xad\xbe\xef")
	if r.broadcast {
		m[10] = 0x80
	}
	if r.ciaddr != "" {
		copy(m[12:], netip.MustParseAddr(r.ciaddr).AsSlice())
	}
	copy(m[28:], r.client[:])
	copy(m[236:], "\x63\x82\x53\x63")
	m = append(m, make([]byte, r.pad)...)
	m = append(m, 53, 1, r.kind)
	if r.requested != "" {
		m = append(append(m, 50, 4), netip.MustParseAddr(r.requested).AsSlice()...)
	}
	if r.server != "" {
		m = append(append(m, 54, 4), netip.MustParseAddr(r.server).AsSlice()...)
	}
	m = append(m, 55, 4, 1, 3, 6, 26, 255)

	udp := make([]byte, 8, 8+len(m))
	binary.BigEndian.PutUint16(udp, 68)
	binary.BigEndian.PutUint16(udp[2:], r.port)
	binary.BigEndian.PutUint16(udp[4:], uint16(8+len(m)))
	udp = append(udp, m...)
	if r.change != nil {
		r.change(udp)
	}

	f := append(append([]byte{}, r.to[:]...), r.from[:]...)
	f = append(f, 8, 0, 0x45, 0, 0, 0, 0, 1, 0, 0, 64, 17, 0, 0)
	f = append(f, netip.MustParseAddr(r.source).AsSlice()...)
	f = append(f, netip.MustParseAddr(r.dest).AsSlice()...)
	binary.BigEndian.PutUint16(f[16:], uint16(20+len(udp)))
	f = append(f, udp...)
	return append(f, make([]byte, r.frameEnd)...)
}

// testAnswer is an answer as a strict client reads it.
type testAnswer struct {
	to, from     mac
	source, dest netip.Addr
	ciaddr       netip.Addr
	yours        netip.Addr
	message      []byte
	options      map[byte][]byte
}

func onesSum(b []byte) uint16 {
	var s uint32
	for i, v := range b {
		if i%2 == 0 {
			s += uint32(v) << 8
		} else {
			s += uint32(v)
		}
	}
	for s > 0xffff {
		s = s&0xffff + s>>16
	}
	return uint16(s)
}

// readAnswer checks everything that a client could refuse.
func readAnswer(t testing.TB, f []byte) testAnswer {
	t.Helper()
	must.Greater(t, 14+20+8+240, len(f))
	must.LessEq(t, 14+576, len(f), must.Sprint("each client takes 576 bytes, not more"))
	must.Eq(t, []byte{8, 0, 0x45}, f[12:15])
	a := testAnswer{to: mac(f[:6]), from: mac(f[6:12]), options: map[byte][]byte{}}
	ip := f[14:]
	must.Eq(t, len(ip), int(binary.BigEndian.Uint16(ip[2:])))
	must.Eq(t, byte(17), ip[9])
	must.Eq(t, uint16(0xffff), onesSum(ip[:20]), must.Sprint("checksum of the IP header"))
	a.source, a.dest = netip.AddrFrom4([4]byte(ip[12:16])), netip.AddrFrom4([4]byte(ip[16:20]))
	udp := ip[20:]
	must.Eq(t, []byte{0, 67, 0, 68}, udp[:4])
	must.Eq(t, len(udp), int(binary.BigEndian.Uint16(udp[4:])))
	must.NotEq(t, uint16(0), binary.BigEndian.Uint16(udp[6:]), must.Sprint("zero says that there is no checksum"))
	pseudo := append(slices.Clone(ip[12:20]), 0, 17, udp[4], udp[5])
	must.Eq(t, uint16(0xffff), onesSum(append(pseudo, udp...)), must.Sprint("checksum of the packet"))
	m := udp[8:]
	must.GreaterEq(t, 300, len(m), must.Sprint("the least size of BOOTP"))
	must.Eq(t, []byte{2, 1, 6}, m[:3])
	must.Eq(t, "\x63\x82\x53\x63", string(m[236:240]))
	a.message, a.ciaddr, a.yours = m, netip.AddrFrom4([4]byte(m[12:16])), netip.AddrFrom4([4]byte(m[16:20]))
	o := m[240:]
	for o[0] != 255 {
		code, l := o[0], int(o[1])
		_, twice := a.options[code]
		must.False(t, twice, must.Sprintf("option %d is there twice", code))
		a.options[code] = o[2 : 2+l]
		o = o[2+l:]
	}
	must.Eq(t, 0, len(bytes.Trim(o[1:], "\x00")))
	return a
}

func TestReply(t *testing.T) {
	addr, server := netip.MustParseAddr("192.0.0.2"), netip.MustParseAddr("192.0.0.1")
	all, none := netip.MustParseAddr("255.255.255.255"), netip.IPv4Unspecified()
	with := func(kind byte, f func(r *testRequest)) testRequest {
		r := newRequest(kind)
		f(&r)
		return r
	}
	cases := []struct {
		name string
		req  testRequest
		want byte // 0 is no answer
	}{
		{"discover", newRequest(discover), offer},
		{"discover, asks for another address", with(discover, func(r *testRequest) { r.requested = "10.1.2.3" }), offer},
		{"discover with a broadcast flag", with(discover, func(r *testRequest) { r.broadcast = true }), offer},
		{"discover to the gateway", with(discover, func(r *testRequest) { r.to = testGateway }), offer},
		{"padding", with(discover, func(r *testRequest) { r.pad, r.frameEnd = 70, 30 }), offer},
		{"request", with(ask, func(r *testRequest) { r.requested, r.server = "192.0.0.2", "192.0.0.1" }), ack},
		{"request after a restart of the guest", with(ask, func(r *testRequest) { r.requested = "192.0.0.2" }), ack},
		{"request of a foreign address", with(ask, func(r *testRequest) { r.requested = "192.0.0.3" }), nak},
		{"request with a foreign address in use", with(ask, func(r *testRequest) { r.ciaddr = "10.0.0.9" }), nak},
		{"request to another server", with(ask, func(r *testRequest) { r.requested, r.server = "192.0.0.2", "10.0.0.1" }), 0},
		{"renewal", with(ask, func(r *testRequest) {
			r.ciaddr, r.source, r.dest, r.to = "192.0.0.2", "192.0.0.2", "192.0.0.1", testGateway
		}), ack},
		{"inform", with(inform, func(r *testRequest) { r.ciaddr, r.source = "192.0.0.2", "192.0.0.2" }), ack},
		{"inform with a foreign address", with(inform, func(r *testRequest) { r.ciaddr, r.source = "192.0.0.3", "192.0.0.3" }), 0},
		{"decline", newRequest(decline), 0},
		{"release", newRequest(release), 0},
		{"no known kind", newRequest(99), 0},

		{"a foreign MAC in the frame", with(discover, func(r *testRequest) { r.from[5]++ }), 0},
		{"a foreign MAC in the message", with(discover, func(r *testRequest) { r.client[5]++ }), 0},
		{"for another machine", with(discover, func(r *testRequest) { r.to = mac{2, 0, 0, 0, 0, 9} }), 0},
		{"for another server", with(ask, func(r *testRequest) { r.ciaddr, r.source, r.dest = "192.0.0.2", "192.0.0.2", "10.0.0.1" }), 0},
		{"another port", with(discover, func(r *testRequest) { r.port = 68 }), 0},
		{"an answer and no request", with(discover, func(r *testRequest) { r.change = func(u []byte) { u[8] = 2 } }), 0},
		{"another kind of network", with(discover, func(r *testRequest) { r.change = func(u []byte) { u[9] = 6 } }), 0},
		{"another length of the MAC", with(discover, func(r *testRequest) { r.change = func(u []byte) { u[10] = 16 } }), 0},
		{"by a relay", with(discover, func(r *testRequest) { r.change = func(u []byte) { u[8+24] = 10 } }), 0},
		{"no DHCP", with(discover, func(r *testRequest) { r.change = func(u []byte) { u[8+236] = 0 } }), 0},
		{"no kind", with(discover, func(r *testRequest) { r.change = func(u []byte) { u[8+240] = 60 } }), 0},
		{"a kind of two bytes", with(discover, func(r *testRequest) { r.change = func(u []byte) { copy(u[8+240:], "\x35\x02\x01\x01\xff") } }), 0},
		{"an address of five bytes", with(ask, func(r *testRequest) {
			r.requested, r.change = "192.0.0.2", func(u []byte) { copy(u[8+243:], "\x32\x05\xc0\x00\x00\x02\x01\xff") }
		}), 0},
		{"an option that is longer than the packet", with(discover, func(r *testRequest) { r.change = func(u []byte) { u[8+244] = 255 } }), 0},
		{"a packet that says it is longer", with(discover, func(r *testRequest) { r.change = func(u []byte) { u[4] = 0xff } }), 0},
		{"a packet that says it is shorter", with(discover, func(r *testRequest) { r.change = func(u []byte) { u[4], u[5] = 0, 8 } }), 0},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			f, ok := reply(tc.req.frame(), testLease())
			must.Eq(t, tc.want != 0, ok)
			if tc.want == 0 {
				must.Nil(t, f)
				return
			}
			a := readAnswer(t, f)
			must.Eq(t, []byte{tc.want}, a.options[53])
			must.Eq(t, server.AsSlice(), a.options[54])
			must.Eq(t, testGuest, a.to)
			must.Eq(t, testGateway, a.from)
			must.EqOp(t, server, a.source)
			must.Eq(t, "\xde\xad\xbe\xef", string(a.message[4:8]))
			must.Eq(t, tc.req.broadcast, a.message[10] == 0x80)
			must.Eq(t, testGuest[:], a.message[28:34])

			yours, dest := addr, all
			switch {
			case tc.want == nak:
				yours = none
			case tc.req.kind == inform:
				yours, dest = none, addr
			case tc.req.ciaddr != "":
				dest = addr
			}
			must.EqOp(t, yours, a.yours)
			must.EqOp(t, dest, a.dest)
			if tc.want == nak {
				must.MapLen(t, 2, a.options)
				return
			}
			life, hasLife := a.options[51]
			must.Eq(t, tc.req.kind != inform, hasLife)
			if hasLife {
				must.Eq(t, []byte{255, 255, 255, 255}, life, must.Sprint("the lease has no end"))
			}
			must.Eq(t, []byte{255, 255, 255, 248}, a.options[1])
			must.Eq(t, server.AsSlice(), a.options[3])
			must.Eq(t, []byte{10, 0, 0, 53, 10, 0, 0, 54}, a.options[6])
			must.Eq(t, []byte{5, 0xaa}, a.options[26])
			must.Eq(t, "web-0", string(a.options[12]))
			must.Eq(t, "\x07example\x03com\x00\x04corp\x07example\x03com\x00", string(a.options[119]))
		})
	}
}

// TestReply_Cut cuts a request at each place, also with lengths that say so.
func TestReply_Cut(t *testing.T) {
	whole := newRequest(discover).frame()
	_, ok := reply(whole, testLease())
	must.True(t, ok)
	for n := range whole {
		_, ok := reply(whole[:n], testLease())
		must.False(t, ok, must.Sprintf("the first %d bytes", n))

		if n < 14+20+8 {
			continue
		}
		cut := slices.Clone(whole[:n])
		binary.BigEndian.PutUint16(cut[16:], uint16(n-14))
		binary.BigEndian.PutUint16(cut[14+20+4:], uint16(n-14-20))
		_, ok = reply(cut, testLease())
		// What comes after the kind of the message is not needed.
		must.Eq(t, n >= 14+20+8+243 && !slices.Contains([]int{1, 2, 3, 4, 5}, n-(14+20+8+243)), ok, must.Sprintf("a packet of %d bytes", n))
	}
}

// TestReply_Header: a part of a packet is not one, and neither is another protocol.
func TestReply_Header(t *testing.T) {
	for name, change := range map[string]func(f []byte){
		"a first fragment":           func(f []byte) { f[20] = 0x20 },
		"a later fragment":           func(f []byte) { f[21] = 1 },
		"IPv6":                       func(f []byte) { f[14] = 0x65 },
		"another ethernet type":      func(f []byte) { f[12], f[13] = 0x86, 0xdd },
		"TCP":                        func(f []byte) { f[23] = 6 },
		"a header of four bytes":     func(f []byte) { f[14] = 0x41 },
		"a header beyond the packet": func(f []byte) { f[14], f[16], f[17] = 0x4f, 0, 60 },
		"a length of zero":           func(f []byte) { f[16], f[17] = 0, 0 },
	} {
		f := newRequest(discover).frame()
		_, ok := reply(f, testLease())
		must.True(t, ok)
		change(f)
		_, ok = reply(f, testLease())
		must.False(t, ok, must.Sprint(name))
	}

	// Options in the header of IP move all that follows.
	f := newRequest(discover).frame()
	f = slices.Insert(f, 14+20, 1, 1, 1, 0)
	f[14] = 0x46
	binary.BigEndian.PutUint16(f[16:], uint16(len(f)-14))
	_, ok := reply(f, testLease())
	must.True(t, ok)
}

// TestReply_Memory: a guest does not decide how much memory its request takes.
func TestReply_Memory(t *testing.T) {
	l := testLease()
	small, large := newRequest(discover).frame(), newRequest(discover)
	large.pad = 60000
	allocs := func(f []byte) float64 {
		return testing.AllocsPerRun(100, func() {
			if out, ok := reply(f, l); !ok || cap(out) > 1024 {
				t.Error("no answer, or one that is too large")
			}
		})
	}
	must.EqOp(t, allocs(small), allocs(large.frame()))
	must.LessEq(t, 1, allocs(small))
}

func TestNewLease(t *testing.T) {
	options := func(t *testing.T, mtu int, c *virt.CardConfig) (map[byte][]byte, []string) {
		t.Helper()
		l, left := newLease(testGuest, testGateway, testNetwork.gateway, testNetwork, mtu, c)
		f, ok := reply(newRequest(discover).frame(), l)
		must.True(t, ok)
		return readAnswer(t, f).options, left
	}

	// What is not known is not there.
	got, left := options(t, 1500, &virt.CardConfig{})
	must.SliceEmpty(t, left)
	for _, code := range []byte{6, 12, 119} {
		must.MapNotContainsKey(t, got, code)
	}

	// What a guest cannot use, or what does not fit, is left out and named. The rest
	// is there.
	long := strings.Repeat("a", 60) + "." + strings.Repeat("b", 60) + "." + strings.Repeat("c", 60)
	got, left = options(t, 1500, &virt.CardConfig{
		DNS: []netip.Addr{netip.MustParseAddr("127.0.0.53"), netip.MustParseAddr("fd00::53"), {},
			netip.MustParseAddr("::ffff:10.0.0.53"), netip.IPv4Unspecified()},
		Search:   []string{"a..b", "", ".", strings.Repeat("x", 64) + ".com", "a b.com", "é.com", long, long + ".too", "good.example"},
		Hostname: "web-0",
	})
	must.Eq(t, []byte{10, 0, 0, 53}, got[6])
	must.Eq(t, "web-0", string(got[12]))
	must.StrContains(t, string(got[119]), "\x04good\x07example\x00")
	must.StrContains(t, string(got[119]), strings.Repeat("c", 60))
	must.StrNotContains(t, string(got[119]), "too")
	must.Len(t, 11, left)
	must.SliceContains(t, left, "name server 127.0.0.53")
	must.SliceContains(t, left, "search domain a b.com")

	got, left = options(t, 1500, &virt.CardConfig{DNS: slices.Repeat([]netip.Addr{netip.MustParseAddr("10.0.0.53")}, 100), Hostname: strings.Repeat("h", 300)})
	must.Positive(t, len(got[6]))
	must.MapNotContainsKey(t, got, 12)
	must.SliceContains(t, left, "host name")

	// Each one alone would fit.
	got, left = options(t, 1500, &virt.CardConfig{DNS: slices.Repeat([]netip.Addr{netip.MustParseAddr("10.0.0.53")}, 60), Hostname: strings.Repeat("h", 200)})
	must.Len(t, 240, got[6])
	must.MapNotContainsKey(t, got, 12)
	must.Eq(t, []string{"host name"}, left)
}

// FuzzReply: whatever a guest sends, there is no panic, and an answer is always whole,
// for the guest, and with nothing but its own address.
func FuzzReply(f *testing.F) {
	for _, kind := range []byte{discover, ask, inform, release} {
		r := newRequest(kind)
		f.Add(r.frame())
		r.requested, r.server, r.pad, r.frameEnd = "192.0.0.2", "192.0.0.1", 3, 9
		f.Add(r.frame())
		r.requested, r.ciaddr = "10.0.0.1", "192.0.0.2"
		f.Add(r.frame())
	}
	f.Add([]byte{})
	l := testLease()
	f.Fuzz(func(t *testing.T, req []byte) {
		before := slices.Clone(req)
		out, ok := reply(req, l)
		must.Eq(t, before, req)
		if !ok {
			must.Nil(t, out)
			return
		}
		must.LessEq(t, 1024, cap(out))
		a := readAnswer(t, out)
		must.Eq(t, testGuest, a.to)
		must.True(t, a.yours == l.addr.Addr() || a.yours.IsUnspecified())
		must.True(t, a.dest == l.addr.Addr() || a.dest == netip.MustParseAddr("255.255.255.255"))
	})
}
