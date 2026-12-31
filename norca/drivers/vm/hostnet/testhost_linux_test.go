// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package hostnet

import (
	"bufio"
	"encoding/binary"
	"fmt"
	"io"
	"maps"
	"net"
	"net/netip"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/bacanoo-io/norca/norca/drivers/vm/virt"
	"github.com/bacanoo-io/norca/norca/helper/testlog"
	"github.com/containernetworking/plugins/pkg/ns"
	"github.com/google/nftables"
	"github.com/google/nftables/binaryutil"
	"github.com/google/nftables/expr"
	"github.com/hashicorp/go-hclog"
	"github.com/shoenig/test/must"
	"github.com/shoenig/test/wait"
	"github.com/vishvananda/netlink"
	"golang.org/x/sys/unix"
)

// The tests of a testHost make interfaces and rules in throw-away network namespaces
// and need root. They only run with NORCA_NFT_ROOT_TESTS=1 as root, and never touch the
// network namespace of the host.

func requireRoot(t *testing.T) {
	t.Helper()
	if os.Getenv("NORCA_NFT_ROOT_TESTS") != "1" {
		t.Skip("set NORCA_NFT_ROOT_TESTS=1 and run as root to run the network tests")
	}
	if os.Geteuid() != 0 {
		t.Skip("the network tests need root")
	}
}

// testHost is a host with a bridge for its allocations, as the CNI plugins set it up,
// and another machine beside it. The host publishes port 8080 of each allocation.
//
//	outside 10.96.0.2 -- 10.96.0.1 node, br0 10.98.0.1 -- eth0 10.98.0.2 [allocation]
type testHost struct {
	node    ns.NetNS
	outside ns.NetNS
	proc    string
	dir     string
	allocs  int
}

const (
	hostAddr    = "10.96.0.1"
	bridgeAddr  = "10.98.0.1"
	outsideAddr = "10.96.0.2"

	webPort  = 8080  // of a guest
	hostPort = 20000 // of the first allocation, the next one has the next port

	// The network of an allocation can have less than the usual 1500.
	testMTU = 1400
)

func newNetNS(t *testing.T) ns.NetNS {
	t.Helper()
	n, err := ns.TempNetNS()
	must.NoError(t, err)
	t.Cleanup(func() { n.Close() })
	return n
}

// pathOf returns a path of a namespace that is good for the whole process.
func pathOf(n ns.NetNS) string { return fmt.Sprintf("/proc/%d/fd/%d", os.Getpid(), n.Fd()) }

// in calls f in a namespace. f does not end the test, because it has a goroutine of its
// own.
func in(t testing.TB, n ns.NetNS, f func(h *netlink.Handle) error) {
	t.Helper()
	must.NoError(t, inNetwork(n, f))
}

func (h *testHost) set(t *testing.T, n ns.NetNS, settings map[string]string) {
	t.Helper()
	in(t, n, func(*netlink.Handle) error {
		// The kernel sets others with ip_forward, so this one is first.
		const first = "ipv4/ip_forward"
		for _, name := range slices.Concat([]string{first}, slices.Collect(maps.Keys(settings))) {
			value, ok := settings[name]
			if !ok {
				continue
			}
			if err := os.WriteFile(filepath.Join(h.proc, "sys/net", name), []byte(value), 0o644); err != nil {
				return err
			}
		}
		return nil
	})
}

// setIfThere is set for a setting that a kernel does not have to have.
func (h *testHost) setIfThere(t *testing.T, n ns.NetNS, name, value string) {
	t.Helper()
	in(t, n, func(*netlink.Handle) error {
		err := os.WriteFile(filepath.Join(h.proc, "sys/net", name), []byte(value), 0o644)
		if os.IsNotExist(err) {
			return nil
		}
		return err
	})
}

func setUp(h *netlink.Handle, name string, cidrs ...string) error {
	link, err := h.LinkByName(name)
	if err != nil {
		return err
	}
	for _, cidr := range cidrs {
		addr, err := netlink.ParseAddr(cidr)
		if err != nil {
			return err
		}
		if err := h.AddrAdd(link, addr); err != nil {
			return err
		}
	}
	return h.LinkSetUp(link)
}

