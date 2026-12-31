// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

//go:build linux

package hostnet

import (
	"context"
	"errors"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/bacanoo-io/norca/norca/drivers/vm/virt"
	"github.com/containernetworking/plugins/pkg/ns"
	"github.com/vishvananda/netlink"
	"golang.org/x/sys/unix"
)

// untilUp is much more than the kernel needs, also on a host with a lot to do.
const untilUp = 30 * time.Second

// setting is a file below /proc/sys/net.
type setting struct{ name, value string }

// translatedSettings are the settings of the whole network of an allocation that a card
// needs. They are put back. Both happen in this order: when ip_forward changes, the
// kernel sets accept_redirects too, to 1 if it is turned off.
var translatedSettings = []setting{
	{"ipv4/ip_forward", "1"},
	{"ipv4/conf/all/accept_redirects", "0"},
	// The way to the own address of the allocation leads back where it came from. That
	// is no mistake of the guest. Without this the kernel makes redirects. On Linux 6.1
	// they get lost on the way out, but by no rule of ours, so nothing promises that.
	// Likely the address translation of the kernel drops them.
	{"ipv4/conf/all/send_redirects", "0"},
}

// directSettings are the same for a guest in a network of the operator. The namespace
// must not be a router there. The others belong to the module br_netfilter, which can
// hand the frames of a bridge to the rules for the namespace itself, as if it forwarded
// them.
var directSettings = []setting{
	{"ipv4/ip_forward", "0"},
	{"ipv4/conf/all/accept_redirects", "0"},
	{"bridge/bridge-nf-call-iptables", "0"},
	{"bridge/bridge-nf-call-ip6tables", "0"},
	{"bridge/bridge-nf-call-arptables", "0"},
}

// netfilterOfBridges begins the names that are there only with br_netfilter. Its default
// is to hand the frames over.
const (
	netfilterOfBridges = "bridge/"
	netfilterDefault   = "1"
)

func (k *card) settings() []setting {
	if k.direct {
		return directSettings
	}
	return translatedSettings
}

// guestSettings are those of vm0. They go with it. The namespace takes them from the
// host when it is made, so nothing is certain about them.
var guestSettings = []setting{
	{"ipv4/conf/" + guestInterface + "/send_redirects", "0"},
	{"ipv4/conf/" + guestInterface + "/accept_redirects", "0"},
	{"ipv4/conf/" + guestInterface + "/accept_source_route", "0"}, // it would lead past a policy
	{"ipv6/conf/" + guestInterface + "/disable_ipv6", "1"},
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
	if strings.HasPrefix(name, netfilterOfBridges) {
		if _, err := os.Stat(n.setting(name)); errors.Is(err, os.ErrNotExist) {
			return nil
		}
	}
	return os.WriteFile(n.setting(name), []byte(value), 0o644)
}

func (k *card) readSettings() (map[string]string, error) {
	out := map[string]string{}
	for _, s := range k.settings() {
		data, err := os.ReadFile(k.setting(s.name))
		if errors.Is(err, os.ErrNotExist) && strings.HasPrefix(s.name, netfilterOfBridges) {
			out[s.name] = netfilterDefault // the module can come at any time
			continue
		}
		if err != nil {
			return nil, err
		}
		out[s.name] = strings.TrimSpace(string(data))
	}
	return out, nil
}

func (n *Network) restoreSettings(before map[string]string) error {
	for _, s := range slices.Concat(translatedSettings, directSettings) {
		if value, ok := before[s.name]; ok {
			if err := n.setSetting(s.name, value); err != nil {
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
		for _, s := range slices.Concat(guestSettings, k.settings()) {
			if err := k.setSetting(s.name, s.value); err != nil {
				return err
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
		if !k.direct {
			pair.PeerHardwareAddr = gatewayMAC[:]
		}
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

// waitUntilUp waits for the kernel. It lets frames through the pair, and through the port
// that vm0 is in a bridge, only a moment after somebody set them up. It does that in the
// background, and what comes before that gets lost. Then it says that they are up. The
// tap has to wait for the hypervisor, which opens it.
func (k *card) waitUntilUp(ctx context.Context) error {
	late := time.After(untilUp)
	isUp := func(name string) func(h *netlink.Handle) error {
		return func(h *netlink.Handle) error {
			for {
				link, err := h.LinkByName(name)
				if err != nil {
					return err
				}
				if link.Attrs().OperState == netlink.OperUp {
					return nil
				}
				select {
				case <-ctx.Done():
					return ctx.Err()
				case <-late:
					return fmt.Errorf("the interface %s does not come up", name)
				case <-time.After(time.Millisecond):
				}
			}
		}
	}
	if err := k.outside(isUp(k.pair)); err != nil {
		return err
	}
	return k.inside(isUp(guestInterface))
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

// isRedirected returns an error if the frames that come in at an interface do not all go
// to the other one.
func isRedirected(h *netlink.Handle, from, to netlink.Link) error {
	filters, err := h.FilterList(from, netlink.HANDLE_MIN_INGRESS)
	if err != nil {
		return fmt.Errorf("failed to list the filters of %s: %w", from.Attrs().Name, err)
	}
	if len(filters) == 1 { // another one could take frames before it
		if all, ok := filters[0].(*netlink.MatchAll); ok && len(all.Actions) == 1 {
			action, ok := all.Actions[0].(*netlink.MirredAction)
			if ok && action.MirredAction == netlink.TCA_EGRESS_REDIR && action.Ifindex == to.Attrs().Index {
				return nil
			}
		}
	}
	return fmt.Errorf("%w: the frames of %s are not redirected to %s", virt.ErrCardGone, from.Attrs().Name, to.Attrs().Name)
}

// isThere returns virt.ErrCardGone if the card is not connected any more. The network of the
// allocation can be a new one with the same path, so the ends of the pair have to know
// each other. Without the redirects the guest is cut off, although all interfaces are
// there.
func (k *card) isThere() error {
	var pair, inside netlink.Link
	err := k.outside(func(h *netlink.Handle) error {
		tap, err := h.LinkByName(k.tap)
		if err != nil {
			return err
		}
		if pair, err = h.LinkByName(k.pair); err != nil {
			return err
		}
		return errors.Join(isRedirected(h, tap, pair), isRedirected(h, pair, tap))
	})
	if err == nil {
		err = k.inside(func(h *netlink.Handle) (err error) {
			inside, err = h.LinkByName(guestInterface)
			return err
		})
	}
	switch {
	case errors.Is(err, virt.ErrCardGone):
		return err
	case isNotFound(err):
		return fmt.Errorf("%w: %w", virt.ErrCardGone, err)
	case err != nil:
		return fmt.Errorf("failed to look at the card: %w", err)
	}
	if pair.Attrs().ParentIndex != inside.Attrs().Index || inside.Attrs().ParentIndex != pair.Attrs().Index {
		return fmt.Errorf("%w: %s and %s are not connected to each other", virt.ErrCardGone, k.pair, guestInterface)
	}
	return nil
}
