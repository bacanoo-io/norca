// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package hostnet

import (
	"bytes"
	"context"
	"encoding/binary"
	"fmt"
	"io"
	"net"
	"net/netip"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/bacanoo-io/norca/norca/drivers/vm/virt"
	"github.com/bacanoo-io/norca/norca/drivers/vm/virt/virttest"
	"github.com/containernetworking/plugins/pkg/ns"
	"github.com/shoenig/test/must"
	"github.com/vishvananda/netlink"
	"golang.org/x/sys/unix"
)

var macA, macB = testGuest, mac{0x52, 0x54, 0, 1, 2, 4}

func mustConnect(t *testing.T, n *Network, c *virt.CardConfig) *virt.Connection {
	t.Helper()
	conn, err := n.Connect(t.Context(), c)
	must.NoError(t, err)
	return conn
}

func onlyID(c *virt.CardConfig) *virt.Connection {
	return &virt.Connection{Config: virt.CardConfig{ID: c.ID}}
}

func settingsBefore(t *testing.T, conn *virt.Connection) map[string]string {
	t.Helper()
	rec, err := copyOf(conn)
	must.NoError(t, err)
	return rec.Before
}

// A guest can be reached and reaches others as a container does.
func TestConnect_ReachAndReturn(t *testing.T) {
	h := newTestHost(t)
	a, other := h.alloc(t), h.alloc(t)
	listen(t, h.outside, "outside", 9000)
	listen(t, h.node, "node", 9000)
	listen(t, other, "other", webPort)

	conn := mustConnect(t, h.network(t), a.config("a", macA))
	must.Eq(t, virt.Card{Name: "main", Device: conn.Card.Device, MAC: "52:54:00:01:02:03", MTU: testMTU}, conn.Card)
	must.Eq(t, allocSettings, settingsBefore(t, conn))
	in(t, a, func(*netlink.Handle) error {
		for _, s := range slices.Concat(guestSettings, translatedSettings) {
			got, err := os.ReadFile(filepath.Join(h.proc, "sys/net", s.name))
			if os.IsNotExist(err) && strings.HasPrefix(s.name, "ipv6/") {
				continue // the kernel has none
			}
			if err != nil {
				return err
			}
			if strings.TrimSpace(string(got)) != s.value {
				return fmt.Errorf("%s is %s", s.name, got)
			}
		}
		return nil
	})
	vm := h.guest(t, conn)

	port := fmt.Sprintf("%s:%d", hostAddr, a.hostPort)
	own := fmt.Sprintf("%s:%d", a.addr, webPort)
	reaches(t, h.outside, port, "a sees "+outsideAddr)
	reaches(t, h.node, own, "a sees "+bridgeAddr)
	reaches(t, other, own, "a sees "+other.addr)
	reaches(t, vm, outsideAddr+":9000", "outside sees "+hostAddr)
	reaches(t, vm, bridgeAddr+":9000", "node sees "+a.addr)
	reaches(t, vm, fmt.Sprintf("%s:%d", other.addr, webPort), "other sees "+a.addr)

	// The own address of the allocation is the guest, also for the guest and for a
	// task of the allocation. That one can connect out as before.
	reaches(t, vm, own, "a sees 192.0.0.1")
	reaches(t, a, own, "a sees 192.0.0.1")
	reaches(t, a, outsideAddr+":9000", "outside sees "+hostAddr)

	// More than one packet, and packets of full size.
	for _, way := range []struct {
		from ns.NetNS
		addr string
	}{{h.outside, port}, {vm, outsideAddr + ":9000"}} {
		c, r, _, err := dial(way.from, way.addr, 0)
		must.NoError(t, err)
		must.NoError(t, c.SetDeadline(time.Now().Add(20*time.Second)))
		sent := bytes.Repeat([]byte("0123456789abcdef"), 1<<16)
		go func() { _, _ = c.Write(sent) }()
		got := make([]byte, len(sent))
		_, err = io.ReadFull(r, got)
		must.NoError(t, err)
		must.True(t, bytes.Equal(sent, got))
		c.Close()
	}
}

// askForLease does what a client does, and returns the answer to the request.
func askForLease(t *testing.T, vm *testVM) testAnswer {
	t.Helper()
	// The first option of an answer is its kind.
	const kindAt = etherLen + ipLen + udpLen + fixedLen + 2
	last := func(kind byte) []byte {
		vm.mu.Lock()
		defer vm.mu.Unlock()
		for _, f := range vm.got {
			if len(f) > kindAt && f[23] == unix.IPPROTO_UDP && f[34] == 0 && f[35] == serverPort && f[kindAt] == kind {
				return f
			}
		}
		return nil
	}
	exchange := func(r testRequest, want byte) testAnswer {
		r.from, r.client = vm.mac, vm.mac
		vm.forget()
		var f []byte
		eventually(t, "an answer to DHCP", func() error {
			vm.send(t, r.frame())
			time.Sleep(10 * time.Millisecond) // the next try, if it takes longer
			if f = last(want); f == nil {
				return fmt.Errorf("none")
			}
			return nil
		})
		a := readAnswer(t, f)
		must.Eq(t, []byte{want}, a.options[optKind])
		return a
	}
	first := exchange(newRequest(discover), offer)
	r := newRequest(ask)
	r.requested, r.server = first.yours.String(), first.source.String()
	return exchange(r, ack)
}

// The guest gets its address by DHCP, also if the namespace forwards nothing, and no
// rule has to let the request pass.
func TestConnect_DHCP(t *testing.T) {
	h := newTestHost(t)
	a, b := h.alloc(t), h.alloc(t)
	n := h.network(t)
	vmA := h.guest(t, mustConnect(t, n, a.config("a", macA)))
	vmB := h.guest(t, mustConnect(t, n, b.config("b", macB)))
	dropForwarded(t, a)

	for _, vm := range []*testVM{vmA, vmB} {
		answer := askForLease(t, vm)
		must.Eq(t, vm.mac, answer.to)
		must.Eq(t, "192.0.0.2", answer.yours.String())
		must.Eq(t, vm.name, string(answer.options[optHostname]))
		must.Eq(t, []byte{testMTU >> 8, testMTU & 0xff}, answer.options[optMTU])
		must.Eq(t, []byte{10, 0, 0, 53}, answer.options[optDNS])
	}
	// It is no wrong sender that asks, and the namespace itself gets nothing of it.
	got := counters(t, a)
	must.Zero(t, got[counterWrongSender])
	must.Zero(t, got[counterToNamespace])
}