func addRoute(h *netlink.Handle, dest, gateway string) error {
	route := &netlink.Route{Gw: net.ParseIP(gateway)}
	if dest != "" {
		_, route.Dst, _ = net.ParseCIDR(dest)
	}
	return h.RouteAdd(route)
}

// connectTo adds a pair of interfaces between two namespaces.
func connectTo(h *netlink.Handle, name, peer string, to ns.NetNS, mtu int) error {
	attrs := netlink.NewLinkAttrs()
	attrs.Name, attrs.MTU = name, mtu
	pair := netlink.NewVeth(attrs)
	pair.PeerName, pair.PeerNamespace = peer, netlink.NsFd(int(to.Fd()))
	return h.LinkAdd(pair)
}

func newTestHost(t *testing.T) *testHost {
	t.Helper()
	requireRoot(t)
	h := &testHost{node: newNetNS(t), outside: newNetNS(t), proc: t.TempDir(), dir: filepath.Join(t.TempDir(), "network")}

	// The settings of the network are those of the namespace of the thread. A container
	// has them read-only, so the test mounts its own.
	must.NoError(t, unix.Mount("proc", h.proc, "proc", 0, ""))
	t.Cleanup(func() { _ = unix.Unmount(h.proc, unix.MNT_DETACH) })
	h.set(t, h.node, map[string]string{"ipv4/ip_forward": "1"})
	// As the deployer sets it. The file is there with br_netfilter only.
	in(t, h.node, func(*netlink.Handle) error {
		_ = os.WriteFile(filepath.Join(h.proc, "sys/net/bridge/bridge-nf-call-iptables"), []byte("1"), 0o644)
		return nil
	})

	in(t, h.node, func(l *netlink.Handle) error {
		attrs := netlink.NewLinkAttrs()
		attrs.Name = "br0"
		if err := l.LinkAdd(&netlink.Bridge{LinkAttrs: attrs}); err != nil {
			return err
		}
		if err := connectTo(l, "out0", "eth0", h.outside, 1500); err != nil {
			return err
		}
		if err := setUp(l, "lo"); err != nil {
			return err
		}
		if err := setUp(l, "br0", bridgeAddr+"/24"); err != nil {
			return err
		}
		return setUp(l, "out0", hostAddr+"/24")
	})
	in(t, h.outside, func(l *netlink.Handle) error {
		if err := setUp(l, "lo"); err != nil {
			return err
		}
		if err := setUp(l, "eth0", outsideAddr+"/24"); err != nil {
			return err
		}
		return addRoute(l, "", hostAddr)
	})
	return h
}

// network returns a client that starts, over what earlier ones left behind.
func (h *testHost) network(t *testing.T) *Network {
	t.Helper()
	n := New(testlog.HCLogger(t), h.dir)
	n.host, n.proc = h.node, h.proc
	t.Cleanup(func() { die(n) })
	return n
}

// die ends a client: its sockets are closed, and it does nothing else any more.
func die(n *Network) {
	for tap, s := range n.servers {
		s.close()
		delete(n.servers, tap)
	}
}

// testAlloc is an allocation with the network mode "bridge".
type testAlloc struct {
	ns.NetNS
	addr     string
	hostPort int
	link     string // its interface at the node
}

// The settings that a new namespace has here, whatever the machine of the test has. The
// host does not take redirects.
var allocSettings = map[string]string{"ipv4/ip_forward": "0", "ipv4/conf/all/send_redirects": "1", "ipv4/conf/all/accept_redirects": "0"}

func (h *testHost) alloc(t *testing.T) *testAlloc {
	t.Helper()
	return h.allocAt(t, fmt.Sprintf("10.98.0.%d", h.allocs+2))
}

