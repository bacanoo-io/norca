// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

//go:build linux

// Package hostnet connects the cards of VMs to the networks of their allocations, on
// Linux.
//
// The hypervisor opens a tap, and it can do so only at the host. So the tap stays
// there, and its frames go through a pair of interfaces into the network namespace of
// the allocation, and back:
//
//	guest -- tap nt<sum> == redirect == nv<sum> | vm0 -- namespace -- eth0 -- node
//	                       (host)               |
//
// The redirect (tc, mirred) takes each frame before the host looks at it. A bridge
// would not do: the host can run its own rules and its address translation on the
// frames in a bridge, and a guest could pass by the rules of its namespace.
//
// In the namespace the guest always has the same private address, and a gateway with
// the same address and MAC on every host, so that it notices nothing when it moves.
// The namespace translates between this address and the one of the allocation, and all
// ports of the allocation lead to the guest. It checks who the guest says it is, and
// forwards nothing else.
//
// In a network of the operator ("cni/<name>") the guest has the address of the
// allocation itself. There a bridge in the namespace joins vm0 and eth0, see direct.go.
package hostnet

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"net"
	"net/netip"
	"slices"

	"github.com/bacanoo-io/norca/norca/drivers/vm/virt"
	"github.com/containernetworking/plugins/pkg/ns"
	"github.com/hashicorp/go-hclog"
	"github.com/vishvananda/netlink"
	"golang.org/x/sys/unix"
)

// guestInterface is the end of the pair in the namespace. Network policies know it by
// this name.
const guestInterface = "vm0"

var (
	guestAddr   = netip.MustParsePrefix("192.0.0.2/29") // RFC 7335: no real network has it
	gatewayAddr = netip.MustParsePrefix("192.0.0.1/29")
	gatewayMAC  = mac{2, 0, 0, 0, 0, 1}
)

// errTaken says that another card has the namespace.
var errTaken = errors.New("the network of the allocation has an interface " + guestInterface + " that belongs to another card")

var _ virt.HostNetwork = (*Network)(nil)

// Network connects the cards of the VMs of this host.
type Network struct {
	log     hclog.Logger
	records records

	turn    chan struct{}      // held by the one call that changes something
	servers map[string]*server // of the cards that are served, by the name of the tap

	host ns.NetNS // nil is the network of this process
	proc string   // where /proc is
	sys  string   // and /sys
	lib  string   // and /lib/modules

	now func() (uint32, error) // in seconds since the start of the host
}

// New returns the network of this host. dir is a directory for what Connect writes
// down about a network before it changes it. Nothing else can be in it. It has to
// outlive this process, but not a restart of the host.
func New(log hclog.Logger, dir string) *Network {
	return &Network{
		log:     log.Named("network"),
		records: records{dir},
		turn:    make(chan struct{}, 1),
		servers: map[string]*server{},
		proc:    "/proc",
		sys:     "/sys",
		lib:     "/lib/modules",
		now:     secondsSinceStart,
	}
}

// do calls f when it is its turn, and returns with ctx at the latest. The kernel cannot
// be interrupted, so f then goes on until it looks at ctx itself. The next call waits
// for it, so nothing comes late. If f ends well and the caller did not wait for that,
// undo is called, unless it is nil.
func (n *Network) do(ctx context.Context, f func() error, undo func()) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	select {
	case n.turn <- struct{}{}:
	case <-ctx.Done():
		return ctx.Err()
	}
	result := make(chan error) // without room, so f knows if the caller got it
	go func() {
		defer func() { <-n.turn }()
		err := f()
		select {
		case result <- err:
		case <-ctx.Done():
			if err == nil && undo != nil {
				undo()
			}
		}
	}()
	select {
	case err := <-result:
		return err
	case <-ctx.Done():
		return ctx.Err()
	}
}

