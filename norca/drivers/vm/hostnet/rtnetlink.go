// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package hostnet

import (
	"encoding/binary"
	"errors"
	"net/netip"
	"slices"
)

// An address, a route and a neighbor are kept as the kernel lists them, and are given
// back to it like that. So nothing is lost that has no field here, for example the
// metrics of a route. Only what changes by itself is left out. "ip route save" and
// "ip route restore" work in the same way.
//
// Each of them has a fixed part and then attributes. The numbers are those of
// linux/if_addr.h, linux/rtnetlink.h and linux/neighbour.h. They are here because this
// file builds everywhere.
const (
	familyIPv4 = 2
	familyIPv6 = 10

	addressHead  = 8
	routeHead    = 12
	neighborHead = 12
	hopHead      = 8

	addressPeer      = 1 // the own one, if there is no addressLocal
	addressLocal     = 2
	addressLifetimes = 6
	addressFlags     = 8

	flagTemporary = 0x01 // IPv6. With IPv4 it says that the address is a secondary one
	flagNoDAD     = 0x02
	flagTentative = 0x40 // the kernel still asks if it is free
	// The kernel sets these by itself.
	flagsOfKernel = 0x80 | flagTentative | 0x20 | 0x08 | flagTemporary // permanent, deprecated, dadfailed

	routeDest      = 1
	routeLink      = 4
	routeGateway   = 5
	routeMetric    = 6
	routeSource    = 7
	routeHops      = 9
	routeCacheInfo = 12
	routeTable     = 15
	routeVia       = 18
	routeExpires   = 23
	routeNextHopID = 30

	// Of the flags of a route, only these can be given to the kernel.
	routeFlags = 0x2 | 0x4 // pervasive, onlink

	tableMain  = 254
	tableLocal = 255

	kindUnicast    = 1
	protocolKernel = 2

	neighborDest       = 1
	neighborMAC        = 2
	neighborProtocol   = 12
	neighborFlags      = 15
	neighborByHand     = 0x80 // NUD_PERMANENT
	neighborFlagProxy  = 0x08
	ticksPerSecond     = 100 // of the times in a route
	forever            = ^uint32(0)
	attributeKindOnly  = 0x3fff
	attributeHead      = 4
	attributeAlignment = 4
)

// refusingKinds are blackhole, unreachable and prohibit.
var refusingKinds = []byte{6, 7, 8}

var errMessage = errors.New("the kernel lists something that cannot be read")

// attribute is one attribute of a message.
type attribute struct {
	kind  uint16
	value []byte
}

type attributes []attribute

func readAttributes(b []byte) (attributes, error) {
	var out attributes
	for len(b) >= attributeHead {
		n := int(binary.NativeEndian.Uint16(b))
		if n < attributeHead || n > len(b) {
			return nil, errMessage
		}
		out = append(out, attribute{binary.NativeEndian.Uint16(b[2:]), b[attributeHead:n]})
		b = b[min(aligned(n), len(b)):]
	}
	return out, nil
}

func aligned(n int) int { return (n + attributeAlignment - 1) &^ (attributeAlignment - 1) }

// get returns the value of an attribute, nil if it is not there.
func (as attributes) get(kind uint16) []byte {
	for _, a := range as {
		if a.kind&attributeKindOnly == kind {
			return a.value
		}
	}
	return nil
}

func (as attributes) number(kind uint16) (uint32, bool) {
	if v := as.get(kind); len(v) >= 4 {
		return binary.NativeEndian.Uint32(v), true
	}
	return 0, false
}

func (as attributes) addr(kind uint16) netip.Addr {
	a, _ := netip.AddrFromSlice(as.get(kind))
	return a
}

// without returns the attributes that are of none of these kinds.
func (as attributes) without(kinds ...uint16) attributes {
	return slices.DeleteFunc(slices.Clone(as), func(a attribute) bool {
		return slices.Contains(kinds, a.kind&attributeKindOnly)
	})
}

// message puts a message together again.
func (as attributes) message(head []byte) []byte {
	out := slices.Clone(head)
	for _, a := range as {
		out = binary.NativeEndian.AppendUint16(out, uint16(attributeHead+len(a.value)))
		out = binary.NativeEndian.AppendUint16(out, a.kind)
		out = append(out, a.value...)
		out = append(out, make([]byte, aligned(len(out))-len(out))...)
	}
	return out
}

