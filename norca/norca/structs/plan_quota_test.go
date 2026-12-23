// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package structs

import (
	"fmt"
	"math/rand"
	"testing"

	"github.com/bacanoo-io/norca/norca/ci"
	"github.com/shoenig/test/must"
)

// The change in the usage of a quota that a plan keeps is the one worked out anew from its
// lists, after each step of a scheduler: stops, preemptions, placements, updates in place, and
// what is taken out again.
func TestPlan_QuotaDelta(t *testing.T) {
	ci.Parallel(t)
	const nodes = 3
	for seed := range int64(300) {
		r := rand.New(rand.NewSource(seed))
		ids := 0
		newAlloc := func(node int) *Allocation {
			ids++
			return &Allocation{
				ID: fmt.Sprintf("alloc-%d", ids), NodeID: fmt.Sprintf("node-%d", node), JobID: "job", TaskGroup: "web",
				Namespace: []string{"in", "", "out"}[r.Intn(3)], Job: &Job{Namespace: "in"},
				ClientStatus: []string{AllocClientStatusRunning, AllocClientStatusRunning, AllocClientStatusFailed}[r.Intn(3)],
				AllocatedResources: &AllocatedResources{Tasks: map[string]*AllocatedTaskResources{"web": {
					Cpu:    AllocatedCpuResources{CpuShares: int64(1 + r.Intn(1000))},
					Memory: AllocatedMemoryResources{MemoryMB: int64(1 + r.Intn(1000)), MemoryMaxMB: int64(r.Intn(2000))},
				}}},
			}
		}
		state := map[string]*Allocation{}
		var before []*Allocation
		for range 12 {
			a := newAlloc(r.Intn(nodes))
			state[a.ID], before = a, append(before, a)
		}
		inQuota := func(namespace string) (bool, error) { return namespace == "in", nil }
		existing := func(id string) (QuotaResources, error) { return AllocQuotaResources(state[id]), nil }

		p := &Plan{Job: &Job{Namespace: "in"}, NodeUpdate: map[string][]*Allocation{},
			NodeAllocation: map[string][]*Allocation{}, NodePreemptions: map[string][]*Allocation{}}
		anew := func() (sum QuotaResources) {
			final := map[string]*Allocation{}
			for _, byNode := range []map[string][]*Allocation{p.NodeUpdate, p.NodePreemptions, p.NodeAllocation} {
				for _, allocs := range byNode {
					for _, a := range allocs {
						final[a.ID] = a
					}
				}
			}
			for id, a := range final {
				if a.Namespace != "out" {
					sum = sum.Add(AllocQuotaResources(a)).Sub(AllocQuotaResources(state[id]))
				}
			}
			return sum
		}

		// step adds something about the node, or takes it out, and tells what
		step := func(node int) string {
			var onNode []*Allocation
			for _, a := range before {
				if a.NodeID == fmt.Sprintf("node-%d", node) {
					onNode = append(onNode, a)
				}
			}
			if len(onNode) == 0 {
				p.AppendAlloc(newAlloc(node), nil)
				return "placement"
			}
			a := onNode[r.Intn(len(onNode))]
			switch r.Intn(7) {
			case 0:
				p.AppendStoppedAlloc(a, "stop", "", "")
				return "stop"
			case 1:
				p.AppendPreemptedAlloc(a, "other")
				return "preemption"
			case 2:
				update := newAlloc(node)
				update.ID, update.Namespace = a.ID, a.Namespace
				p.AppendStoppedAlloc(a, "in place", "", "")
				p.PopUpdate(a)
				p.AppendAlloc(update, nil)
				return "update in place"
			case 3:
				p.WithdrawStoppedAlloc(a, "stop")
				return "withdrawn stop"
			case 4:
				unknown := *a
				unknown.ClientStatus = AllocClientStatusUnknown
				p.AppendUnknownAlloc(&unknown)
				return "unknown"
			case 5:
				p.WithdrawUnknown(a)
				return "withdrawn unknown"
			}
			p.AppendAlloc(newAlloc(node), nil)
			return "placement"
		}

		from := r.Intn(20) // what the plan has before it keeps the quota
		var steps []string
		for i := range 60 {
			if i == from {
				p.KeepQuotaDelta("q", inQuota, existing)
			}
			node := r.Intn(nodes)
			steps = append(steps, step(node))
			if r.Intn(8) == 0 {
				rewind := p.MarkNode(fmt.Sprintf("node-%d", node))
				p.AppendStoppedAlloc(before[0], "stop", "", "")
				p.PopUpdate(before[0])
				for range 3 {
					a := newAlloc(node)
					p.AppendAlloc(a, nil)
					p.AppendPreemptedAlloc(newAlloc(node), a.ID)
				}
				rewind()
				steps = append(steps, "rewind")
			}
			if i < from {
				continue
			}
			kept, err := p.QuotaDelta()
			must.NoError(t, err)
			must.Eq(t, anew(), kept, must.Sprintf("seed %d after %v", seed, steps))
		}
		computed, err := QuotaPlanDelta(p, inQuota, existing)
		must.NoError(t, err)
		must.Eq(t, anew(), computed)
	}
}
