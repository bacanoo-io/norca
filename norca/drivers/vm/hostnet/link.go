// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

//go:build linux

package hostnet

import (
	"errors"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"strings"

	"github.com/containernetworking/plugins/pkg/ns"
	"github.com/vishvananda/netlink"
	"golang.org/x/sys/unix"
)

// changedSettings are the settings of the whole network of an allocation that a card
// needs, below /proc/sys/net. They are put back.
var changedSettings = map[string]string{
	"ipv4/ip_forward": "1",
	// The way to the own address of the allocation leads back where it came from. That
	// is no mistake of the guest.
	"ipv4/conf/all/send_redirects": "0",
}

// guestSettings are those of vm0. They go with it. The namespace takes them from the
// host when it is made, so nothing is certain about them.
var guestSettings = map[string]string{
	"ipv4/conf/" + guestInterface + "/send_redirects":      "0",
	"ipv4/conf/" + guestInterface + "/accept_redirects":    "0",
	"ipv4/conf/" + guestInterface + "/accept_source_route": "0", // it would lead past a policy
	"ipv6/conf/" + guestInterface + "/disable_ipv6":        "1",
}

// inNetwork calls f in a network namespace. All of f that is about a network has to be
// in the same goroutine.
func inNetwork(network ns.NetNS, f func(h *netlink.Handle) error) error {
	return network.Do(func(ns.NetNS) error { return withHandle(f) })
}

func withHandle(f func(h *netlink.Handle) error) error {
	h, err := netlink.NewHandle(unix.NETLINK_ROUTE)
	if err != nil {
		return err
	}
	defer h.Close()
	return f(h)
}

// inside calls f in the network of the allocation.
func (k *card) inside(f func(h *netlink.Handle) error) error { return inNetwork(k.network, f) }

// outside calls f in the network of the host.
func (n *Network) outside(f func(h *netlink.Handle) error) error {
	if n.host != nil {
		return inNetwork(n.host, f)
	}
	return withHandle(f)
}

func isNotFound(err error) bool {
	var notFound netlink.LinkNotFoundError
	return errors.As(err, &notFound) || errors.Is(err, unix.ENODEV)
}

func (n *Network) setting(name string) string { return filepath.Join(n.proc, "sys/net", name) }

func (n *Network) setSetting(name, value string) error {
	if strings.HasPrefix(name, "ipv6/") {
		if _, err := os.Stat(n.setting("ipv6")); errors.Is(err, os.ErrNotExist) {
			return nil // the kernel has no IPv6
		}
	}
	return os.WriteFile(n.setting(name), []byte(value), 0o644)
}

func (n *Network) readSettings() (map[string]string, error) {
	out := map[string]string{}
	for name := range changedSettings {
		data, err := os.ReadFile(n.setting(name))
		if err != nil {
			return nil, err
		}
		out[name] = strings.TrimSpace(string(data))
	}
	return out, nil
}

func (n *Network) restoreSettings(before map[string]string) error {
	for name := range changedSettings {
		if value, ok := before[name]; ok {
			if err := n.setSetting(name, value); err != nil {
				return err
			}
		}
	}
	return nil
}

func (n *Network) bootID() (string, error) {
	data, err := os.ReadFile(filepath.Join(n.proc, "sys/kernel/random/boot_id"))
	return strings.TrimSpace(string(data)), err
}

func (k *card) changeSettings() error {
	return k.inside(func(*netlink.Handle) error {
		for _, settings := range []map[string]string{guestSettings, changedSettings} {
			for name, value := range settings {
				if err := k.setSetting(name, value); err != nil {
					return err
				}
			}
		}
		return nil
	})
}

// addTap makes the interface that the hypervisor opens. It belongs to root and stays
// when nobody has it open. Its frames have a header for the work that the guest leaves
// to its card.
func (k *card) addTap() error {
	return k.outside(func(h *netlink.Handle) error {
		attrs := netlink.NewLinkAttrs()
		attrs.Name = k.tap
		err := h.LinkAdd(&netlink.Tuntap{LinkAttrs: attrs, Mode: netlink.TUNTAP_MODE_TAP,
			Flags: netlink.TUNTAP_NO_PI | netlink.TUNTAP_VNET_HDR | netlink.TUNTAP_TUN_EXCL})
		if err != nil {
			return err
		}
		link, err := h.LinkByName(k.tap)
		if err != nil {
			return err
		}
		if err := h.LinkSetMTU(link, k.mtu); err != nil {
			return err
		}
		return k.setSetting("ipv6/conf/"+k.tap+"/disable_ipv6", "1")
	})
}