func number(kind uint16, values ...uint32) attribute {
	a := attribute{kind: kind}
	for _, v := range values {
		a.value = binary.NativeEndian.AppendUint32(a.value, v)
	}
	return a
}

func anyAddr(family byte) netip.Addr {
	if family == familyIPv6 {
		return netip.IPv6Unspecified()
	}
	return netip.IPv4Unspecified()
}

// address is an address of an interface.
type address struct {
	link   uint32
	prefix netip.Prefix // the own one, and the length of its network
	flags  uint32
	// For how many seconds it is good, and for how many it is used for new connections.
	valid, preferred uint32

	head  []byte
	attrs attributes
}

func readAddress(m []byte) (*address, error) {
	if len(m) < addressHead {
		return nil, errMessage
	}
	attrs, err := readAttributes(m[addressHead:])
	if err != nil {
		return nil, err
	}
	a := &address{head: m[:addressHead], attrs: attrs, link: binary.NativeEndian.Uint32(m[4:]),
		flags: uint32(m[2]), valid: forever, preferred: forever}
	local := attrs.addr(addressLocal)
	if !local.IsValid() {
		local = attrs.addr(addressPeer)
	}
	a.prefix = netip.PrefixFrom(local, int(m[1]))
	if !a.prefix.IsValid() {
		return nil, errMessage
	}
	if flags, ok := attrs.number(addressFlags); ok {
		a.flags = flags
	}
	if v := attrs.get(addressLifetimes); len(v) >= 8 {
		a.preferred, a.valid = binary.NativeEndian.Uint32(v), binary.NativeEndian.Uint32(v[4:])
	}
	return a, nil
}

func (a *address) family() byte { return a.head[0] }

// ends says if the address is good for a time only.
func (a *address) ends() bool { return a.valid != forever || a.preferred != forever }

// temporary says if the kernel made the address from another one, for privacy. It makes
// a new one by itself.
func (a *address) temporary() bool { return a.family() == familyIPv6 && a.flags&flagTemporary != 0 }

// after returns what is left of a time when some seconds have passed.
func after(life, passed uint32) uint32 {
	switch {
	case life == forever:
		return forever
	case passed >= life:
		return 0
	default:
		return life - passed
	}
}

// message returns the address for the kernel, as it is after some seconds, with more
// flags. It says no if the time of the address is over.
func (a *address) message(passed, moreFlags uint32) ([]byte, bool) {
	valid, preferred := after(a.valid, passed), after(a.preferred, passed)
	if valid == 0 {
		return nil, false
	}
	flags := a.flags&^flagsOfKernel | moreFlags
	head := slices.Clone(a.head)
	head[2] = byte(flags)
	// The two zeros are the times when it was made and changed.
	return append(a.attrs.without(addressFlags, addressLifetimes),
		number(addressFlags, flags), number(addressLifetimes, preferred, valid, 0, 0)).message(head), true
}

// route is a route, which can have more than one way.
type route struct {
	links    []uint32
	dest     netip.Prefix
	via      netip.Addr // of the first way, not valid if the target is reached directly
	source   netip.Addr
	table    uint32
	metric   uint32
	kind     byte
	protocol byte
	gateway  bool // any way has one
	expires  uint32

	head  []byte
	attrs attributes
}