func (h *testHost) allocAt(t *testing.T, addr string) *testAlloc {
	t.Helper()
	a := &testAlloc{NetNS: newNetNS(t), addr: addr, hostPort: hostPort + h.allocs, link: fmt.Sprintf("alloc%d", h.allocs+1)}
	h.allocs++
	h.set(t, a, allocSettings)
	// An address of IPv6 is good soon. The kernel would ask for a second if it is free.
	h.setIfThere(t, a, "ipv6/conf/default/accept_dad", "0")
	in(t, h.node, func(l *netlink.Handle) error {
		if err := connectTo(l, a.link, "eth0", a, testMTU); err != nil {
			return err
		}
		link, err := l.LinkByName(a.link)
		if err != nil {
			return err
		}
		bridge, err := l.LinkByName("br0")
		if err != nil {
			return err
		}
		if err := l.LinkSetMaster(link, bridge); err != nil {
			return err
		}
		return l.LinkSetUp(link)
	})
	in(t, a, func(l *netlink.Handle) error {
		if err := setUp(l, "lo"); err != nil {
			return err
		}
		if err := setUp(l, "eth0", a.addr+"/24"); err != nil {
			return err
		}
		return addRoute(l, "", bridgeAddr)
	})
	h.waitForIPv6(t, a)
	h.publish(t, a)
	return a
}

// publish writes the rules of the plugins for an allocation, each into a table of its
// own.
func (h *testHost) publish(t *testing.T, a *testAlloc) {
	t.Helper()
	conn, err := rulesOf(h.node)
	must.NoError(t, err)
	r := ruleset{conn, conn.AddTable(&nftables.Table{Name: fmt.Sprintf("plugins%d", a.hostPort), Family: nftables.TableFamilyINet})}
	addr := netip.MustParseAddr(a.addr)
	for name, hook := range map[string]*nftables.ChainHook{"prerouting": nftables.ChainHookPrerouting, "output": nftables.ChainHookOutput} {
		chain := conn.AddChain(&nftables.Chain{Name: name, Table: r.table, Type: nftables.ChainTypeNAT, Hooknum: hook, Priority: nftables.ChainPriorityNATDest})
		r.add(chain, destination(netip.MustParseAddr(hostAddr)), protocol(unix.IPPROTO_TCP),
			field(expr.PayloadBaseTransportHeader, 2, expr.CmpOpEq, binaryutil.BigEndian.PutUint16(uint16(a.hostPort))),
			[]expr.Any{
				&expr.Immediate{Register: 1, Data: addr.AsSlice()},
				&expr.Immediate{Register: 2, Data: binaryutil.BigEndian.PutUint16(webPort)},
				&expr.NAT{Type: expr.NATTypeDestNAT, Family: unix.NFPROTO_IPV4, RegAddrMin: 1, RegProtoMin: 2},
			})
	}
	post := conn.AddChain(&nftables.Chain{Name: "postrouting", Table: r.table, Type: nftables.ChainTypeNAT,
		Hooknum: nftables.ChainHookPostrouting, Priority: nftables.ChainPriorityNATSource})
	r.add(post, source(addr), goesTo("out0"), []expr.Any{&expr.Masq{}})
	// From the bridge to a port of the host, and so back to the bridge.
	none := binaryutil.NativeEndian.PutUint32(0)
	r.add(post, source(addr), goesTo("br0"), []expr.Any{
		&expr.Ct{Register: 1, Key: expr.CtKeySTATUS},
		&expr.Bitwise{SourceRegister: 1, DestRegister: 1, Len: 4, Mask: binaryutil.NativeEndian.PutUint32(1 << 5), Xor: none}, // IPS_DST_NAT
		&expr.Cmp{Op: expr.CmpOpNeq, Register: 1, Data: none},
		&expr.Masq{},
	})
	must.NoError(t, conn.Flush())
}

// config is the card of a VM in the allocation.
func (a *testAlloc) config(name string, hw mac) *virt.CardConfig {
	return &virt.CardConfig{
		ID: virt.VMID("norca-" + name + "-vm"), Name: "main", Mode: virt.CardTranslated,
		Network: pathOf(a), Interface: "eth0", Addresses: []netip.Prefix{netip.MustParsePrefix(a.addr + "/24")},
		MAC: net.HardwareAddr(hw[:]).String(), DNS: []netip.Addr{netip.MustParseAddr("10.0.0.53")}, Hostname: name,
	}
}