// A guest cannot say that it is another one.
func TestConnect_WrongSender(t *testing.T) {
	h := newTestHost(t)
	a, other := h.alloc(t), h.alloc(t)
	vm := h.guest(t, mustConnect(t, h.network(t), a.config("a", macA)))
	outside := receive(t, h.outside, 9999)
	// Else the kernel would not take a wrong neighbor in the first second.
	h.set(t, a, map[string]string{"ipv4/neigh/" + guestInterface + "/locktime": "0"})

	// wrongNeighbor says if the namespace learned something else than where the guest is.
	wrongNeighbor := func() (wrong string) {
		in(t, a, func(l *netlink.Handle) error {
			link, err := l.LinkByName(guestInterface)
			if err != nil {
				return err
			}
			neighbors, err := l.NeighList(link.Attrs().Index, netlink.FAMILY_V4)
			for _, n := range neighbors {
				if len(n.HardwareAddr) == 6 && n.State&unix.NUD_NOARP == 0 && (n.IP.String() != "192.0.0.2" || mac(n.HardwareAddr) != macA) {
					wrong += fmt.Sprintf("%s is at %s ", n.IP, n.HardwareAddr)
				}
			}
			return err
		})
		return wrong
	}

	udp := func(from mac, source, text string) []byte {
		return frame(gatewayMAC, from, etherIPv4, packet(source, outsideAddr, 9999, text))
	}
	tagged := func(f []byte, tags ...byte) []byte { return slices.Insert(f, 12, tags...) }
	eventually(t, "the right sender", func() error {
		vm.send(t, udp(macA, "192.0.0.2", "first"))
		time.Sleep(10 * time.Millisecond)
		if !outside.has("first") {
			return fmt.Errorf("it did not arrive")
		}
		return nil
	})

	cases := []struct {
		name    string
		frame   func(text string) []byte
		counter string
	}{
		{"another MAC", func(text string) []byte { return udp(macB, "192.0.0.2", text) }, counterWrongSender},
		{"the MAC of the gateway", func(text string) []byte { return udp(gatewayMAC, "192.0.0.2", text) }, counterWrongSender},
		{"the address of the gateway", func(text string) []byte { return udp(macA, "192.0.0.1", text) }, counterWrongSender},
		{"a neighbor of the guest", func(text string) []byte { return udp(macA, "192.0.0.3", text) }, counterWrongSender},
		{"the address of the allocation", func(text string) []byte { return udp(macA, a.addr, text) }, counterWrongSender},
		{"the address of another allocation", func(text string) []byte { return udp(macA, other.addr, text) }, counterWrongSender},
		{"the address of the host", func(text string) []byte { return udp(macA, bridgeAddr, text) }, counterWrongSender},
		{"no address", func(text string) []byte { return udp(macA, "0.0.0.0", text) }, counterWrongSender},
		{"a VLAN tag", func(text string) []byte { return tagged(udp(macA, "192.0.0.2", text), 0x81, 0, 0, 5) }, counterNotIPv4},
		{"a priority tag", func(text string) []byte { return tagged(udp(macA, "192.0.0.2", text), 0x81, 0, 0, 0) }, counterNotIPv4},
		{"a priority tag and another address", func(text string) []byte { return tagged(udp(macA, other.addr, text), 0x81, 0, 0, 0) }, counterNotIPv4},
		{"two VLAN tags", func(text string) []byte {
			return tagged(udp(macA, "192.0.0.2", text), 0x88, 0xa8, 0, 0, 0x81, 0, 0, 0)
		}, counterNotIPv4},
		{"ARP of another MAC", func(string) []byte {
			return frame(broadcast, macA, unix.ETH_P_ARP, arp(arpAnswer, macB, "192.0.0.2", "192.0.0.1"))
		}, counterWrongSender},
		{"ARP for the gateway", func(string) []byte {
			return frame(broadcast, macA, unix.ETH_P_ARP, arp(arpAnswer, macA, "192.0.0.1", "192.0.0.1"))
		}, counterWrongSender},
		{"ARP for the host", func(string) []byte {
			return frame(gatewayMAC, macA, unix.ETH_P_ARP, arp(arpAsk, macA, bridgeAddr, "192.0.0.1"))
		}, counterWrongSender},
		{"IPv6", func(string) []byte { return frame(broadcast, macA, unix.ETH_P_IPV6, ping6("fe80::2")) }, counterNotIPv4},
		{"a bridge", func(string) []byte { return frame(mac{1, 0x80, 0xc2}, macA, 0x0026, make([]byte, 38)) }, counterNotIPv4},
	}
	for i, tc := range cases {
		before := counters(t, a)[tc.counter]
		vm.send(t, tc.frame(tc.name))
		// What is sent later arrives, so the other one does not come any more.
		mark := fmt.Sprintf("after %d", i)
		vm.send(t, udp(macA, "192.0.0.2", mark))
		eventually(t, mark, func() error {
			if !outside.has(mark) {
				return fmt.Errorf("it did not arrive")
			}
			return nil
		})
		// The test goes on, to see for each frame what it does.
		if outside.has(tc.name) {
			t.Errorf("%s: the packet arrived", tc.name)
		}
		if wrong := wrongNeighbor(); wrong != "" {
			t.Errorf("%s: the namespace learned that %s", tc.name, wrong)
		}
		if got := counters(t, a)[tc.counter]; got != before+1 {
			t.Errorf("%s: the counter %s went from %d to %d", tc.name, tc.counter, before, got)
		}
	}
	reaches(t, h.outside, fmt.Sprintf("%s:%d", hostAddr, a.hostPort), "a sees "+outsideAddr)
}