func readRoute(m []byte) (*route, error) {
	if len(m) < routeHead {
		return nil, errMessage
	}
	attrs, err := readAttributes(m[routeHead:])
	if err != nil {
		return nil, err
	}
	r := &route{head: slices.Clone(m[:routeHead]), attrs: attrs, table: uint32(m[4]), protocol: m[5], kind: m[7],
		source: attrs.addr(routeSource), expires: forever}
	dest := anyAddr(m[0])
	if a := attrs.addr(routeDest); a.IsValid() {
		dest = a
	}
	if r.dest = netip.PrefixFrom(dest, int(m[1])); !r.dest.IsValid() {
		return nil, errMessage
	}
	if table, ok := attrs.number(routeTable); ok {
		r.table = table
	}
	r.metric, _ = attrs.number(routeMetric)
	r.addWay(attrs)

	if hops := attrs.get(routeHops); hops != nil {
		if hops, err = r.readHops(hops); err != nil {
			return nil, err
		}
		for i := range r.attrs {
			if r.attrs[i].kind&attributeKindOnly == routeHops {
				r.attrs[i].value = hops
			}
		}
	}
	// What is left of the time of a route comes in one way and is taken in another one.
	if v := attrs.get(routeCacheInfo); len(v) >= 12 {
		if left := int32(binary.NativeEndian.Uint32(v[8:])); left > 0 {
			r.expires = uint32(left+ticksPerSecond-1) / ticksPerSecond
		} else if left < 0 {
			r.expires = 0
		}
	}
	if seconds, ok := attrs.number(routeExpires); ok {
		r.expires = seconds
	}
	flags := binary.NativeEndian.Uint32(r.head[8:]) & routeFlags
	binary.NativeEndian.PutUint32(r.head[8:], flags)
	r.attrs = r.attrs.without(routeCacheInfo, routeExpires, routeNextHopID)
	return r, nil
}

// addWay reads where a route, or one of its ways, leads.
func (r *route) addWay(attrs attributes) {
	if link, ok := attrs.number(routeLink); ok {
		r.links = append(r.links, link)
	}
	via := attrs.addr(routeGateway)
	if v := attrs.get(routeVia); len(v) > 2 { // the gateway has another family
		via, _ = netip.AddrFromSlice(v[2:])
	}
	if via.IsValid() {
		r.gateway = true
		if !r.via.IsValid() {
			r.via = via
		}
	}
}

// readHops reads the ways of a route. It returns them without the flags that the kernel
// sets by itself.
func (r *route) readHops(b []byte) ([]byte, error) {
	out := slices.Clone(b)
	for rest := out; len(rest) >= hopHead; {
		n := int(binary.NativeEndian.Uint16(rest))
		if n < hopHead || n > len(rest) {
			return nil, errMessage
		}
		rest[2] &= routeFlags
		r.links = append(r.links, binary.NativeEndian.Uint32(rest[4:]))
		attrs, err := readAttributes(rest[hopHead:n])
		if err != nil {
			return nil, err
		}
		r.addWay(attrs)
		rest = rest[min(aligned(n), len(rest)):]
	}
	return out, nil
}

// message returns the route for the kernel, as it is after some seconds. It says no if
// its time is over.
func (r *route) message(passed uint32) ([]byte, bool) {
	left := after(r.expires, passed)
	switch left {
	case 0:
		return nil, false
	case forever:
		return r.attrs.message(r.head), true
	default:
		return append(slices.Clone(r.attrs), number(routeExpires, left)).message(r.head), true
	}
}

// same says if two routes are the same, whatever time they have left.
func (r *route) same(other *route) bool {
	return slices.Equal(r.attrs.message(r.head), other.attrs.message(other.head))
}

// neighbor is a neighbor that somebody set by hand, or an address for which the
// interface answers in the place of another one.
type neighbor struct {
	link  uint32
	addr  netip.Addr
	proxy bool
	hand  bool

	head  []byte
	attrs attributes
}

func readNeighbor(m []byte) (*neighbor, error) {
	if len(m) < neighborHead {
		return nil, errMessage
	}
	attrs, err := readAttributes(m[neighborHead:])
	if err != nil {
		return nil, err
	}
	return &neighbor{
		link: binary.NativeEndian.Uint32(m[4:]), addr: attrs.addr(neighborDest),
		proxy: m[10]&neighborFlagProxy != 0, hand: binary.NativeEndian.Uint16(m[8:])&neighborByHand != 0,
		head: m[:neighborHead], attrs: attrs,
	}, nil
}

func (n *neighbor) message() []byte {
	keep := slices.DeleteFunc(slices.Clone(n.attrs), func(a attribute) bool {
		return !slices.Contains([]uint16{neighborDest, neighborMAC, neighborProtocol, neighborFlags}, a.kind&attributeKindOnly)
	})
	return keep.message(n.head)
}