// testVM is a network namespace in the place of a guest. The test opens the tap, as the
// hypervisor does, and hands the frames to and from a tap in the namespace.
type testVM struct {
	ns.NetNS
	name string
	mac  mac
	tap  *os.File // the one of the host

	mu  sync.Mutex
	got [][]byte
}

// vnetHeader is the header of each frame: the card has nothing to do for it.
const vnetHeader = 10

func openTap(name string, flags uint16) (*os.File, error) {
	fd, err := unix.Open("/dev/net/tun", unix.O_RDWR|unix.O_NONBLOCK|unix.O_CLOEXEC, 0)
	if err != nil {
		return nil, err
	}
	req, err := unix.NewIfreq(name)
	if err == nil {
		req.SetUint16(unix.IFF_TAP | unix.IFF_NO_PI | unix.IFF_VNET_HDR | flags)
		err = unix.IoctlIfreq(fd, unix.TUNSETIFF, req)
	}
	if err != nil {
		unix.Close(fd)
		return nil, fmt.Errorf("%s: %w", name, err)
	}
	return os.NewFile(uintptr(fd), name), nil
}

// guest starts a guest behind a card. It has its address already, as from DHCP.
func (h *testHost) guest(t *testing.T, conn *virt.Connection) *testVM {
	t.Helper()
	hw, err := net.ParseMAC(conn.Card.MAC)
	must.NoError(t, err)
	vm := &testVM{NetNS: newNetNS(t), name: conn.Config.Hostname, mac: mac(hw)}
	in(t, h.node, func(*netlink.Handle) (err error) {
		vm.tap, err = openTap(conn.Card.Device, 0)
		return err
	})
	h.waitUntilUp(t, conn.Card.Device)
	addr, gateway := "192.0.0.2/29", "192.0.0.1"
	if conn.Config.Mode == virt.CardDirect {
		addr, gateway = conn.Config.Addresses[0].String(), bridgeAddr
	}
	var inner *os.File
	in(t, vm, func(l *netlink.Handle) (err error) {
		if inner, err = openTap("eth0", unix.IFF_TUN_EXCL); err != nil {
			return err
		}
		// It would send by itself.
		if err := os.WriteFile(filepath.Join(h.proc, "sys/net/ipv6/conf/eth0/disable_ipv6"), []byte("1"), 0o644); err != nil && !os.IsNotExist(err) {
			return err
		}
		link, err := l.LinkByName("eth0")
		if err != nil {
			return err
		}
		if err := l.LinkSetHardwareAddr(link, hw); err != nil {
			return err
		}
		if err := l.LinkSetMTU(link, conn.Card.MTU); err != nil {
			return err
		}
		if err := setUp(l, "lo"); err != nil {
			return err
		}
		if err := setUp(l, "eth0", addr); err != nil {
			return err
		}
		if !strings.HasSuffix(addr, "/32") {
			return addRoute(l, "", gateway)
		}
		return nil // the test does it
	})
	var pumps sync.WaitGroup
	pump := func(from, to *os.File, see func([]byte)) {
		buf := make([]byte, 1<<16)
		for {
			n, err := from.Read(buf)
			if err != nil {
				return
			}
			see(buf[vnetHeader:n])
			_, _ = to.Write(buf[:n]) // the interface can be down for a moment
		}
	}
	pumps.Go(func() { pump(vm.tap, inner, vm.see) })
	pumps.Go(func() { pump(inner, vm.tap, func([]byte) {}) })
	t.Cleanup(func() {
		vm.tap.Close()
		inner.Close()
		pumps.Wait()
	})
	listen(t, vm, vm.name, webPort)
	return vm
}

// waitUntilUp waits until frames go to a guest. The kernel needs a moment for it after the
// hypervisor opened the tap. A real guest needs much more to start.
func (h *testHost) waitUntilUp(t *testing.T, tap string) {
	t.Helper()
	eventually(t, tap+" is up", func() error {
		return inNetwork(h.node, func(l *netlink.Handle) error { return isUp(l, tap) })
	})
}

func isUp(l *netlink.Handle, name string) error {
	link, err := l.LinkByName(name)
	if err == nil && link.Attrs().OperState != netlink.OperUp {
		err = fmt.Errorf("%s is %s", name, link.Attrs().OperState)
	}
	return err
}

