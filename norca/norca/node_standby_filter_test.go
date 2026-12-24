// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package norca

import (
	"fmt"
	"testing"

	"github.com/bacanoo-io/norca/norca/ci"
	"github.com/bacanoo-io/norca/norca/norca/mock"
	"github.com/bacanoo-io/norca/norca/norca/structs"
	"github.com/shoenig/test/must"
)

// The UI finds the nodes that stand by for a node group, those of the group and the work on
// them with these filters of the node and the allocation list.
func TestNodeGroupStandby_ListFilters(t *testing.T) {
	ci.Parallel(t)

	s, cleanup := TestServer(t, func(c *Config) { c.NumSchedulers = 0 })
	defer cleanup()
	store := s.fsm.State()

	metas := map[string]map[string]string{
		"names it":         {structs.NodeMetaScaleStandby: "batch , edge.dc1"},
		"names another":    {structs.NodeMetaScaleStandby: "edge-dc1,edge.dc10"},
		"of a provider":    {structs.NodeMetaScaleStandby: "edge.dc1", structs.NodeMetaNodeGroup: "edge.dc1"},
		"has another meta": {"a": "b"},
		"has no meta":      nil,
	}
	ids := map[string]string{}
	index := uint64(100)
	for name, meta := range metas {
		node := mock.Node()
		node.Name, node.Meta = name, meta
		ids[name] = node.ID
		index++
		must.NoError(t, store.UpsertNode(structs.MsgTypeTestSetup, index, node))
	}
	names := func(filter string) []string {
		var resp structs.NodeListResponse
		must.NoError(t, s.RPC("Node.List", &structs.NodeListRequest{
			QueryOptions: structs.QueryOptions{Region: "global", Filter: filter},
		}, &resp))
		var out []string
		for _, node := range resp.Nodes {
			out = append(out, node.Name)
		}
		return out
	}
	must.Eq(t, []string{"names it"}, names(
		"Meta[\"norca.scale_standby\"] matches `(^|,)\\s*edge\\.dc1\\s*(,|$)` and Meta[\"norca.node_group\"] is empty"))
	must.Eq(t, []string{"of a provider"}, names(`Meta["norca.node_group"] == "edge.dc1"`))

	var allocs []*structs.Allocation
	for _, one := range []struct{ node, status string }{
		{"names it", structs.AllocClientStatusRunning},
		{"names it", structs.AllocClientStatusComplete},
		{"of a provider", structs.AllocClientStatusUnknown},
		{"has no meta", structs.AllocClientStatusRunning},
	} {
		alloc := mock.Alloc()
		alloc.NodeID, alloc.ClientStatus = ids[one.node], one.status
		allocs = append(allocs, alloc)
	}
	must.NoError(t, store.UpsertAllocs(structs.MsgTypeTestSetup, index+1, allocs))
	var resp structs.AllocListResponse
	must.NoError(t, s.RPC("Alloc.List", &structs.AllocListRequest{QueryOptions: structs.QueryOptions{
		Region: "global", Namespace: structs.AllNamespacesSentinel,
		Filter: fmt.Sprintf(`ClientStatus matches "^(pending|running|unknown)$" and NodeID matches "^(%s|%s)$"`,
			ids["names it"], ids["of a provider"]),
	}}, &resp))
	got := map[string]bool{}
	for _, alloc := range resp.Allocations {
		got[alloc.ID] = true
	}
	must.Eq(t, map[string]bool{allocs[0].ID: true, allocs[2].ID: true}, got)
}
