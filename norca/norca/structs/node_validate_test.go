// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package structs

import (
	"net"
	"testing"

	"github.com/shoenig/test/must"

	"github.com/bacanoo-io/norca/norca/ci"
)

// validateTestNode is a node as a client reports it.
func validateTestNode() *Node {
	return &Node{
		ID: "node",
		NodeResources: &NodeResources{
			Networks: Networks{{Mode: "host", Device: "eth0", IP: "192.168.0.100", CIDR: "192.168.0.100/32", MBits: 1000}, {Mode: "bridge"}},
			NodeNetworks: []*NodeNetworkResource{
				{Mode: "host", Device: "eth0", Addresses: []NodeNetworkAddress{{Alias: "default", Address: "192.168.0.100"}}},
				{Mode: "bridge", Device: "norca"},
			},
			Devices: []*NodeDeviceResource{{Vendor: "nvidia", Type: "gpu", Name: "1080ti",
				Instances: []*NodeDevice{{ID: "1", Healthy: true}}}},
		},
	}
}

func TestNode_ValidateResources(t *testing.T) {
	ci.Parallel(t)

	cases := []struct {
		name   string
		change func(n *Node)
		want   string
	}{
		{"as a client reports it", func(*Node) {}, ""},
		{"IPv6", func(n *Node) { n.NodeResources.Networks[0].CIDR = "2001:db8::1/128" }, ""},
		{"no resources", func(n *Node) { n.NodeResources = nil }, ""},
		{"no network", func(n *Node) { n.NodeResources.Networks, n.NodeResources.NodeNetworks = nil, nil }, ""},
		{"nil device", func(n *Node) { n.NodeResources.Devices = []*NodeDeviceResource{nil} }, "NodeResources.Devices[0]"},
		{"nil device instance", func(n *Node) { n.NodeResources.Devices[0].Instances[0] = nil }, "NodeResources.Devices[0].Instances[0]"},
		{"nil network", func(n *Node) { n.NodeResources.Networks[1] = nil }, "NodeResources.Networks[1]"},
		{"nil node network", func(n *Node) { n.NodeResources.NodeNetworks[1] = nil }, "NodeResources.NodeNetworks[1]"},
		{"nil network of the old form", func(n *Node) { n.Reserved = &Resources{Networks: Networks{nil}} }, "Reserved.Networks[0]"},
		{"nil driver", func(n *Node) { n.Drivers = map[string]*DriverInfo{"docker": nil} }, `Drivers["docker"]`},
		{"host network without an address", func(n *Node) { n.NodeResources.NodeNetworks[0].Addresses = nil }, `host network of device "eth0" has no address`},
		{"no address in the old form", func(n *Node) {
			n.NodeResources.NodeNetworks, n.NodeResources.Networks[0].IP = nil, ""
		}, ""},
		{"all addresses", func(n *Node) { n.NodeResources.Networks[0].CIDR = "0.0.0.0/0" }, "is not a single address"},
		{"an IPv6 network", func(n *Node) { n.NodeResources.Networks[0].CIDR = "2001:db8::/64" }, "is not a single address"},
		{"a network of the old form", func(n *Node) {
			n.Resources = &Resources{Networks: Networks{{Device: "eth0", CIDR: "10.0.0.0/8"}}}
		}, "is not a single address"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			node := validateTestNode()
			tc.change(node)
			err := node.ValidateResources()
			if tc.want == "" {
				must.NoError(t, err)
				return
			}
			must.ErrorContains(t, err, tc.want)
		})
	}
}

// A node that is stored with such resources ends neither the plan applier nor
// a scheduler.
func TestNode_UnusableResources_Read(t *testing.T) {
	ci.Parallel(t)

	node := validateTestNode()
	node.NodeResources.Devices = append(node.NodeResources.Devices, nil, &NodeDeviceResource{Instances: []*NodeDevice{nil}})
	node.NodeResources.Networks = append(node.NodeResources.Networks, nil)
	node.NodeResources.NodeNetworks = append([]*NodeNetworkResource{nil, {Mode: "host", Device: "eth9"}}, node.NodeResources.NodeNetworks...)

	node.Canonicalize()
	must.Len(t, 2, node.NodeResources.Devices)
	must.MapLen(t, 2, NewDeviceAccounter(node).Devices)

	idx := NewNetworkIndex()
	defer idx.Release()
	must.NoError(t, idx.SetNode(node))
	must.Len(t, 1, idx.TaskNetworks)

	ask := &NetworkResource{Mode: "host", DynamicPorts: []Port{{Label: "http"}}}
	out := AllocatedPortsToNetworkResouce(ask, AllocatedPorts{{Label: "http", Value: 25000}}, node.NodeResources)
	must.Eq(t, "192.168.0.100", out.IP)

	// The node networks that are made of the old form have no address when
	// the old form has none.
	node.NodeResources.NodeNetworks, node.NodeResources.Networks[0].IP = nil, ""
	node.Canonicalize()
	must.SliceEmpty(t, node.NodeResources.NodeNetworks[0].Addresses)
	out = AllocatedPortsToNetworkResouce(ask, AllocatedPorts{{Label: "http", Value: 25000}}, node.NodeResources)
	must.Eq(t, "", out.IP)

	node.NodeResources.NodeNetworks, node.NodeResources.Networks[0].IP = nil, "192.168.0.100"
	out = AllocatedPortsToNetworkResouce(ask, AllocatedPorts{{Label: "http", Value: 25000}}, node.NodeResources)
	must.Eq(t, "192.168.0.100", out.IP)
}

func TestNetworkIndex_yieldIP_Ends(t *testing.T) {
	ci.Parallel(t)

	cases := []struct {
		cidr  string
		count int
	}{
		{"192.168.0.100/32", 1},
		{"192.168.0.100/30", 4},
		{"255.255.255.252/30", 4}, // the address after the last one is 0.0.0.0
		{"0.0.0.0/0", maxNetworkAddresses},
		{"2001:db8::/64", maxNetworkAddresses},
	}
	for _, tc := range cases {
		t.Run(tc.cidr, func(t *testing.T) {
			idx := &NetworkIndex{TaskNetworks: []*NetworkResource{{Device: "eth0", CIDR: tc.cidr}}}
			count := 0
			idx.yieldIP(func(*NetworkResource, net.IP) bool {
				count++
				return count > maxNetworkAddresses // so a failure ends too
			})
			must.Eq(t, tc.count, count)
		})
	}
}