// The interfaces at the host are no way to it.
func TestConnect_NoWayToTheHost(t *testing.T) {
	h := newTestHost(t)
	a := h.alloc(t)
	conn := mustConnect(t, h.network(t), a.config("a", macA))
	vm := h.guest(t, conn)
	host, task := receive(t, h.node, 9999), receive(t, a, 9999)
	_, pair := deviceNames(conn.Config.ID, conn.Config.Name)

	macs := map[string]mac{}
	in(t, h.node, func(l *netlink.Handle) error {
		for _, name := range []string{conn.Card.Device, pair, "br0"} {
			link, err := l.LinkByName(name)
			if err != nil {
				return err
			}
			macs[name] = mac(link.Attrs().HardwareAddr)
			if name == "br0" {
				continue
			}
			addrs, err := l.AddrList(link, netlink.FAMILY_ALL)
			if err != nil {
				return err
			}
			if len(addrs) > 0 {
				return fmt.Errorf("%s has the address %s", name, addrs[0])
			}
		}
		return nil
	})

	// The normal way works, as for a container.
	normal := func(text string) []byte {
		return frame(gatewayMAC, macA, etherIPv4, packet("192.0.0.2", bridgeAddr, 9999, text))
	}
	arrives := func(text string) {
		t.Helper()
		eventually(t, text, func() error {
			vm.send(t, normal(text))
			time.Sleep(10 * time.Millisecond)
			if !host.has(text) {
				return fmt.Errorf("it did not arrive")
			}
			return nil
		})
	}
	arrives("first")

	for name, f := range map[string][]byte{
		"to the tap":                  frame(macs[conn.Card.Device], macA, etherIPv4, packet("192.0.0.2", bridgeAddr, 9999, "to the tap")),
		"to the pair":                 frame(macs[pair], macA, etherIPv4, packet("192.0.0.2", bridgeAddr, 9999, "to the pair")),
		"to the bridge":               frame(macs["br0"], macA, etherIPv4, packet("192.0.0.2", bridgeAddr, 9999, "to the bridge")),
		"to all":                      frame(broadcast, macA, etherIPv4, packet("192.0.0.2", "255.255.255.255", 9999, "to all")),
		"to all, the host":            frame(broadcast, macA, etherIPv4, packet("192.0.0.2", hostAddr, 9999, "to all, the host")),
		"to loopback":                 frame(gatewayMAC, macA, etherIPv4, packet("192.0.0.2", "127.0.0.1", 9999, "to loopback")),
		"to a task of the allocation": frame(gatewayMAC, macA, etherIPv4, packet("192.0.0.2", "192.0.0.1", 9999, "to a task of the allocation")),
	} {
		vm.send(t, f)
		arrives("after " + name)
		must.False(t, host.has(name), must.Sprintf("the host got %q", name))
		must.False(t, task.has(name), must.Sprintf("a task got %q", name))
	}
	must.Positive(t, counters(t, a)[counterToNamespace])

	// The gateway answers to a ping, so a guest can look if its network works.
	eventually(t, "a ping to the gateway", func() error {
		ping := []byte{8, 0, 0, 0, 0, 1, 0, 1}
		binary.BigEndian.PutUint16(ping[2:], ^onesSum(ping))
		vm.send(t, frame(gatewayMAC, macA, etherIPv4, ipPacket("192.0.0.2", "192.0.0.1", unix.IPPROTO_ICMP, ping)))
		time.Sleep(10 * time.Millisecond)
		if !vm.sees(func(f []byte) bool { return f[12] == 8 && f[13] == 0 && f[23] == unix.IPPROTO_ICMP && f[34] == 0 }) {
			return fmt.Errorf("no answer")
		}
		return nil
	})

	// And only the gateway answers.
	vm.forget()
	for _, addr := range []string{bridgeAddr, hostAddr, outsideAddr, "127.0.0.1", "169.254.169.254", "192.0.0.3"} {
		vm.send(t, frame(broadcast, macA, unix.ETH_P_ARP, arp(arpAsk, macA, "192.0.0.2", addr)))
	}
	for _, body := range [][]byte{ping6("fe80::2"), neighborAsk(macA, "fe80::2", "fe80::1"), neighborAsk(macA, "fe80::2", "ff02::1")} {
		vm.send(t, frame(mac{0x33, 0x33, 0, 0, 0, 1}, macA, unix.ETH_P_IPV6, body))
	}
	eventually(t, "the answer of the gateway", func() error {
		vm.send(t, frame(broadcast, macA, unix.ETH_P_ARP, arp(arpAsk, macA, "192.0.0.2", "192.0.0.1")))
		time.Sleep(10 * time.Millisecond)
		if !vm.sees(isARPAnswerFrom("192.0.0.1")) {
			return fmt.Errorf("none")
		}
		return nil
	})
	for _, addr := range []string{bridgeAddr, hostAddr, outsideAddr, "127.0.0.1", "169.254.169.254", "192.0.0.3"} {
		must.False(t, vm.sees(isARPAnswerFrom(addr)), must.Sprintf("there is an answer for %s", addr))
	}
	must.False(t, vm.sees(func(f []byte) bool { return f[12] == 0x86 && f[13] == 0xdd }), must.Sprint("there is an answer with IPv6"))
}

