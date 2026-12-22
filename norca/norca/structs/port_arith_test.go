// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package structs

import (
	"fmt"
	"math/rand"
	"slices"
	"strings"
	"testing"

	"github.com/shoenig/test/must"

	"github.com/bacanoo-io/norca/norca/ci"
)

// TestParsePortRanges_Table: a comma separated list of ports and of ranges
// with both ends included. A port is a number from 1 to 65535.
func TestParsePortRanges_Table(t *testing.T) {
	ci.Parallel(t)

	cases := []struct {
		spec string
		want []uint64
		err  string
	}{
		{"", nil, ""},
		{"1", []uint64{1}, ""},
		{"65535", []uint64{65535}, ""},
		{"10,12-14,16", []uint64{10, 12, 13, 14, 16}, ""},
		{"16, 10 ,12-13", []uint64{10, 12, 13, 16}, ""}, // spaces around a part, any order
		{"5-7,6-8,7", []uint64{5, 6, 7, 8}, ""},         // each port once
		{"7-7", []uint64{7}, ""},                        // a range of one
		{"65534-65535", []uint64{65534, 65535}, ""},     // the limit
		{"0", nil, "must be > 0"},
		{"0-2", nil, "must be > 0"},
		{"65536", nil, "must be < 65536"}, // the limit + 1
		{"65535-65536", nil, "must be < 65536"},
		{"1-18446744073709551615", nil, "must be < 65536"}, // the largest uint64: no loop over it
		{"18446744073709551616", nil, "out of range"},
		{"8-7", nil, "invalid range"},
		{",", nil, "empty port"},
		{"80,", nil, "empty port"},
		{"1-2-3", nil, "can only parse"},
		{"-1", nil, "invalid syntax"},
		{"5-", nil, "invalid syntax"},
		{"http", nil, "invalid syntax"},
	}
	for _, tc := range cases {
		t.Run(tc.spec, func(t *testing.T) {
			got, err := ParsePortRanges(tc.spec)
			if tc.err != "" {
				must.ErrorContains(t, err, tc.err)
				return
			}
			must.NoError(t, err)
			must.Eq(t, tc.want, got)
		})
	}
}

func TestParsePortRanges_ReversedMessage(t *testing.T) {
	ci.Parallel(t)

	_, err := ParsePortRanges("8-7")
	must.ErrorContains(t, err, "starting value (8) greater than ending (7)")
}

func FuzzParsePortRanges(f *testing.F) {
	f.Add("10,12-14,16")
	f.Fuzz(func(t *testing.T, spec string) {
		ports, err := ParsePortRanges(spec)
		if err != nil {
			if ports != nil {
				t.Fatalf("ports %v beside the error %v", ports, err)
			}
			return
		}
		used, _ := NewBitmap(MaxValidPort)
		parts := make([]string, len(ports))
		for i, p := range ports {
			if p < 1 || p > 65535 || i > 0 && ports[i-1] >= p {
				t.Fatalf("port %d at %d: out of range, or not in order", p, i)
			}
			used.Set(uint(p)) // what the network index does with each
			parts[i] = fmt.Sprint(p)
		}
		again, err := ParsePortRanges(strings.Join(parts, ","))
		if err != nil || !slices.Equal(ports, again) {
			t.Fatalf("reading the result again gives %v, %v", again, err)
		}
	})
}

// TestBitmap_LastIndex: a bitmap of 65536 bits holds 0 to 65535, and a range
// that ends after the last bit ends with it.
func TestBitmap_LastIndex(t *testing.T) {
	ci.Parallel(t)
	b, err := NewBitmap(MaxValidPort)
	must.NoError(t, err)
	b.Set(0)
	b.Set(65535)
	must.Eq(t, []int{0, 65535}, b.IndexesInRange(true, 0, 1<<20))
	must.Eq(t, []int{65534}, b.IndexesInRangeFiltered(false, 65533, 65536, []int{65533}))
	b.Unset(65535)
	must.False(t, b.Check(65535))
	must.True(t, b.Check(0))
}

func portNode(minPort, maxPort int) *Node {
	n := sumNode()
	n.NodeResources.MinDynamicPort, n.NodeResources.MaxDynamicPort = minPort, maxPort
	return n
}