// Connect connects a card. What an earlier try left behind is taken away first, so
// it does not matter where that one ended. If it fails, nothing is left. If ctx ends,
// that is so before the next call begins.
func (n *Network) Connect(ctx context.Context, c *virt.CardConfig) (*virt.Connection, error) {
	config := *c // the caller can change it when it gave up, and f still runs
	c = &config
	var conn *virt.Connection
	err := n.do(ctx, func() error {
		k, err := n.newCard(c)
		if err != nil {
			return err
		}
		defer k.network.Close()
		if err := n.disconnect(c.ID, c.Name, c.Network, nil); err != nil {
			return fmt.Errorf("failed to take away what is left of an earlier card: %w", err)
		}
		if err := k.connect(ctx); err != nil {
			return errors.Join(err, n.disconnectOwn(c.ID, c.Name, c.Network, nil))
		}
		restore, err := k.rec.restore()
		if err != nil {
			return errors.Join(err, n.disconnectOwn(c.ID, c.Name, c.Network, nil))
		}
		conn = &virt.Connection{Card: k.card(), Config: *c, IPv6: k.lan.own6, IPv6Gateway: k.lan.gateway6, Restore: restore}
		return nil
	}, func() {
		if err := n.disconnectOwn(c.ID, c.Name, c.Network, nil); err != nil {
			n.log.Warn("failed to take away a card that nobody waited for", "vm", c.ID, "error", err)
		}
	})
	if err != nil {
		return nil, err
	}
	return conn, nil
}

// Resume answers the DHCP requests of a guest again, and writes the rules of its
// network anew, in one step, so that they are those of this version. Open connections
// go on.
func (n *Network) Resume(ctx context.Context, c *virt.Connection) error {
	card, config := c.Card, c.Config
	config.MAC = card.MAC // the one that the guest has
	return n.do(ctx, func() error {
		k, err := n.newCard(&config)
		if isNoNetwork(err) || isNotFound(err) {
			return fmt.Errorf("%w: %w", virt.ErrCardGone, err)
		}
		if err != nil {
			return err
		}
		defer k.network.Close()
		k.mtu = card.MTU
		if err := k.isThere(); err != nil {
			return err
		}
		if !k.direct {
			return errors.Join(k.addRules(), k.serve())
		}
		if err := k.isJoined(); err != nil {
			return err
		}
		// The interface does not say any more what it was.
		rec, err := copyOf(c)
		if err != nil {
			return err
		}
		if rec.Interface == nil {
			return errors.New("the connection does not say how the interface of the allocation was")
		}
		if err := k.takeOver(rec.Interface); err != nil {
			return err
		}
		// The module br_netfilter can have come meanwhile.
		return errors.Join(k.addRules(), k.changeSettings(), k.serve())
	}, nil)
}

// Disconnect takes a card away, or all cards of a VM.
func (n *Network) Disconnect(ctx context.Context, c *virt.Connection) error {
	id, card, network := c.Config.ID, c.Config.Name, c.Config.Network
	if id == "" {
		return errors.New("a connection needs the ID of its VM")
	}
	return n.do(ctx, func() error {
		if card != "" {
			return n.disconnectOwn(id, card, network, c)
		}
		recs, damaged, err := n.records.all(id)
		if err != nil {
			return err
		}
		n.warnOf(damaged)
		var errs []error
		for _, rec := range recs {
			errs = append(errs, n.disconnectOwn(id, rec.Card, rec.Network, nil))
		}
		return errors.Join(errs...)
	}, nil)
}

// Cards returns the cards that have a record. A record that nobody can read, or whose
// network nobody can look at, is only named in the log and does not hide the others.
func (n *Network) Cards(ctx context.Context) ([]virt.KnownCard, error) {
	var cards []virt.KnownCard
	err := n.do(ctx, func() error {
		recs, damaged, err := n.records.list()
		if err != nil {
			return err
		}
		n.warnOf(damaged)
		for _, rec := range recs {
			counts, err := n.counts(rec)
			if err != nil {
				n.log.Warn("cannot look at the network of a card", "vm", rec.ID, "card", rec.Card, "error", err)
				continue
			}
			cards = append(cards, virt.KnownCard{ID: rec.ID, Name: rec.Card, Network: rec.Network, Counts: counts})
		}
		return nil
	}, nil)
	if err != nil {
		return nil, err
	}
	return cards, nil
}