// Two guests with the same address run side by side, also with the same ports.
func TestConnect_TwoVMsSameAddress(t *testing.T) {
	h := newTestHost(t)
	a, b := h.alloc(t), h.alloc(t)
	n := h.network(t)
	vmA := h.guest(t, mustConnect(t, n, a.config("a", macA)))
	vmB := h.guest(t, mustConnect(t, n, b.config("b", macB)))
	listen(t, h.outside, "outside", 9000)

	portA, portB := fmt.Sprintf("%s:%d", hostAddr, a.hostPort), fmt.Sprintf("%s:%d", hostAddr, b.hostPort)
	reaches(t, h.outside, portA, "a sees "+outsideAddr)
	reaches(t, h.outside, portB, "b sees "+outsideAddr)
	reaches(t, vmA, fmt.Sprintf("%s:%d", b.addr, webPort), "b sees "+a.addr)
	reaches(t, vmB, fmt.Sprintf("%s:%d", a.addr, webPort), "a sees "+b.addr)
	reaches(t, vmA, portB, "b sees "+bridgeAddr)
	reaches(t, vmA, outsideAddr+":9000", "outside sees "+hostAddr)
	reaches(t, vmB, outsideAddr+":9000", "outside sees "+hostAddr)

	// Both from the same port, at the same time, and each gets its own answers.
	conns := map[string]net.Conn{}
	readers := map[string]io.Reader{}
	for _, vm := range []*testVM{vmA, vmB} {
		c, r, _, err := dial(vm, outsideAddr+":9000", 40000)
		must.NoError(t, err)
		defer c.Close()
		must.NoError(t, c.SetDeadline(time.Now().Add(20*time.Second)))
		conns[vm.name], readers[vm.name] = c, r
	}
	for name, c := range conns {
		_, err := c.Write([]byte("I am " + name))
		must.NoError(t, err)
	}
	for name, r := range readers {
		got := make([]byte, 6)
		_, err := io.ReadFull(r, got)
		must.NoError(t, err)
		must.Eq(t, "I am "+name, string(got))
	}

	// One goes, and the other one stays.
	must.NoError(t, n.Disconnect(t.Context(), onlyID(a.config("a", macA))))
	reaches(t, h.outside, portB, "b sees "+outsideAddr)
	blocked(t, h.outside, portA)
}

// A host that forwards nothing, as Docker sets it, is no reason that a guest is cut off
// from the host itself.
func TestConnect_ForwardDropOnTheHost(t *testing.T) {
	h := newTestHost(t)
	a := h.alloc(t)
	vm := h.guest(t, mustConnect(t, h.network(t), a.config("a", macA)))
	listen(t, h.node, "node", 9000)
	own := fmt.Sprintf("%s:%d", a.addr, webPort)
	// Without connections, because the end of one could be dropped later.
	outside := receive(t, h.outside, 9999)
	send := func(text string) {
		vm.send(t, frame(gatewayMAC, macA, etherIPv4, packet("192.0.0.2", outsideAddr, 9999, text)))
	}
	eventually(t, "to the outside", func() error {
		send("first")
		time.Sleep(10 * time.Millisecond)
		if !outside.has("first") {
			return fmt.Errorf("it did not arrive")
		}
		return nil
	})

	dropped := dropForwarded(t, h.node)
	reaches(t, h.node, own, "a sees "+bridgeAddr)
	reaches(t, vm, bridgeAddr+":9000", "node sees "+a.addr)
	reaches(t, vm, own, "a sees 192.0.0.1")
	askForLease(t, vm)
	must.Zero(t, dropped(), must.Sprint("the host took frames of the guest for its own traffic"))

	send("second") // as a container
	eventually(t, "the host drops it", func() error {
		if dropped() == 0 {
			return fmt.Errorf("nothing was dropped")
		}
		return nil
	})
	must.False(t, outside.has("second"))
}

// The rules of the namespace hold for all that the guest sends, also for a connection
// to a port that the host publishes.
func TestConnect_RulesOfTheNamespaceHold(t *testing.T) {
	h := newTestHost(t)
	a, b := h.alloc(t), h.alloc(t)
	n := h.network(t)
	vmA := h.guest(t, mustConnect(t, n, a.config("a", macA)))
	h.guest(t, mustConnect(t, n, b.config("b", macB)))
	listen(t, h.outside, "outside", 9000)

	ways := []string{outsideAddr + ":9000", fmt.Sprintf("%s:%d", hostAddr, b.hostPort), fmt.Sprintf("%s:%d", b.addr, webPort)}
	for i, want := range []string{"outside sees " + hostAddr, "b sees " + bridgeAddr, "b sees " + a.addr} {
		reaches(t, vmA, ways[i], want)
	}
	dropped := dropForwarded(t, a)
	for _, way := range ways {
		before := dropped()
		blocked(t, vmA, way)
		must.Greater(t, before, dropped())
	}
	blocked(t, h.outside, fmt.Sprintf("%s:%d", hostAddr, a.hostPort))
}

// The namespace of an allocation is no router for others, and lets nothing out that it
// did not translate.
func TestConnect_ForwardsNothingElse(t *testing.T) {
	h := newTestHost(t)
	a, behind := h.alloc(t), h.alloc(t)

	// The way from the node to another allocation leads through this one. It works as
	// long as there is no card. UDP, because the answers would take another way.
	in(t, h.node, func(l *netlink.Handle) error { return addRoute(l, "203.0.113.0/24", a.addr) })
	in(t, a, func(l *netlink.Handle) error { return addRoute(l, "203.0.113.0/24", behind.addr) })
	in(t, behind, func(l *netlink.Handle) error { return setUp(l, "lo", "203.0.113.1/32") })
	h.set(t, a, map[string]string{"ipv4/ip_forward": "1", "ipv4/conf/all/send_redirects": "0", "ipv4/conf/eth0/send_redirects": "0"})
	target := receive(t, behind, 9999)
	eventually(t, "through the namespace", func() error {
		sendTo(t, h.node, "203.0.113.1:9999", "without a card")
		time.Sleep(10 * time.Millisecond)
		if !target.has("without a card") {
			return fmt.Errorf("it did not arrive")
		}
		return nil
	})

	vm := h.guest(t, mustConnect(t, h.network(t), a.config("a", macA)))
	reaches(t, h.node, fmt.Sprintf("%s:%d", a.addr, webPort), "a sees "+bridgeAddr)
	before := counters(t, a)[counterNotForwarded]
	sendTo(t, h.node, "203.0.113.1:9999", "with a card")
	eventually(t, "the packet is dropped or arrives", func() error {
		if !target.has("with a card") && counters(t, a)[counterNotForwarded] == before {
			return fmt.Errorf("neither")
		}
		return nil
	})
	must.False(t, target.has("with a card"), must.Sprint("the namespace forwarded a packet"))

	// The end of a connection that nobody knows.
	before = counters(t, a)[counterNotForwarded]
	reset := []byte{0x9c, 0x40, 0x23, 0x28, 0, 0, 0, 1, 0, 0, 0, 1, 5 << 4, 0x14, 0, 0, 0, 0, 0, 0}
	vm.send(t, frame(gatewayMAC, macA, etherIPv4, ipPacket("192.0.0.2", outsideAddr, unix.IPPROTO_TCP, reset)))
	eventually(t, "the namespace drops it", func() error {
		if counters(t, a)[counterNotForwarded] == before {
			return fmt.Errorf("nothing was dropped")
		}
		return nil
	})
}