// TestNetworkIndex_AssignPorts_UsesTheWholeRange: the range includes both
// ends, and as long as a port of it is free, an ask gets one. With n ports, r
// of them reserved, exactly n-r asks succeed, each with another port.
func TestNetworkIndex_AssignPorts_UsesTheWholeRange(t *testing.T) {
	ci.Parallel(t)
	for _, tc := range []struct {
		name             string
		minPort, maxPort int
		reserved         string
		want             int
	}{
		{"one port", 65535, 65535, "22", 1},
		{"two ports", 30000, 30001, "22", 2},
		{"last port only", 30000, 30001, "30000", 1},
		{"first port only", 30000, 30001, "30001", 1},
		{"none left", 30000, 30001, "30000-30001", 0},
		{"30 ports, 10 reserved", 30000, 30029, "30010-30019", 20},
	} {
		t.Run(tc.name, func(t *testing.T) {
			node := portNode(tc.minPort, tc.maxPort)
			node.ReservedResources.Networks.ReservedHostPorts = tc.reserved
			idx := NewNetworkIndex()
			defer idx.Release()
			must.NoError(t, idx.SetNode(node))
			ask := &NetworkResource{DynamicPorts: []Port{{Label: "p", To: -1, HostNetwork: "default"}}}
			for i := range tc.want {
				offer, err := idx.AssignPorts(ask)
				must.NoError(t, err, must.Sprintf("ask %d", i))
				must.Between(t, tc.minPort, offer[0].Value, tc.maxPort)
				must.Eq(t, offer[0].Value, offer[0].To) // -1: the same as the host port
				collide, why := idx.AddReservedPorts(offer)
				must.False(t, collide, must.Sprint(why))
			}
			_, err := idx.AssignPorts(ask)
			must.Error(t, err)
		})
	}
}

// TestNetworkIndex_AssignPorts_Properties: the ports of an offer are not in
// use, not reserved, each only once, and dynamic ones are in the range. The
// index stays as it was: only AddReservedPorts changes it.
func TestNetworkIndex_AssignPorts_Properties(t *testing.T) {
	ci.Parallel(t)
	forSeeds(t, 500, func(t *testing.T, r *rand.Rand, seed int64) {
		minPort := 20000 + r.Intn(100)
		node := portNode(minPort, minPort+r.Intn(12))
		idx := NewNetworkIndex()
		defer idx.Release()
		must.NoError(t, idx.SetNode(node))
		taken := map[string]bool{"10.0.0.1:22": true, "10.0.1.1:22": true, "10.0.1.1:443": true}
		for range 6 {
			networks := []string{"default", "private"}
			ask := &NetworkResource{}
			if r.Intn(2) == 0 {
				ask.ReservedPorts = []Port{{Label: "s", Value: minPort + r.Intn(12), HostNetwork: networks[r.Intn(2)]}}
			}
			for i := range r.Intn(3) {
				ask.DynamicPorts = append(ask.DynamicPorts, Port{Label: fmt.Sprint("d", i), HostNetwork: networks[r.Intn(2)]})
			}
			before, _ := idx.getUsedPortsFor("10.0.0.1").Copy()
			offer, err := idx.AssignPorts(ask)
			must.Eq(t, before, idx.getUsedPortsFor("10.0.0.1"))
			if err != nil {
				continue
			}
			must.Len(t, len(ask.ReservedPorts)+len(ask.DynamicPorts), offer)
			for i, p := range offer {
				key := fmt.Sprintf("%s:%d", p.HostIP, p.Value)
				must.False(t, taken[key], must.Sprintf("seed %d: %s given twice", seed, key))
				taken[key] = true
				if i >= len(ask.ReservedPorts) {
					must.Between(t, node.NodeResources.MinDynamicPort, p.Value, node.NodeResources.MaxDynamicPort)
				}
			}
			collide, why := idx.AddReservedPorts(offer)
			must.False(t, collide, must.Sprintf("seed %d: %v", seed, why))
		}
	})
}

// TestNetworkIndex_NoLeak: a port used on one address is free on another, and
// an index that takes a bitmap from the pool starts empty.
func TestNetworkIndex_NoLeak(t *testing.T) {
	ci.Parallel(t)
	for range 50 {
		idx := NewNetworkIndex()
		collide, _ := idx.AddReservedPorts(AllocatedPorts{{Value: 80, HostIP: "a"}, {Value: 65535, HostIP: "a"}, {Value: 80, HostIP: "b"}})
		must.False(t, collide)
		must.False(t, idx.UsedPorts["b"].Check(65535))
		idx.Release()
	}
}

