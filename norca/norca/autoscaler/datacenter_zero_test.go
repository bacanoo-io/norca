// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package autoscaler

import (
	"testing"

	"github.com/shoenig/test/must"
)

// TestPreferByJob_ZeroIsLast: the datacenter with 0 percent is not offered while another
// one can take the work, also when that has its share already.
func TestPreferByJob_ZeroIsLast(t *testing.T) {
	item := &demandItem{Unplaced: Unplaced{Spread: &DatacenterSpread{Total: 10,
		Blocks: []SpreadBlock{{Weight: 100, Targets: map[string]int{"dc1": 0, "dc2": 50, "dc3": 50}}}}}}
	groups := []*demandGroup{{name: "a", dc: "dc1"}, {name: "b", dc: "dc2"}} // dc3 has none, or is full
	must.Len(t, 1, preferByJob(item, groups[:1], nil), must.Sprint("the only one is offered"))
	must.Len(t, 2, preferByJob(item, []*demandGroup{{name: "a", dc: "dc1"}, {name: "c", dc: "dc1"}}, nil))
	for n := range 10 {
		for _, g := range preferByJob(item, groups, map[string]int{"dc2": n}) {
			if g.dc == "dc1" {
				t.Fatalf("dc1 is offered with %d allocations in dc2", n)
			}
		}
	}
}