// A Connect over one that ended at any point gives the same as the first one, and
// remembers how the network was before all of them.
func TestConnect_TwiceIsTheSame(t *testing.T) {
	h := newTestHost(t)
	a := h.alloc(t)
	config := a.config("a", macA)
	web := fmt.Sprintf("%s:%d", hostAddr, a.hostPort)
	before := [][]string{h.snapshot(t, h.node), h.snapshot(t, a)}

	n := h.network(t)
	first := mustConnect(t, n, config)
	connected := [][]string{h.snapshot(t, h.node), h.snapshot(t, a)}
	must.NotEq(t, before[0], connected[0])
	must.NotEq(t, before[1], connected[1])
	must.True(t, reflect.DeepEqual(first, mustConnect(t, n, config)))
	must.Eq(t, connected, [][]string{h.snapshot(t, h.node), h.snapshot(t, a)})
	h.guest(t, first)
	reaches(t, h.outside, web, "a sees "+outsideAddr)
	die(n)

	for steps := range len((&card{}).steps()) + 1 {
		t.Run(fmt.Sprintf("after %d steps", steps), func(t *testing.T) {
			ended := h.network(t)
			must.NoError(t, ended.Disconnect(t.Context(), first))
			must.Eq(t, before, [][]string{h.snapshot(t, h.node), h.snapshot(t, a)})
			k, err := ended.newCard(config)
			must.NoError(t, err)
			for _, s := range k.steps()[:steps] {
				must.NoError(t, s.do(), must.Sprint(s.name))
			}
			k.network.Close()
			die(ended)

			// The next start of the task has another MAC.
			next := *config
			next.MAC = "52:54:00:01:02:04"
			n := h.network(t)
			conn := mustConnect(t, n, &next)
			must.Eq(t, first.Restore, conn.Restore)
			must.Eq(t, first.Card.Device, conn.Card.Device)
			must.Eq(t, connected, [][]string{h.snapshot(t, h.node), h.snapshot(t, a)})
			vm := h.guest(t, conn)
			reaches(t, h.outside, web, "a sees "+outsideAddr)
			askForLease(t, vm)
			must.NoError(t, n.Disconnect(t.Context(), conn))
			must.Eq(t, before, [][]string{h.snapshot(t, h.node), h.snapshot(t, a)})
		})
	}
}

// After Disconnect everything is as before, wherever Connect or an earlier Disconnect
// ended, and with nothing known but the ID of the VM.
func TestDisconnect_NothingLeft(t *testing.T) {
	h := newTestHost(t)
	a, b := h.alloc(t), h.alloc(t)
	neighbor := h.network(t)
	h.guest(t, mustConnect(t, neighbor, b.config("b", macB)))
	config := a.config("a", macA)
	before := [][]string{h.snapshot(t, h.node), h.snapshot(t, a), h.files(t)}
	must.Len(t, 1, before[2]) // of the neighbor
	isAsBefore := func(t *testing.T) {
		t.Helper()
		must.Eq(t, before, [][]string{h.snapshot(t, h.node), h.snapshot(t, a), h.files(t)})
	}

	// Nothing was there.
	must.NoError(t, h.network(t).Disconnect(t.Context(), onlyID(config)))
	must.NoError(t, h.network(t).Disconnect(t.Context(), &virt.Connection{Config: *config}))
	isAsBefore(t)

	for steps := range len((&card{}).steps()) + 1 {
		t.Run(fmt.Sprintf("Connect ended after %d steps", steps), func(t *testing.T) {
			ended := h.network(t)
			k, err := ended.newCard(config)
			must.NoError(t, err)
			for _, s := range k.steps()[:steps] {
				must.NoError(t, s.do(), must.Sprint(s.name))
			}
			k.network.Close()
			die(ended)
			for range 2 {
				must.NoError(t, h.network(t).Disconnect(t.Context(), onlyID(config)))
				isAsBefore(t)
			}
		})
	}
	for steps := range len((&Network{}).disconnectSteps(config.ID, config.Name, "", nil)) {
		t.Run(fmt.Sprintf("Disconnect ended after %d steps", steps), func(t *testing.T) {
			ended := h.network(t)
			mustConnect(t, ended, config)
			rec, err := ended.records.read(config.ID, config.Name)
			must.NoError(t, err)
			for _, s := range ended.disconnectSteps(config.ID, config.Name, "", rec)[:steps] {
				must.NoError(t, s.do(), must.Sprint(s.name))
			}
			die(ended)
			must.NoError(t, h.network(t).Disconnect(t.Context(), onlyID(config)))
			isAsBefore(t)
		})
	}

	// The network went first, and only its path is left, or not even that.
	path := filepath.Join(t.TempDir(), "network")
	for _, left := range []bool{true, false} {
		must.NoError(t, os.Symlink(pathOf(a), path))
		onPath := *config
		onPath.Network = path
		conn := mustConnect(t, h.network(t), &onPath)
		must.NoError(t, os.Remove(path))
		if left {
			must.NoError(t, os.WriteFile(path, nil, 0o600))
		}
		must.NoError(t, h.network(t).Disconnect(t.Context(), conn))
		must.Eq(t, before[0], h.snapshot(t, h.node))
		must.Eq(t, before[2], h.files(t))
		_ = os.Remove(path)
		// This one could not be put back, so the test does it.
		for _, s := range h.network(t).putBackSteps(config.ID, config.Name, pathOf(a), nil) {
			must.NoError(t, s.do())
		}
		h.set(t, a, allocSettings)
	}
	isAsBefore(t)

	// A call that is given up at any time.
	for i := range 20 {
		n := h.network(t)
		ctx, cancel := context.WithTimeout(t.Context(), time.Duration(i)*2*time.Millisecond)
		conn, err := n.Connect(ctx, config)
		cancel()
		if err != nil {
			must.ErrorIs(t, err, context.DeadlineExceeded)
			must.Nil(t, conn)
		}
		must.NoError(t, n.Disconnect(t.Context(), onlyID(config)))
		must.MapEmpty(t, n.servers)
		isAsBefore(t)
	}
	reaches(t, h.outside, fmt.Sprintf("%s:%d", hostAddr, b.hostPort), "b sees "+outsideAddr)
}