// TestDynamicPorts_SameRange: both searches offer the same ports. Of 2 free
// ports, 1000 picks miss one with a chance of 2^-999.
func TestDynamicPorts_SameRange(t *testing.T) {
	ci.Parallel(t)

	seen := map[int]bool{}
	for range 1000 {
		ports, err := getDynamicPortsStochastic(nil, nil, 30000, 30001, nil, 1)
		must.NoError(t, err)
		seen[ports[0]] = true
	}
	must.MapLen(t, 2, seen, must.Sprint("the precise search offers 30000 and 30001"))
}

// TestNetworkIndex_AssignPorts_OneAddressTwoNetworks: when two host networks
// match the same address, a static port can be given on one of them only.
func TestNetworkIndex_AssignPorts_OneAddressTwoNetworks(t *testing.T) {
	ci.Parallel(t)

	n := sumNode()
	n.NodeResources.NodeNetworks[0].Addresses = []NodeNetworkAddress{
		{Alias: "public", Address: "10.0.0.1"}, {Alias: "default", Address: "10.0.0.1"}}
	idx := NewNetworkIndex()
	defer idx.Release()
	must.NoError(t, idx.SetNode(n))
	offer, err := idx.AssignPorts(&NetworkResource{ReservedPorts: []Port{
		{Label: "a", Value: 8080, HostNetwork: "default"}, {Label: "b", Value: 8080, HostNetwork: "public"}}})
	must.Error(t, err, must.Sprintf("offer %v", offer))
}

// TestNetworkIndex_AssignPorts_OrderOfPorts: a network with one address and one with
// that address and another have room for the same static port on both. The order of
// the ports in the job does not matter, and it is the order of the offer.
func TestNetworkIndex_AssignPorts_OrderOfPorts(t *testing.T) {
	ci.Parallel(t)

	n := sumNode()
	n.NodeResources.NodeNetworks[0].Addresses = []NodeNetworkAddress{
		{Alias: "default", Address: "10.0.0.1"}, {Alias: "public", Address: "10.0.0.1"}, {Alias: "public", Address: "10.0.0.2"}}
	one := Port{Label: "one", Value: 8080, HostNetwork: "default"}
	two := Port{Label: "two", Value: 8080, HostNetwork: "public"}
	ips := map[string]string{"one": "10.0.0.1", "two": "10.0.0.2"}
	for _, ports := range [][]Port{{one, two}, {two, one}} {
		idx := NewNetworkIndex()
		must.NoError(t, idx.SetNode(n))
		offer, err := idx.AssignPorts(&NetworkResource{ReservedPorts: ports, DynamicPorts: []Port{{Label: "dyn", HostNetwork: "default"}}})
		must.NoError(t, err, must.Sprintf("%s first", ports[0].Label))
		must.Len(t, 3, offer)
		for i, port := range ports {
			must.Eq(t, AllocatedPortMapping{Label: port.Label, Value: 8080, HostIP: ips[port.Label]}, offer[i])
		}
		idx.Release()
	}
}

func TestTaskGroup_ValidateNetworks_NegativeStaticPort(t *testing.T) {
	ci.Parallel(t)

	tg := &TaskGroup{Networks: Networks{{ReservedPorts: []Port{{Label: "a", Value: -1}}}}}
	must.Error(t, tg.validateNetworks())
}

// TestNetworkIndex_CopyAndReuse: a copy is independent of its original, and
// SetNode and Release can be repeated, as their comments say.
func TestNetworkIndex_CopyAndReuse(t *testing.T) {
	ci.Parallel(t)

	idx := NewNetworkIndex()
	idx.Copy().AddReservedPorts(AllocatedPorts{{Value: 80, HostIP: "a"}})
	inOriginal := len(idx.UsedPorts)

	twice := NewNetworkIndex()
	must.NoError(t, twice.SetNode(sumNode()))
	must.NoError(t, twice.SetNode(sumNode()))

	released := NewNetworkIndex()
	released.AddReservedPorts(AllocatedPorts{{Value: 80, HostIP: "a"}})
	released.Release()

	must.Eq(t, "0 1 0", fmt.Sprint(inOriginal, len(twice.TaskNetworks), len(released.UsedPorts)),
		must.Sprint("addresses that leaked into the original, task networks after two SetNode, bitmaps held after Release"))
}