func (n *Network) warnOf(damaged []error) {
	for _, err := range damaged {
		n.log.Warn("cannot tell to which VM a card belongs", "error", err)
	}
}

// disconnectOwn is disconnect for a caller to whom it is all the same if somebody else
// has the names of the card or its network. Then this card has nothing there.
func (n *Network) disconnectOwn(id virt.VMID, card, network string, conn *virt.Connection) error {
	err := n.disconnect(id, card, network, conn)
	if errors.Is(err, errForeign) || errors.Is(err, errTaken) {
		return nil
	}
	return err
}

// step is a part of a way that an end of this process can cut into two.
type step struct {
	name string
	do   func() error
}

// card is a card while it is connected.
type card struct {
	*Network
	config  *virt.CardConfig
	network ns.NetNS

	tap, pair string
	guest     mac
	addr      netip.Addr    // of the allocation
	lan       *guestNetwork // of the guest
	mtu       int
	rec       *record // of this Connect, nil before it is written

	// direct says that the guest takes over the interface of the allocation, and state
	// how that was before. guest and lan are known only when it was read.
	direct bool
	state  *linkState
}

// newCard checks what the card needs, and changes nothing. The caller closes its
// network.
func (n *Network) newCard(c *virt.CardConfig) (*card, error) {
	if c.ID == "" || c.Name == "" {
		return nil, errors.New("a card needs the ID of its VM and a name")
	}
	if c.Mode != virt.CardTranslated && c.Mode != virt.CardDirect {
		return nil, fmt.Errorf("a card cannot have the network mode %q", c.Mode)
	}
	if c.Interface == "" || c.Interface == guestInterface || c.Interface == bridgeInterface {
		return nil, fmt.Errorf("%q cannot be the interface of an allocation", c.Interface)
	}
	k := &card{Network: n, config: c, direct: c.Mode == virt.CardDirect}
	k.tap, k.pair = deviceNames(c.ID, c.Name)

	if !k.direct { // else it has the MAC of the interface
		hw, err := net.ParseMAC(c.MAC)
		if err != nil || len(hw) != len(k.guest) || hw[0]&1 != 0 || mac(hw) == (mac{}) || mac(hw) == gatewayMAC {
			return nil, fmt.Errorf("%q cannot be the MAC of a card", c.MAC)
		}
		k.guest = mac(hw)
		k.lan = &guestNetwork{addr: guestAddr, own: []netip.Addr{guestAddr.Addr()}, gateway: gatewayAddr.Addr()}
	}
	for _, a := range c.Addresses {
		if addr := a.Addr().Unmap(); addr.Is4() {
			k.addr = addr
			break
		}
	}
	if !k.addr.IsValid() {
		return nil, errors.New("the allocation has no IPv4 address")
	}

	network, err := ns.GetNS(c.Network)
	if err != nil {
		return nil, fmt.Errorf("failed to open the network of the allocation: %w", err)
	}
	k.network = network
	err = k.inside(func(h *netlink.Handle) error {
		link, err := h.LinkByName(c.Interface)
		if err != nil {
			return fmt.Errorf("failed to find %s in the network of the allocation: %w", c.Interface, err)
		}
		k.mtu = link.Attrs().MTU
		if k.direct {
			return checkDirect(link)
		}
		return nil
	})
	if err != nil {
		k.network.Close()
		return nil, err
	}
	return k, nil
}

func (k *card) card() virt.Card {
	return virt.Card{Name: k.config.Name, Device: k.tap, MAC: net.HardwareAddr(k.guest[:]).String(), MTU: k.mtu}
}