func (vm *testVM) see(frame []byte) {
	vm.mu.Lock()
	defer vm.mu.Unlock()
	if len(vm.got) < 10000 {
		vm.got = append(vm.got, slices.Clone(frame))
	}
}

// sees reports whether a frame came to the guest that f takes.
func (vm *testVM) sees(f func(frame []byte) bool) bool {
	vm.mu.Lock()
	defer vm.mu.Unlock()
	return slices.ContainsFunc(vm.got, f)
}

func (vm *testVM) forget() {
	vm.mu.Lock()
	defer vm.mu.Unlock()
	vm.got = nil
}

// send sends a frame as a guest can do it that does not keep to anything.
func (vm *testVM) send(t *testing.T, frame []byte) {
	t.Helper()
	if _, err := vm.tap.Write(append(make([]byte, vnetHeader), frame...)); err != nil {
		t.Errorf("failed to send: %v", err)
	}
}

// listen says to everybody who connects its name and whom it sees, and then says again
// what it hears.
func listen(t *testing.T, n ns.NetNS, name string, port int) {
	t.Helper()
	var l net.Listener
	in(t, n, func(*netlink.Handle) (err error) {
		l, err = net.Listen("tcp4", fmt.Sprintf(":%d", port))
		return err
	})
	t.Cleanup(func() { l.Close() })
	go func() {
		for {
			c, err := l.Accept()
			if err != nil {
				return
			}
			go func() {
				defer c.Close()
				host, _, _ := net.SplitHostPort(c.RemoteAddr().String())
				_, _ = fmt.Fprintf(c, "%s sees %s\n", name, host)
				_, _ = io.Copy(c, c)
			}()
		}
	}()
}

// dial connects and returns what the other side says first.
func dial(from ns.NetNS, addr string, localPort int) (c net.Conn, r *bufio.Reader, hello string, err error) {
	const short = 500 * time.Millisecond
	err = inNetwork(from, func(*netlink.Handle) (err error) {
		d := net.Dialer{Timeout: short}
		if localPort != 0 {
			d.LocalAddr = &net.TCPAddr{Port: localPort}
		}
		c, err = d.Dial("tcp4", addr)
		return err
	})
	if err != nil {
		return nil, nil, "", err
	}
	_ = c.SetReadDeadline(time.Now().Add(short))
	r = bufio.NewReader(c)
	hello, err = r.ReadString('\n')
	if err != nil {
		c.Close()
		return nil, nil, "", err
	}
	_ = c.SetReadDeadline(time.Time{})
	return c, r, strings.TrimSpace(hello), nil
}

func eventually(t *testing.T, what string, f func() error) {
	t.Helper()
	must.Wait(t, wait.InitialSuccess(wait.ErrorFunc(f), wait.Timeout(20*time.Second), wait.Gap(20*time.Millisecond)), must.Sprint(what))
}

// reaches waits until the connection leads to the one that says this.
func reaches(t *testing.T, from ns.NetNS, addr, want string) {
	t.Helper()
	eventually(t, "to "+addr, func() error {
		c, _, hello, err := dial(from, addr, 0)
		if err != nil {
			return err
		}
		c.Close()
		if hello != want {
			return fmt.Errorf("%q answers, and not %q", hello, want)
		}
		return nil
	})
}

// blocked tries once, after it was seen that the way works.
func blocked(t *testing.T, from ns.NetNS, addr string) {
	t.Helper()
	c, _, hello, err := dial(from, addr, 0)
	if err == nil {
		c.Close()
		t.Fatalf("%s answers: %s", addr, hello)
	}
}

// inbox is what came to a port of UDP.
type inbox struct {
	mu  sync.Mutex
	got []string
}

func (b *inbox) has(text string) bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	return slices.Contains(b.got, text)
}

func receive(t *testing.T, n ns.NetNS, port int) *inbox {
	t.Helper()
	var c net.PacketConn
	in(t, n, func(*netlink.Handle) (err error) {
		c, err = net.ListenPacket("udp", fmt.Sprintf(":%d", port))
		return err
	})
	t.Cleanup(func() { c.Close() })
	b := &inbox{}
	go func() {
		buf := make([]byte, 2048)
		for {
			n, _, err := c.ReadFrom(buf)
			if err != nil {
				return
			}
			b.mu.Lock()
			b.got = append(b.got, string(buf[:n]))
			b.mu.Unlock()
		}
	}()
	return b
}

