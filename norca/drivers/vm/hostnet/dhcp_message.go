// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package hostnet

import (
	"encoding/binary"
	"net/netip"
	"strings"

	"github.com/bacanoo-io/norca/norca/drivers/vm/virt"
)

// The numbers of DHCP, from RFC 2131 and RFC 2132.
const (
	serverPort = 67
	clientPort = 68

	bootRequest = 1
	bootReply   = 2

	kindDiscover = 1
	kindOffer    = 2
	kindRequest  = 3
	kindAck      = 5
	kindNak      = 6
	kindInform   = 8

	optPad       = 0
	optMask      = 1
	optRouter    = 3
	optDNS       = 6
	optHostname  = 12
	optMTU       = 26
	optRequested = 50
	optLife      = 51
	optKind      = 53
	optServer    = 54
	optSearch    = 119
	optRoutes    = 121 // RFC 3442
	optEnd       = 255

	etherLen   = 14
	ipLen      = 20
	udpLen     = 8
	fixedLen   = 240 // of a message, up to its options
	leastLen   = 300 // of a message, from BOOTP
	maxMessage = 576 - ipLen - udpLen

	// What each answer has besides the options of the lease: the kind of the
	// message, the address of the server, and the end.
	answerOptions = 3 + 6 + 1

	etherIPv4 = 0x0800
	protoUDP  = 17
)

var (
	magic     = [4]byte{99, 130, 83, 99}
	broadcast = mac{0xff, 0xff, 0xff, 0xff, 0xff, 0xff}
	allHosts  = netip.AddrFrom4([4]byte{255, 255, 255, 255})
)

type mac [6]byte

// lease is what one guest is told, always the same.
type lease struct {
	guest     mac
	serverMAC mac
	server    netip.Addr // who answers
	addr      netip.Prefix
	life      []byte
	options   []byte
}

// newLease returns the lease of a guest, and what is not in it, because no guest can
// use it or because it does not fit into the 576 bytes that every client takes.
func newLease(guest, serverMAC mac, server netip.Addr, g *guestNetwork, mtu int, c *virt.CardConfig) (*lease, []string) {
	l := &lease{guest: guest, serverMAC: serverMAC, server: server, addr: g.addr,
		// A lease without an end: the guest goes on while nobody is here to answer.
		life: []byte{optLife, 4, 0xff, 0xff, 0xff, 0xff}}
	var left []string
	room := func() int { return maxMessage - fixedLen - answerOptions - len(l.life) - len(l.options) }
	add := func(code byte, value []byte) bool {
		if len(value) == 0 || len(value) > 0xff || 2+len(value) > room() {
			return false
		}
		l.options = append(append(l.options, code, byte(len(value))), value...)
		return true
	}

	mask := ^uint32(0) << (32 - g.addr.Bits())
	add(optMask, binary.BigEndian.AppendUint32(nil, mask))
	add(optRouter, g.gateway.AsSlice())
	add(optMTU, binary.BigEndian.AppendUint16(nil, uint16(min(mtu, 0xffff))))
	for _, a := range g.own {
		if a.Is4() && a != g.addr.Addr() { // Connect returns those of IPv6
			left = append(left, "address "+a.String())
		}
	}
	for _, p := range g.more {
		left = append(left, "route to "+p.String())
	}
	var routes []byte
	for _, r := range g.classless() {
		route := classlessRoute(r)
		if 2+len(routes)+len(route) > min(room(), 0xff) {
			left = append(left, "route to "+r.dest.String())
			continue
		}
		routes = append(routes, route...)
	}
	add(optRoutes, routes)

	var servers []byte
	for _, s := range c.DNS {
		s = s.Unmap()
		// To the guest, a loopback address is the guest itself.
		if !s.Is4() || s.IsLoopback() || s.IsUnspecified() || 2+len(servers)+4 > min(room(), 0xff) {
			left = append(left, "name server "+s.String())
			continue
		}
		servers = append(servers, s.AsSlice()...)
	}
	add(optDNS, servers)
	if c.Hostname != "" && !add(optHostname, []byte(c.Hostname)) {
		left = append(left, "host name")
	}
	var domains []byte
	for _, d := range c.Search {
		name, ok := domainName(d)
		if !ok || 2+len(domains)+len(name) > min(room(), 0xff) {
			left = append(left, "search domain "+d)
			continue
		}
		domains = append(domains, name...)
	}
	add(optSearch, domains)
	return l, left
}