// A client that starts again answers its guests again, and disturbs nothing.
func TestResume_AnswersAgain(t *testing.T) {
	h := newTestHost(t)
	a := h.alloc(t)
	ended := h.network(t)
	conn := mustConnect(t, ended, a.config("a", macA))
	vm := h.guest(t, conn)
	web := fmt.Sprintf("%s:%d", hostAddr, a.hostPort)
	reaches(t, h.outside, web, "a sees "+outsideAddr)
	askForLease(t, vm)
	open, reader, _, err := dial(h.outside, web, 0)
	must.NoError(t, err)
	defer open.Close()
	must.NoError(t, open.SetDeadline(time.Now().Add(time.Minute)))
	says := func(text string) {
		t.Helper()
		_, err := open.Write([]byte(text))
		must.NoError(t, err)
		got := make([]byte, len(text))
		_, err = io.ReadFull(reader, got)
		must.NoError(t, err)
		must.Eq(t, text, string(got))
	}
	says("before")

	die(ended)
	vm.forget()
	vm.send(t, newRequest(discover).frame())
	says("nobody is here") // and the guest goes on
	must.False(t, vm.sees(func(f []byte) bool { return f[23] == unix.IPPROTO_UDP }))

	n := h.network(t)
	connected := [][]string{h.snapshot(t, h.node), h.snapshot(t, a)}
	for range 2 {
		must.NoError(t, n.Resume(t.Context(), conn))
		must.Eq(t, "192.0.0.2", askForLease(t, vm).yours.String())
		says("after")
	}
	must.Eq(t, connected, [][]string{h.snapshot(t, h.node), h.snapshot(t, a)})

	// Somebody emptied all tables. An open connection does not outlive that, so it goes
	// first.
	open.Close()
	network, err := ns.GetNS(pathOf(a))
	must.NoError(t, err)
	defer network.Close()
	must.NoError(t, removeRules(network))
	must.NotEq(t, connected[1], h.snapshot(t, a))
	must.NoError(t, n.Resume(t.Context(), conn))
	must.Eq(t, connected, [][]string{h.snapshot(t, h.node), h.snapshot(t, a)})
	reaches(t, h.outside, web, "a sees "+outsideAddr)

	must.NoError(t, n.Disconnect(t.Context(), conn))
	must.ErrorIs(t, n.Resume(t.Context(), conn), virt.ErrCardGone)
	must.MapEmpty(t, n.servers)
}

// The client made a new network for the same allocation, with the same path. What was
// written down for the old one does not count there.
func TestConnect_NewNetworkWithTheSamePath(t *testing.T) {
	h := newTestHost(t)
	first, second := h.alloc(t), h.alloc(t)
	other := map[string]string{"ipv4/ip_forward": "1", "ipv4/conf/all/send_redirects": "0", "ipv4/conf/all/accept_redirects": "1"}
	h.set(t, second, other)
	before := h.snapshot(t, second)
	path := filepath.Join(t.TempDir(), "network")
	replace := func(a *testAlloc) {
		_ = os.Remove(path)
		must.NoError(t, os.Symlink(pathOf(a), path))
	}
	config := first.config("a", macA)
	config.Network = path

	// Disconnect, and then Connect, find another network than the one of the record.
	replace(first)
	lost := h.network(t)
	conn := mustConnect(t, lost, config)
	must.Eq(t, allocSettings, settingsBefore(t, conn))
	die(lost)
	replace(second)
	must.ErrorIs(t, h.network(t).Resume(t.Context(), conn), virt.ErrCardGone)
	must.NoError(t, h.network(t).Disconnect(t.Context(), conn))
	must.Eq(t, before, h.snapshot(t, second))

	replace(first)
	lost = h.network(t)
	mustConnect(t, lost, config)
	die(lost)
	replace(second)
	config.Addresses = second.config("a", macA).Addresses
	n := h.network(t)
	conn = mustConnect(t, n, config)
	must.Eq(t, other, settingsBefore(t, conn))
	h.guest(t, conn)
	reaches(t, h.outside, fmt.Sprintf("%s:%d", hostAddr, second.hostPort), "a sees "+outsideAddr)
	must.NoError(t, n.Disconnect(t.Context(), conn))
	must.Eq(t, before, h.snapshot(t, second))
}

// A second VM does not get into the network of the first one, and leaves it alone.
func TestConnect_NetworkOfAnotherVM(t *testing.T) {
	h := newTestHost(t)
	a := h.alloc(t)
	n := h.network(t)
	h.guest(t, mustConnect(t, n, a.config("a", macA)))
	before := [][]string{h.snapshot(t, h.node), h.snapshot(t, a), h.files(t)}

	second := a.config("b", macB)
	conn, err := n.Connect(t.Context(), second)
	must.ErrorIs(t, err, errTaken)
	must.Nil(t, conn)
	must.NoError(t, n.Disconnect(t.Context(), onlyID(second)))
	must.NoError(t, n.Disconnect(t.Context(), &virt.Connection{Config: *second}))
	must.Eq(t, before, [][]string{h.snapshot(t, h.node), h.snapshot(t, a), h.files(t)})
	reaches(t, h.outside, fmt.Sprintf("%s:%d", hostAddr, a.hostPort), "a sees "+outsideAddr)
}

// givenUp is a context that ends after it was asked a number of times.
type givenUp struct {
	context.Context
	after int
}

func (c *givenUp) Err() error {
	if c.after == 0 {
		return context.Canceled
	}
	c.after--
	return nil
}

