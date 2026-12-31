// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package virttest

import (
	"cmp"
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"maps"
	"net/netip"
	"reflect"
	"slices"
	"sync"

	"github.com/bacanoo-io/norca/norca/drivers/vm/virt"
)

var _ virt.HostNetwork = (*Network)(nil)

// Network is a host network in memory. It keeps its cards by the ID of the VM
// and the name of the card, so it can be asked again without the connection. A
// card in a network with another name is a new one.
type Network struct {
	*faults

	mu    sync.Mutex
	made  int
	cards map[cardKey]virt.Connection
	ended map[cardKey]bool // the network of the card is gone
	ends  map[string]int   // how often a network with this name went away
}

type cardKey struct {
	id   virt.VMID
	name string
}

// NewNetwork returns a host network that can do everything.
func NewNetwork() *Network {
	return &Network{
		faults: newFaults(reflect.TypeFor[virt.HostNetwork]()),
		cards:  map[cardKey]virt.Connection{},
		ended:  map[cardKey]bool{},
		ends:   map[string]int{},
	}
}

// Connections returns the cards that are connected now, in the order of their
// VMs and names.
func (n *Network) Connections() []virt.Connection {
	n.mu.Lock()
	defer n.mu.Unlock()
	var all []virt.Connection
	for _, c := range n.cards {
		all = append(all, c)
	}
	slices.SortFunc(all, func(a, b virt.Connection) int {
		return cmp.Or(cmp.Compare(a.Config.ID, b.Config.ID), cmp.Compare(a.Config.Name, b.Config.Name))
	})
	return all
}

// EndNetwork takes the network of an allocation away, while its cards are still
// connected. A network that Connect gets later is a new one, also with this name.
func (n *Network) EndNetwork(network string) {
	n.mu.Lock()
	defer n.mu.Unlock()
	n.ends[network]++
	for key, c := range n.cards {
		if c.Config.Network == network {
			n.ended[key] = true
		}
	}
}

func (n *Network) Cards(ctx context.Context) ([]virt.KnownCard, error) {
	return answer(ctx, n.faults, "Cards", func() ([]virt.KnownCard, error) {
		n.mu.Lock()
		defer n.mu.Unlock()
		var all []virt.KnownCard
		for key, c := range n.cards {
			all = append(all, virt.KnownCard{ID: key.id, Name: key.name, Network: c.Config.Network, Counts: !n.ended[key]})
		}
		return all, nil
	})
}

func (n *Network) Check(ctx context.Context) (map[string]bool, error) {
	return answer(ctx, n.faults, "Check", func() (map[string]bool, error) {
		return map[string]bool{string(virt.CardTranslated): true, string(virt.CardDirect): true}, nil
	})
}

func (n *Network) Connect(ctx context.Context, c *virt.CardConfig) (*virt.Connection, error) {
	return answer(ctx, n.faults, "Connect", func() (*virt.Connection, error) {
		n.mu.Lock()
		defer n.mu.Unlock()
		if c.ID == "" || c.Name == "" {
			return nil, errors.New("a card needs the ID of its VM and a name")
		}
		key := cardKey{c.ID, c.Name}
		conn, ok := n.cards[key]
		if !ok || n.ended[key] || conn.Config.Network != c.Network {
			delete(n.ended, key)
			n.made++
			conn = virt.Connection{}
			conn.Card = virt.Card{Name: c.Name, Device: fmt.Sprintf("card%d", n.made), MTU: 1500}
			network := fmt.Sprintf("%s, %d before it", c.Network, n.ends[c.Network])
			conn.Restore = map[string]string{"network": network}
			if c.Mode == virt.CardDirect {
				conn.Restore["mac"] = pluginMAC(c, network)
				conn.IPv6, conn.IPv6Gateway = IPv6Of(c)
			}
		}
		conn.Card.MAC = c.MAC
		if mac, ok := conn.Restore["mac"]; ok {
			conn.Card.MAC = mac
		}
		conn.Config = *c
		n.cards[key] = conn
		return &conn, nil
	})
}

// IPv6Of returns the IPv6 addresses that this network gives to a card with CardDirect,
// and their gateway.
func IPv6Of(c *virt.CardConfig) ([]netip.Prefix, netip.Addr) {
	if c.Mode != virt.CardDirect {
		return nil, netip.Addr{}
	}
	sum := sha256.Sum256([]byte(c.Network))
	addr := func(first, last byte) netip.Addr {
		return netip.AddrFrom16([16]byte{0: 0xfd, 1: first, 2: sum[0], 3: sum[1], 15: last})
	}
	return []netip.Prefix{netip.PrefixFrom(addr(0, 2), 64), netip.PrefixFrom(addr(1, 2), 128)}, addr(0, 1)
}

// pluginMAC is the MAC that the network of an operator gave to the allocation.
func pluginMAC(c *virt.CardConfig, network string) string {
	sum := sha256.Sum256([]byte(string(c.ID) + "/" + c.Name + "/" + network))
	return fmt.Sprintf("0a:%x:%x:%x:%x:%x", sum[0:1], sum[1:2], sum[2:3], sum[3:4], sum[4:5])
}

func (n *Network) Resume(ctx context.Context, c *virt.Connection) error {
	return n.do(ctx, "Resume", func() error {
		n.mu.Lock()
		defer n.mu.Unlock()
		key := cardKey{c.Config.ID, c.Config.Name}
		if _, ok := n.cards[key]; !ok || n.ended[key] {
			return fmt.Errorf("%w, %s of the VM %s", virt.ErrCardGone, key.name, key.id)
		}
		return nil
	})
}

func (n *Network) Disconnect(ctx context.Context, c *virt.Connection) error {
	return n.do(ctx, "Disconnect", func() error {
		n.mu.Lock()
		defer n.mu.Unlock()
		if c.Config.ID == "" {
			return errors.New("a connection needs the ID of its VM")
		}
		maps.DeleteFunc(n.cards, func(key cardKey, _ virt.Connection) bool {
			return key.id == c.Config.ID && (key.name == c.Config.Name || c.Config.Name == "")
		})
		return nil
	})
}
