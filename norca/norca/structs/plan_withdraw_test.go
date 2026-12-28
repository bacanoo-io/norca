// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package structs

import (
	"slices"
	"testing"

	"github.com/shoenig/test/must"

	"github.com/bacanoo-io/norca/norca/ci"
)

// TestPlan_WithdrawStoppedAlloc takes a stop out of a plan whose node list
// holds other stops before and after it.
func TestPlan_WithdrawStoppedAlloc(t *testing.T) {
	const (
		nodeA       = "node-a"
		nodeB       = "node-b"
		rescheduled = "rescheduled"
		updated     = "updated"
	)
	stopOf := func(id, node, desc string) *Allocation {
		return &Allocation{ID: id, NodeID: node, DesiredStatus: AllocDesiredStatusStop, DesiredDescription: desc}
	}
	ids := func(allocs []*Allocation) []string {
		out := make([]string, 0, len(allocs))
		for _, a := range allocs {
			out = append(out, a.ID)
		}
		return out
	}

	cases := []struct {
		name      string
		updates   map[string][]*Allocation
		withdraw  *Allocation
		desc      string
		wantTaken bool
		wantNodeA []string // nil: no entry for node A
	}{
		{
			name: "first of three",
			updates: map[string][]*Allocation{nodeA: {
				stopOf("x", nodeA, rescheduled), stopOf("y", nodeA, updated), stopOf("z", nodeA, rescheduled),
			}},
			withdraw:  &Allocation{ID: "x", NodeID: nodeA},
			desc:      rescheduled,
			wantTaken: true,
			wantNodeA: []string{"y", "z"},
		},
		{
			name: "middle of three",
			updates: map[string][]*Allocation{nodeA: {
				stopOf("x", nodeA, updated), stopOf("y", nodeA, rescheduled), stopOf("z", nodeA, updated),
			}},
			withdraw:  &Allocation{ID: "y", NodeID: nodeA},
			desc:      rescheduled,
			wantTaken: true,
			wantNodeA: []string{"x", "z"},
		},
		{
			name:      "only stop of the node",
			updates:   map[string][]*Allocation{nodeA: {stopOf("x", nodeA, rescheduled)}},
			withdraw:  &Allocation{ID: "x", NodeID: nodeA},
			desc:      rescheduled,
			wantTaken: true,
			wantNodeA: nil,
		},
		{
			name:      "stopped for another reason",
			updates:   map[string][]*Allocation{nodeA: {stopOf("x", nodeA, updated)}},
			withdraw:  &Allocation{ID: "x", NodeID: nodeA},
			desc:      rescheduled,
			wantTaken: false,
			wantNodeA: []string{"x"},
		},
		{
			name: "not stopped by the plan",
			updates: map[string][]*Allocation{
				nodeA: {stopOf("x", nodeA, rescheduled)},
				nodeB: {stopOf("w", nodeB, rescheduled)},
			},
			withdraw:  &Allocation{ID: "w", NodeID: nodeA},
			desc:      rescheduled,
			wantTaken: false,
			wantNodeA: []string{"x"},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			before := tc.updates[nodeA]
			beforeIDs := ids(before)
			plan := &Plan{NodeUpdate: tc.updates}

			taken := plan.WithdrawStoppedAlloc(tc.withdraw, tc.desc)
			if taken != tc.wantTaken {
				t.Fatalf("taken = %v, want %v", taken, tc.wantTaken)
			}

			got, ok := plan.NodeUpdate[nodeA]
			if tc.wantNodeA == nil {
				if ok {
					t.Fatalf("node A still has stops %v", ids(got))
				}
			} else if g := ids(got); !slices.Equal(g, tc.wantNodeA) {
				t.Fatalf("stops of node A = %v, want %v", g, tc.wantNodeA)
			}

			// The list the plan had before is not changed in place: a
			// caller may still hold it.
			if g := ids(before); !slices.Equal(g, beforeIDs) {
				t.Fatalf("earlier list changed to %v, was %v", g, beforeIDs)
			}
		})
	}
}

// TestPlan_WithdrawUnknown takes the change to unknown of an allocation out of a plan that also
// stops it: the step that is left is the one of the stop.
func TestPlan_WithdrawUnknown(t *testing.T) {
	ci.Parallel(t)

	alloc := func(id string) *Allocation {
		return &Allocation{ID: id, NodeID: "node", ClientStatus: AllocClientStatusUnknown}
	}
	plan := func() *Plan {
		p := (&Evaluation{ID: "eval"}).MakePlan(nil)
		p.AppendUnknownAlloc(alloc("lost"))
		p.AppendUnknownAlloc(alloc("other"))
		p.AppendStoppedAlloc(alloc("lost"), "replaced", "", "")
		return p
	}

	p := plan()
	p.WithdrawUnknown(alloc("lost"))
	must.Eq(t, []string{"other", "lost"}, p.Steps)
	must.Len(t, 1, p.NodeAllocation["node"])
	must.Eq(t, "other", p.NodeAllocation["node"][0].ID)
	must.Len(t, 1, p.NodeUpdate["node"])

	// There is nothing more to take out.
	p.WithdrawUnknown(alloc("lost"))
	p.WithdrawUnknown(alloc("strange"))
	must.Eq(t, []string{"other", "lost"}, p.Steps)

	p.WithdrawUnknown(alloc("other"))
	must.Eq(t, []string{"lost"}, p.Steps)
	must.MapEmpty(t, p.NodeAllocation)
}