// A Connect that is given up after any of its steps takes away what it made, also the
// one that ends when all is there. Nobody calls Disconnect for it.
func TestConnect_GivenUp(t *testing.T) {
	h := newTestHost(t)
	a := h.alloc(t)
	n := h.network(t)
	before := [][]string{h.snapshot(t, h.node), h.snapshot(t, a), h.files(t)}
	for after := range len((&card{}).steps()) + 2 {
		conn, err := n.Connect(&givenUp{t.Context(), after}, a.config("a", macA))
		must.ErrorIs(t, err, context.Canceled, must.Sprintf("after %d", after))
		must.Nil(t, conn)
		must.MapEmpty(t, n.servers)
		must.Eq(t, before, [][]string{h.snapshot(t, h.node), h.snapshot(t, a), h.files(t)}, must.Sprintf("after %d", after))
	}
	mustConnect(t, n, a.config("a", macA))
}

// lastMoment is a context that ends when somebody asks it for the last time, and gives
// that answer only after the caller is gone.
type lastMoment struct {
	context.Context
	last  int // the number of that question
	asked atomic.Int64
	ended chan struct{}
	gone  chan struct{}
}

func (c *lastMoment) Done() <-chan struct{} { return c.ended }

func (c *lastMoment) Err() error {
	switch n := int(c.asked.Add(1)); {
	case n < c.last:
		return nil
	case n == c.last:
		close(c.ended)
		<-c.gone
		return nil
	default:
		return context.Canceled
	}
}

// A Connect that nobody waits for any more when all is there takes the card away too.
func TestConnect_GivenUpAtTheEnd(t *testing.T) {
	h := newTestHost(t)
	a := h.alloc(t)
	n := h.network(t)
	before := [][]string{h.snapshot(t, h.node), h.snapshot(t, a), h.files(t)}
	ctx := &lastMoment{Context: t.Context(), last: len((&card{}).steps()) + 2, ended: make(chan struct{}), gone: make(chan struct{})}
	conn, err := n.Connect(ctx, a.config("a", macA))
	close(ctx.gone)
	must.ErrorIs(t, err, context.Canceled)
	must.Nil(t, conn)

	// The next call waits until all is done.
	cards, err := n.Cards(t.Context())
	must.NoError(t, err)
	must.SliceEmpty(t, cards)
	must.MapEmpty(t, n.servers)
	must.Eq(t, before, [][]string{h.snapshot(t, h.node), h.snapshot(t, a), h.files(t)})
}

// A neighbor in the network of the allocation does not reach the guest by its private
// address. The way by the address of the allocation works.
func TestConnect_PrivateAddressFromOutside(t *testing.T) {
	h := newTestHost(t)
	a := h.alloc(t)
	vm := h.guest(t, mustConnect(t, h.network(t), a.config("a", macA)))
	guest := receive(t, vm, 9999)
	in(t, h.node, func(l *netlink.Handle) error { return addRoute(l, "192.0.0.2/32", a.addr) })
	reaches(t, h.node, fmt.Sprintf("%s:%d", a.addr, webPort), "a sees "+bridgeAddr)
	before := counters(t, a)[counterNotForwarded]

	sendTo(t, h.node, "192.0.0.2:9999", "private")
	eventually(t, "the packet is dropped or arrives", func() error {
		if !guest.has("private") && counters(t, a)[counterNotForwarded] == before {
			return fmt.Errorf("neither")
		}
		return nil
	})
	must.False(t, guest.has("private"))
	blocked(t, h.node, fmt.Sprintf("192.0.0.2:%d", webPort))
	reaches(t, h.node, fmt.Sprintf("%s:%d", a.addr, webPort), "a sees "+bridgeAddr)
}

// Somebody took the redirect of one interface away. All interfaces are there, but the
// guest is cut off.
func TestResume_NoRedirect(t *testing.T) {
	h := newTestHost(t)
	a := h.alloc(t)
	n := h.network(t)
	conn := mustConnect(t, n, a.config("a", macA))
	tap, pair := deviceNames(conn.Config.ID, conn.Config.Name)
	for _, name := range []string{tap, pair} {
		conn = mustConnect(t, n, a.config("a", macA))
		must.NoError(t, n.Resume(t.Context(), conn))
		in(t, h.node, func(l *netlink.Handle) error {
			link, err := l.LinkByName(name)
			if err != nil {
				return err
			}
			filters, err := l.FilterList(link, netlink.HANDLE_MIN_INGRESS)
			if err != nil {
				return err
			}
			for _, f := range filters {
				if err := l.FilterDel(f); err != nil {
					return err
				}
			}
			return nil
		})
		err := n.Resume(t.Context(), conn)
		must.ErrorIs(t, err, virt.ErrCardGone)
		must.ErrorContains(t, err, "the frames of "+name+" are not redirected")
	}
}

// The contract of virt.HostNetwork, with cards in real networks.
func TestContract(t *testing.T) {
	requireRoot(t)
	virttest.RunNetworkTests(t, func(tb testing.TB) *virttest.NetworkHost {
		t := tb.(*testing.T)
		h := newTestHost(t)
		dir := t.TempDir()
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
				c := a.config(fmt.Sprint(h.allocs), macA)
				c.Network = filepath.Join(dir, fmt.Sprint(h.allocs))
				must.NoError(t, os.Symlink(pathOf(a), c.Network))
				return c
			},
			EndNetwork: func(_ testing.TB, network string) { must.NoError(t, os.Remove(network)) },
			RenewNetwork: func(_ testing.TB, network string) {
				must.NoError(t, os.Remove(network))
				a := h.alloc(t)
				h.set(t, a, map[string]string{"ipv4/ip_forward": "1", "ipv4/conf/all/send_redirects": "0", "ipv4/conf/all/accept_redirects": "1"})
				must.NoError(t, os.Symlink(pathOf(a), network))
			},
			IPv6: func(testing.TB, *virt.CardConfig) ([]netip.Prefix, netip.Addr) { return nil, netip.Addr{} },
		}
	})
}