// sendTo sends one packet of UDP.
func sendTo(t *testing.T, from ns.NetNS, addr, text string) {
	t.Helper()
	in(t, from, func(*netlink.Handle) error {
		c, err := net.Dial("udp4", addr)
		if err != nil {
			return err
		}
		defer c.Close()
		_, err = c.Write([]byte(text))
		return err
	})
}

// The frames that a test makes by hand.

func frame(to, from mac, kind uint16, body []byte) []byte {
	f := append(append([]byte{}, to[:]...), from[:]...)
	return append(binary.BigEndian.AppendUint16(f, kind), body...)
}

func packet(source, dest string, port uint16, text string) []byte {
	udp := binary.BigEndian.AppendUint16([]byte{0x15, 0xb3}, port)
	udp = binary.BigEndian.AppendUint16(udp, uint16(8+len(text)))
	udp = append(append(udp, 0, 0), text...) // no checksum
	return ipPacket(source, dest, unix.IPPROTO_UDP, udp)
}

func ipPacket(source, dest string, proto byte, body []byte) []byte {
	ip := []byte{0x45, 0, 0, 0, 0, 1, 0, 0, 64, proto, 0, 0}
	binary.BigEndian.PutUint16(ip[2:], uint16(20+len(body)))
	ip = append(append(ip, netip.MustParseAddr(source).AsSlice()...), netip.MustParseAddr(dest).AsSlice()...)
	binary.BigEndian.PutUint16(ip[10:], ^onesSum(ip))
	return append(ip, body...)
}

const (
	arpAsk    = 1
	arpAnswer = 2
)

func arp(op uint16, hw mac, source, target string) []byte {
	b := []byte{0, 1, 8, 0, 6, 4, 0, byte(op)}
	b = append(append(b, hw[:]...), netip.MustParseAddr(source).AsSlice()...)
	return append(append(b, make([]byte, 6)...), netip.MustParseAddr(target).AsSlice()...)
}

// neighborAsk asks for the MAC of an IPv6 address, and ping6 for an answer of all.
func neighborAsk(hw mac, source, target string) []byte {
	body := append([]byte{135, 0, 0, 0, 0, 0, 0, 0}, netip.MustParseAddr(target).AsSlice()...)
	return icmp6(source, "ff02::1", append(append(body, 1, 1), hw[:]...))
}

func ping6(source string) []byte { return icmp6(source, "ff02::1", []byte{128, 0, 0, 0, 0, 1, 0, 1}) }

func icmp6(source, dest string, body []byte) []byte {
	from, to := netip.MustParseAddr(source).AsSlice(), netip.MustParseAddr(dest).AsSlice()
	sum := slices.Concat(from, to, []byte{0, 0, 0, byte(len(body)), 0, 0, 0, unix.IPPROTO_ICMPV6}, body)
	binary.BigEndian.PutUint16(body[2:], ^onesSum(sum))
	return slices.Concat([]byte{0x60, 0, 0, 0, 0, byte(len(body)), unix.IPPROTO_ICMPV6, 255}, from, to, body)
}

func isARPAnswerFrom(addr string) func(f []byte) bool {
	from := netip.MustParseAddr(addr).AsSlice()
	return func(f []byte) bool {
		return len(f) >= 42 && f[12] == 8 && f[13] == 6 && f[21] == arpAnswer && slices.Equal(f[28:32], from)
	}
}

// counters returns the counters of the tables of the card.
func counters(t *testing.T, n ns.NetNS) map[string]uint64 {
	t.Helper()
	conn, err := rulesOf(n)
	must.NoError(t, err)
	out := map[string]uint64{}
	tables, err := conn.ListTables()
	must.NoError(t, err)
	want := 4
	for _, table := range tables {
		if table.Name != tableName {
			continue
		}
		if table.Family == nftables.TableFamilyBridge {
			want = 5
		}
		objects, err := conn.GetObjects(table)
		must.NoError(t, err)
		for _, o := range objects {
			if c, ok := o.(*nftables.CounterObj); ok {
				out[c.Name] = c.Packets
			}
		}
	}
	must.MapLen(t, want, out)
	return out
}