// steps returns the way to a card that works. The record comes first. The rules are
// there before a frame can pass, and the guest is reached last.
func (k *card) steps() []step {
	inside := []step{{"set up " + guestInterface, k.setUpInside}}
	if k.direct {
		inside = []step{
			{"free the interface of the allocation", k.freeInterface},
			{"join the guest to the network", k.joinInside},
		}
	}
	return slices.Concat([]step{
		{"write down how the network is", k.writeRecord},
		{"make the tap", k.addTap},
		{"make the pair of interfaces", k.addPair},
		{"join the tap and the pair", k.redirect},
		{"write the rules of the network", k.addRules},
		{"change the settings of the network", k.changeSettings},
	}, inside, []step{
		{"answer DHCP", k.serve},
		{"set up the interfaces of the host", k.setUpOutside},
	})
}

func (k *card) connect(ctx context.Context) error {
	for _, s := range k.steps() {
		if err := ctx.Err(); err != nil {
			return err
		}
		if err := s.do(); err != nil {
			return fmt.Errorf("failed to %s: %w", s.name, err)
		}
	}
	if err := k.waitUntilUp(ctx); err != nil {
		return err
	}
	return ctx.Err() // nobody takes the card any more
}

// disconnectSteps returns the way back. The guest is cut off first, and the record goes
// last. network is where to look if there is no record.
func (n *Network) disconnectSteps(id virt.VMID, card, network string, rec *record) []step {
	tap, pair := deviceNames(id, card)
	if rec != nil {
		network = rec.Network
	}
	// Each step also works if it was done already.
	return slices.Concat([]step{
		{"end the answers to DHCP", func() error {
			if s, ok := n.servers[tap]; ok {
				s.close() // it also keeps the namespace
				delete(n.servers, tap)
			}
			return nil
		}},
		{"remove the interfaces", func() error { return n.removeLinks(pair, tap) }},
	}, n.putBackSteps(id, card, network, rec), []step{
		{"remove the record", func() error { return n.records.remove(id, card) }},
	})
}

// disconnect takes away what is there of a card. conn can be nil. It is only for a record
// that is damaged or gone.
func (n *Network) disconnect(id virt.VMID, card, network string, conn *virt.Connection) error {
	rec, err := n.records.read(id, card)
	if errors.Is(err, errForeign) {
		return err
	}
	if err == nil && rec == nil {
		left, lookErr := n.isLeft(id, card, network)
		if lookErr != nil {
			return fmt.Errorf("failed to look for what is left of a card: %w", lookErr)
		}
		if left {
			err = errNoRecord
		}
	}
	if err != nil && conn != nil {
		n.log.Warn("cannot read the record of a card, its connection can have a copy", "vm", id, "error", err)
		rec, err = copyOf(conn)
	}
	if err != nil {
		// The names are known without it. Only what the card changed in the network of the
		// allocation stays as it is.
		n.log.Warn("the network of an allocation does not get back its address and its settings", "vm", id, "error", err)
	}
	var taken error
	for _, s := range n.disconnectSteps(id, card, network, rec) {
		err := s.do()
		if errors.Is(err, errTaken) {
			taken = err // so there is nothing to put back
			continue
		}
		if err != nil {
			return fmt.Errorf("failed to %s: %w", s.name, err)
		}
	}
	return taken
}

// isLeft says if there is something of a card, at the host or in the network of its
// allocation. The record goes last, so without a record there is nothing, or somebody
// removed the record.
func (n *Network) isLeft(id virt.VMID, card, network string) (left bool, err error) {
	tap, pair := deviceNames(id, card)
	err = n.outside(func(h *netlink.Handle) error {
		for _, name := range []string{tap, pair} {
			_, err := h.LinkByName(name)
			if err == nil {
				left = true
			} else if !isNotFound(err) {
				return err
			}
		}
		return nil
	})
	if err != nil || left || network == "" {
		return left, err
	}
	netNS, err := openNetwork(network)
	if netNS == nil || err != nil {
		return false, err
	}
	defer netNS.Close()
	own := ownMAC(id, card)
	err = inNetwork(netNS, func(h *netlink.Handle) error {
		links, err := h.LinkList()
		left = slices.ContainsFunc(links, func(link netlink.Link) bool {
			return slices.Equal(link.Attrs().HardwareAddr, own[:])
		})
		if errors.Is(err, netlink.ErrDumpInterrupted) {
			return nil // something else changed meanwhile, the list is there
		}
		return err
	})
	return left, err
}