// The new network with the same path has the card of another VM. Resume does not take
// that one for its own.
func TestResume_NetworkOfAnotherVM(t *testing.T) {
	h := newTestHost(t)
	first, second := h.alloc(t), h.alloc(t)
	path := filepath.Join(t.TempDir(), "network")
	must.NoError(t, os.Symlink(pathOf(first), path))
	config := first.config("a", macA)
	config.Network = path
	conn := mustConnect(t, h.network(t), config)
	n := h.network(t)
	h.guest(t, mustConnect(t, n, second.config("b", macB)))

	must.NoError(t, os.Remove(path))
	must.NoError(t, os.Symlink(pathOf(second), path))
	must.ErrorIs(t, h.network(t).Resume(t.Context(), conn), virt.ErrCardGone)
	reaches(t, h.outside, fmt.Sprintf("%s:%d", hostAddr, second.hostPort), "b sees "+outsideAddr)
}

// The gateway does not tell the guest of a shorter way, where a packet leaves by the
// interface at which it came.
func TestConnect_NoRedirects(t *testing.T) {
	h := newTestHost(t)
	a := h.alloc(t)
	vm := h.guest(t, mustConnect(t, h.network(t), a.config("a", macA)))
	redirected := func(f []byte) bool {
		const redirect = 5
		return f[12] == 8 && f[13] == 0 && f[23] == unix.IPPROTO_ICMP && f[34] == redirect
	}
	reaches(t, vm, fmt.Sprintf("%s:%d", a.addr, webPort), "a sees 192.0.0.1")
	must.False(t, vm.sees(redirected), must.Sprint("for the own address of the allocation"))

	// A neighbor that does not exist, by the gateway. That one asks for it last.
	vm.send(t, frame(gatewayMAC, macA, etherIPv4, packet("192.0.0.2", "192.0.0.3", 9999, "to a neighbor")))
	eventually(t, "the gateway looks for the neighbor", func() error {
		if !vm.sees(func(f []byte) bool {
			return len(f) >= 42 && f[12] == 8 && f[13] == 6 && f[21] == arpAsk && slices.Equal(f[38:42], []byte{192, 0, 0, 3})
		}) {
			return fmt.Errorf("it does not ask")
		}
		return nil
	})
	must.False(t, vm.sees(redirected), must.Sprint("for a neighbor"))

	// The kernel sends them if one of the two settings says so.
	in(t, a, func(*netlink.Handle) error {
		for _, name := range []string{"all", guestInterface} {
			got, err := os.ReadFile(filepath.Join(h.proc, "sys/net/ipv4/conf", name, "send_redirects"))
			if err != nil {
				return err
			}
			if strings.TrimSpace(string(got)) != "0" {
				return fmt.Errorf("send_redirects of %s is %s", name, got)
			}
		}
		return nil
	})
}

// The host itself never gets a frame of the guest, also if it does not look where a
// packet comes from.
func TestConnect_HostGetsNoFrame(t *testing.T) {
	h := newTestHost(t)
	h.set(t, h.node, map[string]string{"ipv4/conf/all/rp_filter": "0", "ipv4/conf/default/rp_filter": "0"})
	a := h.alloc(t)
	conn := mustConnect(t, h.network(t), a.config("a", macA))
	vm := h.guest(t, conn)
	host := receive(t, h.node, 9999)
	var tap mac
	in(t, h.node, func(l *netlink.Handle) error {
		link, err := l.LinkByName(conn.Card.Device)
		if err == nil {
			tap = mac(link.Attrs().HardwareAddr)
		}
		return err
	})
	for name, to := range map[string]mac{"to the tap": tap, "to all": broadcast} {
		eventually(t, "a frame after the one "+name, func() error {
			vm.send(t, frame(to, macA, etherIPv4, packet("192.0.0.2", bridgeAddr, 9999, name)))
			vm.send(t, frame(gatewayMAC, macA, etherIPv4, packet("192.0.0.2", bridgeAddr, 9999, "after "+name)))
			time.Sleep(10 * time.Millisecond)
			if !host.has("after " + name) {
				return fmt.Errorf("it did not arrive")
			}
			return nil
		})
		must.False(t, host.has(name), must.Sprintf("the host got the frame %s", name))
	}
}

// The interfaces at the host have no IPv6. The kernel gives them an address a moment
// after they are up, so the setting is what counts here.
func TestConnect_NoIPv6AtTheHost(t *testing.T) {
	h := newTestHost(t)
	conn := mustConnect(t, h.network(t), h.alloc(t).config("a", macA))
	if _, err := os.Stat(filepath.Join(h.proc, "sys/net/ipv6")); os.IsNotExist(err) {
		t.Skip("the kernel has no IPv6")
	}
	tap, pair := deviceNames(conn.Config.ID, conn.Config.Name)
	got := map[string]string{}
	in(t, h.node, func(*netlink.Handle) error {
		for _, name := range []string{tap, pair} {
			data, err := os.ReadFile(filepath.Join(h.proc, "sys/net/ipv6/conf", name, "disable_ipv6"))
			if err != nil {
				return err
			}
			got[name] = strings.TrimSpace(string(data))
		}
		return nil
	})
	must.Eq(t, map[string]string{tap: "1", pair: "1"}, got)
}

// The host of the test has all that a card needs, and what Check names loads by itself.
func TestCheck(t *testing.T) {
	requireRoot(t)
	features, err := New(testLogger(t), t.TempDir()).Check(t.Context())
	must.NoError(t, err)
	must.Eq(t, map[string]bool{string(virt.CardTranslated): true, string(virt.CardDirect): true}, features)
	ended, cancel := context.WithCancel(t.Context())
	cancel()
	_, err = New(testLogger(t), t.TempDir()).Check(ended)
	must.ErrorIs(t, err, context.Canceled)
}

// The names of the settings are those that the snapshots of the tests look at.
func TestChangedSettings(t *testing.T) {
	for _, s := range translatedSettings {
		must.MapContainsKey(t, allocSettings, s.name)
		must.False(t, strings.HasPrefix(s.name, "/"))
	}
	// The kernel sets others with it.
	must.Eq(t, "ipv4/ip_forward", translatedSettings[0].name)
	must.Eq(t, "ipv4/ip_forward", directSettings[0].name)
	must.MapLen(t, len(translatedSettings), allocSettings)
}