// addPair makes the way into the namespace.
func (k *card) addPair() error {
	return k.outside(func(h *netlink.Handle) error {
		attrs := netlink.NewLinkAttrs()
		attrs.Name, attrs.MTU = k.pair, k.mtu
		pair := netlink.NewVeth(attrs)
		pair.PeerName, pair.PeerMTU = guestInterface, uint32(k.mtu)
		pair.PeerHardwareAddr = gatewayMAC[:]
		pair.PeerNamespace = netlink.NsFd(int(k.network.Fd()))
		if err := h.LinkAdd(pair); errors.Is(err, unix.EEXIST) {
			return errTaken
		} else if err != nil {
			return err
		}
		// With IPv6 the host would have an address here that a frame could reach.
		return k.setSetting("ipv6/conf/"+k.pair+"/disable_ipv6", "1")
	})
}

// redirect hands each frame that comes in at the tap or at the pair to the other one,
// before the host looks at it.
func (k *card) redirect() error {
	return k.outside(func(h *netlink.Handle) error {
		tap, err := h.LinkByName(k.tap)
		if err != nil {
			return err
		}
		pair, err := h.LinkByName(k.pair)
		if err != nil {
			return err
		}
		for _, way := range [][2]int{{tap.Attrs().Index, pair.Attrs().Index}, {pair.Attrs().Index, tap.Attrs().Index}} {
			err := h.QdiscAdd(&netlink.Clsact{QdiscAttrs: netlink.QdiscAttrs{
				LinkIndex: way[0],
				Handle:    netlink.MakeHandle(0xffff, 0),
				Parent:    netlink.HANDLE_CLSACT,
			}})
			if err != nil {
				return fmt.Errorf("clsact: %w", err)
			}
			err = h.FilterAdd(&netlink.MatchAll{
				FilterAttrs: netlink.FilterAttrs{
					LinkIndex: way[0],
					Parent:    netlink.HANDLE_MIN_INGRESS,
					Priority:  1,
					Protocol:  unix.ETH_P_ALL,
				},
				Actions: []netlink.Action{netlink.NewMirredAction(way[1])},
			})
			if err != nil {
				return fmt.Errorf("matchall with mirred: %w", err)
			}
		}
		return nil
	})
}

func (k *card) setUpInside() error {
	return k.inside(func(h *netlink.Handle) error {
		link, err := h.LinkByName(guestInterface)
		if err != nil {
			return err
		}
		addr := &netlink.Addr{IPNet: &net.IPNet{IP: gatewayAddr.Addr().AsSlice(),
			Mask: net.CIDRMask(gatewayAddr.Bits(), 32)}}
		if err := h.AddrAdd(link, addr); err != nil {
			return err
		}
		return h.LinkSetUp(link)
	})
}

func (k *card) setUpOutside() error {
	return k.outside(func(h *netlink.Handle) error {
		for _, name := range []string{k.pair, k.tap} {
			link, err := h.LinkByName(name)
			if err != nil {
				return err
			}
			if err := h.LinkSetUp(link); err != nil {
				return err
			}
		}
		return nil
	})
}

// removeLinks removes interfaces of the host. The other end of a pair and the redirects
// go with them, at once.
func (n *Network) removeLinks(names ...string) error {
	return n.outside(func(h *netlink.Handle) error {
		for _, name := range names {
			link, err := h.LinkByName(name)
			if err == nil {
				err = h.LinkDel(link)
			}
			if err != nil && !isNotFound(err) {
				return fmt.Errorf("%s: %w", name, err)
			}
		}
		return nil
	})
}

// isThere returns an error if the card is not connected any more. The network of the
// allocation can be a new one with the same path, so the ends of the pair have to know
// each other.
func (k *card) isThere() error {
	var pair, inside netlink.Link
	err := k.outside(func(h *netlink.Handle) (err error) {
		if _, err = h.LinkByName(k.tap); err != nil {
			return err
		}
		pair, err = h.LinkByName(k.pair)
		return err
	})
	if err == nil {
		err = k.inside(func(h *netlink.Handle) (err error) {
			inside, err = h.LinkByName(guestInterface)
			return err
		})
	}
	if err != nil {
		return fmt.Errorf("the card is gone: %w", err)
	}
	if pair.Attrs().ParentIndex != inside.Attrs().Index || inside.Attrs().ParentIndex != pair.Attrs().Index {
		return fmt.Errorf("the card is gone: %s and %s are not connected to each other", k.pair, guestInterface)
	}
	return nil
}