// inPlace calls f in the network of a card that is gone. It does not call it if that
// network is not there any more, or if it is another one with the same path.
func (n *Network) inPlace(network string, rec *record, f func(network ns.NetNS, h *netlink.Handle) error) error {
	if network == "" {
		return nil
	}
	netNS, err := openNetwork(network)
	if netNS == nil || err != nil {
		return err
	}
	defer netNS.Close()
	if rec != nil {
		if same, err := n.isAt(rec.Where, netNS); !same || err != nil {
			return err
		}
	}
	return inNetwork(netNS, func(h *netlink.Handle) error {
		// The one of this card is gone by now.
		_, err := h.LinkByName(guestInterface)
		if err == nil {
			return errTaken
		}
		if !isNotFound(err) {
			return err
		}
		return f(netNS, h)
	})
}

// openNetwork opens the network with this path. It is nil if there is none any more.
func openNetwork(path string) (ns.NetNS, error) {
	network, err := ns.GetNS(path)
	if isNoNetwork(err) {
		return nil, nil
	}
	return network, err
}

// isNoNetwork says if ns.GetNS found no network with this path, and not only failed to
// look.
func isNoNetwork(err error) bool {
	var gone ns.NSPathNotExistErr
	var other ns.NSPathNotNSErr // the file stays for a moment longer than the network
	return errors.As(err, &gone) || errors.As(err, &other) || errors.Is(err, fs.ErrNotExist)
}

// counts says if the network of a record is still the one in which it was made.
func (n *Network) counts(rec *record) (bool, error) {
	network, err := openNetwork(rec.Network)
	if network == nil || err != nil {
		return false, err
	}
	defer network.Close()
	return n.isAt(rec.Where, network)
}

func (n *Network) isAt(p place, network ns.NetNS) (same bool, err error) {
	err = inNetwork(network, func(*netlink.Handle) error {
		where, err := n.place()
		same = where == p
		return err
	})
	return same && err == nil, err
}

// place returns the network namespace of this thread.
func (n *Network) place() (place, error) {
	boot, err := n.bootID()
	if err != nil {
		return place{}, err
	}
	cookie, err := networkCookie()
	return place{Boot: boot, Cookie: cookie}, err
}

// networkCookie returns the number of the network namespace of this thread, which no
// other one gets until the host starts again.
func networkCookie() (uint64, error) {
	fd, err := unix.Socket(unix.AF_UNIX, unix.SOCK_DGRAM|unix.SOCK_CLOEXEC, 0)
	if err != nil {
		return 0, err
	}
	defer unix.Close(fd)
	cookie, err := unix.GetsockoptUint64(fd, unix.SOL_SOCKET, unix.SO_NETNS_COOKIE)
	if err != nil {
		return 0, fmt.Errorf("the kernel does not number its network namespaces, Linux 5.14 does: %w", err)
	}
	return cookie, nil
}

func (k *card) writeRecord() error {
	return k.inside(func(h *netlink.Handle) error {
		where, err := k.place()
		if err != nil {
			return err
		}
		before, err := k.readSettings()
		if err != nil {
			return err
		}
		if k.direct {
			if err := k.readInterface(h); err != nil {
				return err
			}
		}
		k.rec = &record{ID: k.config.ID, Card: k.config.Name, Network: k.config.Network,
			Where: where, Before: before, Interface: k.state}
		return k.records.write(k.rec)
	})
}
