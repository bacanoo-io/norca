// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package virttest

import (
	"cmp"
	"context"
	"fmt"
	"reflect"
	"slices"
	"sync"

	"github.com/bacanoo-io/norca/norca/drivers/vm/virt"
)

var _ virt.HostNetwork = (*Network)(nil)

// Network is a host network in memory.
type Network struct {
	*faults

	mu    sync.Mutex
	made  int
	cards map[cardKey]virt.Connection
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

func (n *Network) Check(ctx context.Context) (map[string]bool, error) {
	return answer(ctx, n.faults, "Check", func() (map[string]bool, error) {
		return map[string]bool{string(virt.CardTranslated): true, string(virt.CardDirect): true}, nil
	})
}

func (n *Network) Connect(ctx context.Context, c *virt.CardConfig) (*virt.Connection, error) {
	return answer(ctx, n.faults, "Connect", func() (*virt.Connection, error) {
		n.mu.Lock()
		defer n.mu.Unlock()
		key := cardKey{c.ID, c.Name}
		conn, ok := n.cards[key]
		if !ok {
			n.made++
			conn.Card = virt.Card{Name: c.Name, Device: fmt.Sprintf("card%d", n.made), MTU: 1500}
		}
		conn.Card.MAC = c.MAC
		conn.Config = *c
		n.cards[key] = conn
		return &conn, nil
	})
}

func (n *Network) Resume(ctx context.Context, c *virt.Connection) error {
	return n.do(ctx, "Resume", func() error {
		n.mu.Lock()
		defer n.mu.Unlock()
		if _, ok := n.cards[cardKey{c.Config.ID, c.Config.Name}]; !ok {
			return fmt.Errorf("the VM %s has no card %s", c.Config.ID, c.Config.Name)
		}
		return nil
	})
}

func (n *Network) Disconnect(ctx context.Context, c *virt.Connection) error {
	return n.do(ctx, "Disconnect", func() error {
		n.mu.Lock()
		defer n.mu.Unlock()
		delete(n.cards, cardKey{c.Config.ID, c.Config.Name})
		return nil
	})
}