// dropForwarded adds a table that forwards nothing, and returns a function that counts
// what it dropped.
func dropForwarded(t *testing.T, n ns.NetNS) func() uint64 {
	t.Helper()
	conn, err := rulesOf(n)
	must.NoError(t, err)
	r := ruleset{conn, conn.AddTable(&nftables.Table{Name: "closed", Family: nftables.TableFamilyINet})}
	r.counter("dropped")
	chain := conn.AddChain(&nftables.Chain{Name: "forward", Table: r.table, Type: nftables.ChainTypeFilter,
		Hooknum: nftables.ChainHookForward, Priority: nftables.ChainPriorityFilter})
	r.add(chain, count("dropped"), verdict(expr.VerdictDrop))
	must.NoError(t, conn.Flush())
	return func() uint64 {
		o, err := conn.GetObject(&nftables.CounterObj{Table: r.table, Name: "dropped"})
		must.NoError(t, err)
		return o.(*nftables.CounterObj).Packets
	}
}

// snapshot is all of a namespace that a card can change.
func (h *testHost) snapshot(t *testing.T, n ns.NetNS) []string {
	t.Helper()
	var out []string
	in(t, n, func(l *netlink.Handle) error {
		links, err := l.LinkList()
		if err != nil {
			return err
		}
		names := map[int]string{}
		for _, link := range links {
			a := link.Attrs()
			names[a.Index] = a.Name
			out = append(out, fmt.Sprintf("link %s %s mtu %d up %t", a.Name, link.Type(), a.MTU, a.Flags&net.FlagUp != 0))
			qdiscs, err := l.QdiscList(link)
			if err != nil {
				return err
			}
			for _, q := range qdiscs {
				if q.Type() != "clsact" {
					continue
				}
				filters, err := l.FilterList(link, netlink.HANDLE_MIN_INGRESS)
				if err != nil {
					return err
				}
				out = append(out, fmt.Sprintf("redirect %s, %d filters", a.Name, len(filters)))
			}
		}
		addrs, err := l.AddrList(nil, netlink.FAMILY_V4)
		if err != nil {
			return err
		}
		for _, a := range addrs {
			out = append(out, fmt.Sprintf("address %s %s", names[a.LinkIndex], a.IPNet))
		}
		routes, err := l.RouteList(nil, netlink.FAMILY_V4)
		if err != nil {
			return err
		}
		for _, r := range routes {
			out = append(out, fmt.Sprintf("route %s by %s %s", r.Dst, r.Gw, names[r.LinkIndex]))
		}
		for name := range allocSettings {
			value, err := os.ReadFile(filepath.Join(h.proc, "sys/net", name))
			if err != nil {
				return err
			}
			out = append(out, fmt.Sprintf("setting %s %s", name, strings.TrimSpace(string(value))))
		}
		return nil
	})
	conn, err := rulesOf(n)
	must.NoError(t, err)
	chains, err := conn.ListChains()
	must.NoError(t, err)
	for _, c := range chains {
		rules, err := conn.GetRules(c.Table, c)
		must.NoError(t, err)
		out = append(out, fmt.Sprintf("rules %d %s %s %d", c.Table.Family, c.Table.Name, c.Name, len(rules)))
	}
	tables, err := conn.ListTables()
	must.NoError(t, err)
	for _, table := range tables {
		out = append(out, fmt.Sprintf("table %d %s", table.Family, table.Name))
	}
	slices.Sort(out)
	return out
}

// files returns what is written down at the host.
func (h *testHost) files(t *testing.T) []string {
	t.Helper()
	entries, err := os.ReadDir(h.dir)
	if !os.IsNotExist(err) {
		must.NoError(t, err)
	}
	var names []string
	for _, e := range entries {
		names = append(names, e.Name())
	}
	return names
}

func testLogger(t *testing.T) hclog.Logger { return testlog.HCLogger(t) }