// classlessRoute returns a route as RFC 3442 writes it: of the target only the bytes that
// its length covers, and the gateway 0.0.0.0 if there is none.
func classlessRoute(r guestRoute) []byte {
	out := append([]byte{byte(r.dest.Bits())}, r.dest.Addr().AsSlice()[:(r.dest.Bits()+7)/8]...)
	via := r.via
	if !via.IsValid() {
		via = netip.IPv4Unspecified()
	}
	return append(out, via.AsSlice()...)
}

// domainName returns a name as the DNS writes it, with the length before each part.
func domainName(name string) ([]byte, bool) {
	name = strings.TrimSuffix(name, ".")
	if name == "" || len(name) > 253 {
		return nil, false
	}
	var out []byte
	for part := range strings.SplitSeq(name, ".") {
		if part == "" || len(part) > 63 || strings.ContainsFunc(part, notInName) {
			return nil, false
		}
		out = append(append(out, byte(len(part))), part...)
	}
	return append(out, 0), true
}

func notInName(r rune) bool {
	return (r < 'a' || r > 'z') && (r < 'A' || r > 'Z') && (r < '0' || r > '9') && r != '-' && r != '_'
}

// request is what counts of a request. It holds nothing of the frame itself.
type request struct {
	to        mac
	from      mac
	client    mac
	dest      netip.Addr
	kind      byte
	id        [4]byte
	flags     [2]byte
	inUse     netip.Addr // the address that the guest says it has
	requested netip.Addr
	server    netip.Addr
}

// parseRequest reads a frame. The guest can send anything, so each length is compared
// with what is there. Checksums are not looked at: a guest leaves them to its card,
// and there is none here.
func parseRequest(f []byte) (r request, ok bool) {
	if len(f) < etherLen+ipLen || binary.BigEndian.Uint16(f[12:]) != etherIPv4 {
		return r, false
	}
	r.to, r.from = mac(f[0:6]), mac(f[6:12])

	ip := f[etherLen:]
	header, total := int(ip[0]&0xf)*4, int(binary.BigEndian.Uint16(ip[2:]))
	// A short frame is filled up, so what follows the packet is no part of it.
	if ip[0]>>4 != 4 || header < ipLen || total < header+udpLen || total > len(ip) {
		return r, false
	}
	const moreOrOffset = 0x3fff // more fragments, or not the first one
	if ip[9] != protoUDP || binary.BigEndian.Uint16(ip[6:])&moreOrOffset != 0 {
		return r, false
	}
	r.dest = netip.AddrFrom4([4]byte(ip[16:20]))

	udp := ip[header:total]
	length := int(binary.BigEndian.Uint16(udp[4:]))
	if binary.BigEndian.Uint16(udp[2:]) != serverPort || length < udpLen+fixedLen || length > len(udp) {
		return r, false
	}
	m := udp[udpLen:length]
	relay := [4]byte(m[24:28])
	if m[0] != bootRequest || m[1] != 1 || m[2] != 6 || relay != [4]byte{} || [4]byte(m[236:240]) != magic {
		return r, false
	}
	r.id, r.flags = [4]byte(m[4:8]), [2]byte(m[10:12])
	r.inUse = netip.AddrFrom4([4]byte(m[12:16]))
	r.client = mac(m[28:34])
	return r, r.parseOptions(m[fixedLen:])
}

func (r *request) parseOptions(o []byte) bool {
	for len(o) > 0 && o[0] != optEnd {
		if o[0] == optPad {
			o = o[1:]
			continue
		}
		if len(o) < 2 || len(o) < 2+int(o[1]) {
			return false
		}
		code, value := o[0], o[2:2+int(o[1])]
		o = o[2+len(value):]
		switch code {
		case optKind:
			if len(value) != 1 {
				return false
			}
			r.kind = value[0]
		case optRequested, optServer:
			if len(value) != 4 {
				return false
			}
			addr := netip.AddrFrom4([4]byte(value))
			if code == optServer {
				r.server = addr
			} else {
				r.requested = addr
			}
		}
	}
	return true
}

