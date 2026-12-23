// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package norca

import (
	"testing"

	"github.com/bacanoo-io/norca/norca/ci"
	"github.com/bacanoo-io/norca/norca/norca/mock"
	"github.com/bacanoo-io/norca/norca/norca/structs"
	"github.com/shoenig/test/must"
)

// A job waits for the only node, whose class fits: a driver there is not healthy, or a
// network is missing. It is placed when the node reports the change, which leaves the
// class as it was. An allocation that ends on the node does not wake it.
func TestBlockedEvals_WokenByNode(t *testing.T) {
	ci.Parallel(t)
	for name, tc := range map[string]struct {
		group  func(*structs.TaskGroup)
		broken func(*structs.Node)
	}{
		"driver": {
			group:  func(tg *structs.TaskGroup) { tg.Tasks[0].Driver = "exec" },
			broken: func(n *structs.Node) { n.Drivers["exec"].Healthy = false },
		},
		"host network": {
			group: func(tg *structs.TaskGroup) {
				tg.Networks = structs.Networks{{Mode: "host", DynamicPorts: []structs.Port{{Label: "http", HostNetwork: "default"}}}}
			},
			broken: func(n *structs.Node) { n.NodeResources.NodeNetworks = nil },
		},
	} {
		t.Run(name, func(t *testing.T) {
			w := newWaitServer(t)
			other := affJob("other")
			other.TaskGroups[0].Tasks[0].Driver = "mock_driver"
			w.register(other)
			w.placed(other)

			broken := w.node.Copy()
			tc.broken(broken)
			must.NoError(t, broken.ComputeClass())
			must.Eq(t, w.node.ComputedClass, broken.ComputedClass)
			testRegisterNode(t, w.s, broken)

			job := affJob("waiting")
			tc.group(job.TaskGroups[0])
			w.register(job)
			w.blocked()

			w.sleepsOn(func() {
				ended := affLiveAllocs(t, w.s, other)[0].Copy()
				ended.ClientStatus = structs.AllocClientStatusComplete
				w.apply(structs.AllocClientUpdateRequestType, &structs.AllocUpdateRequest{
					Alloc: []*structs.Allocation{ended}, WriteRequest: structs.WriteRequest{Region: "global"}})
			})
			testRegisterNode(t, w.s, w.node)
			w.placed(job)
		})
	}
}

// A system job needs a network that the node does not have. No evaluation waits for it, so
// the node has to make one when it reports the network.
func TestNodeRegister_NetworkForSystemJob(t *testing.T) {
	ci.Parallel(t)
	for name, tc := range map[string]struct {
		network *structs.NetworkResource
		add     func(*structs.NodeResources)
	}{
		"host network": {
			network: &structs.NetworkResource{Mode: "host", DynamicPorts: []structs.Port{{Label: "web", HostNetwork: "public"}}},
			add: func(r *structs.NodeResources) {
				r.NodeNetworks = append(r.NodeNetworks, &structs.NodeNetworkResource{Mode: "host", Device: "eth1",
					Addresses: []structs.NodeNetworkAddress{{Family: structs.NodeNetworkAF_IPv4, Alias: "public", Address: "10.0.0.1"}}})
			},
		},
		"CNI network": {
			network: &structs.NetworkResource{Mode: "cni/mesh"},
			add: func(r *structs.NodeResources) {
				r.Networks = append(r.Networks, &structs.NetworkResource{Mode: "cni/mesh"})
			},
		},
	} {
		t.Run(name, func(t *testing.T) {
			w := newWaitServer(t)
			job := mock.SystemJob()
			job.TaskGroups[0].Networks = structs.Networks{tc.network}
			job.TaskGroups[0].Services, job.TaskGroups[0].Tasks[0].Services = nil, nil
			w.register(job)
			w.settled(job)
			must.Len(t, 0, affLiveAllocs(t, w.s, job))

			node := w.node.Copy()
			tc.add(node.NodeResources)
			must.NoError(t, node.ComputeClass())
			must.Eq(t, w.node.ComputedClass, node.ComputedClass)
			testRegisterNode(t, w.s, node)
			w.placed(job)
		})
	}
}