// reply returns the answer to a frame of the guest, a frame too. It says no to all
// that is no request of this guest to this server.
func reply(req []byte, l *lease) ([]byte, bool) {
	r, ok := parseRequest(req)
	if !ok || r.from != l.guest || r.client != l.guest {
		return nil, false
	}
	// A guest can have a gateway of its own on the way to the server, and so send to the
	// MAC of that one.
	if r.dest != l.server && (r.dest != allHosts || r.to != broadcast && r.to != l.serverMAC) {
		return nil, false
	}
	own := l.addr.Addr()
	foreign := func(a netip.Addr) bool { return a.IsValid() && !a.IsUnspecified() && a != own }

	a := answer{to: allHosts, yours: own, life: l.life, options: l.options}
	if r.inUse == own {
		a.to = own // the guest uses it already, and may listen only there
	}
	switch r.kind {
	case kindDiscover:
		a.kind = kindOffer
	case kindRequest:
		if r.server.IsValid() && r.server != l.server {
			return nil, false // it took the offer of another one
		}
		a.kind = kindAck
		if foreign(r.requested) || foreign(r.inUse) {
			// The guest forgets its old address and asks again.
			a = answer{kind: kindNak, to: allHosts, yours: netip.IPv4Unspecified()}
		}
	case kindInform:
		if r.inUse != own {
			return nil, false
		}
		a.kind, a.yours, a.life = kindAck, netip.IPv4Unspecified(), nil
	default:
		return nil, false
	}
	return a.frame(&r, l), true
}

type answer struct {
	kind    byte
	to      netip.Addr
	yours   netip.Addr
	life    []byte
	options []byte
}

func (a *answer) frame(r *request, l *lease) []byte {
	const start = etherLen + ipLen + udpLen
	f := make([]byte, start+fixedLen, start+maxMessage)

	m := f[start:]
	m[0], m[1], m[2] = bootReply, 1, 6
	copy(m[4:], r.id[:])
	copy(m[10:], r.flags[:])
	if a.kind == kindAck {
		copy(m[12:], r.inUse.AsSlice())
	}
	copy(m[16:], a.yours.AsSlice())
	copy(m[28:], l.guest[:])
	copy(m[236:], magic[:])
	f = append(f, optKind, 1, a.kind, optServer, 4)
	f = append(f, l.server.AsSlice()...)
	f = append(append(f, a.life...), a.options...)
	f = append(f, optEnd)
	if short := start + leastLen - len(f); short > 0 {
		f = f[:len(f)+short] // new memory is zero
	}

	copy(f, l.guest[:])
	copy(f[6:], l.serverMAC[:])
	binary.BigEndian.PutUint16(f[12:], etherIPv4)

	ip := f[etherLen:]
	ip[0], ip[8], ip[9] = 0x45, 64, protoUDP
	binary.BigEndian.PutUint16(ip[2:], uint16(len(ip)))
	copy(ip[12:], l.server.AsSlice())
	copy(ip[16:], a.to.AsSlice())
	binary.BigEndian.PutUint16(ip[10:], checksum(0, ip[:ipLen]))

	udp := ip[ipLen:]
	binary.BigEndian.PutUint16(udp, serverPort)
	binary.BigEndian.PutUint16(udp[2:], clientPort)
	binary.BigEndian.PutUint16(udp[4:], uint16(len(udp)))
	sum := checksum(uint32(protoUDP)+uint32(len(udp))+sum16(ip[12:20]), udp)
	if sum == 0 {
		sum = 0xffff // zero would say that there is none
	}
	binary.BigEndian.PutUint16(udp[6:], sum)
	return f
}

// sum16 adds up the 16 bit words of b, which has an even length or is the end.
func sum16(b []byte) (s uint32) {
	for ; len(b) > 1; b = b[2:] {
		s += uint32(binary.BigEndian.Uint16(b))
	}
	if len(b) == 1 {
		s += uint32(b[0]) << 8
	}
	return s
}

// checksum returns the checksum of the internet protocols (RFC 1071).
func checksum(start uint32, b []byte) uint16 {
	s := start + sum16(b)
	for s > 0xffff {
		s = s&0xffff + s>>16
	}
	return ^uint16(s)
}
