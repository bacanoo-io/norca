// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package structs

// planQuota is what a plan changes in the usage of one quota. The plan keeps it, as the
// scheduler asks for it at each placement.
type planQuota struct {
	name     string
	inQuota  func(namespace string) (bool, error)
	existing func(allocID string) (QuotaResources, error)

	// changes is the part of each allocation of the plan in the sum.
	changes map[string]QuotaResources
	sum     QuotaResources
	err     error
}

// KeepQuotaDelta makes the plan keep the change in the usage of a quota, also of what it has
// already. inQuota returns whether the allocations of a namespace count against the quota, and
// existing the usage of an allocation before the plan, none for a new one. A plan that keeps
// the quota already goes on with it.
func (p *Plan) KeepQuotaDelta(name string, inQuota func(namespace string) (bool, error),
	existing func(allocID string) (QuotaResources, error)) {

	if p == nil || p.quota != nil && p.quota.name == name {
		return
	}
	p.quota = &planQuota{name: name, inQuota: inQuota, existing: existing, changes: make(map[string]QuotaResources)}
	for _, byNode := range []map[string][]*Allocation{p.NodeUpdate, p.NodePreemptions, p.NodeAllocation} {
		for nodeID, allocs := range byNode {
			for _, alloc := range allocs {
				p.countQuota(nodeID, alloc.ID)
			}
		}
	}
}

// QuotaDelta returns the change that KeepQuotaDelta asked for.
func (p *Plan) QuotaDelta() (QuotaResources, error) {
	if p == nil || p.quota == nil {
		return QuotaResources{}, nil
	}
	return p.quota.sum, p.quota.err
}

// countQuota counts an allocation again. Every method that adds one to the plan or takes one
// out calls it.
func (p *Plan) countQuota(nodeID, allocID string) {
	q := p.quota
	if q == nil || q.err != nil {
		return
	}
	var change QuotaResources
	if change, q.err = q.changeOf(p, nodeID, allocID); q.err != nil {
		return
	}
	q.sum = q.sum.Sub(q.changes[allocID]).Add(change)
	q.changes[allocID] = change
}

// changeOf returns what the plan changes with an allocation. When the plan has it more than
// once, the last placement counts, then the preemption, then the stop: the state store applies
// them in the other order.
func (q *planQuota) changeOf(p *Plan, nodeID, allocID string) (QuotaResources, error) {
	for _, allocs := range [][]*Allocation{p.NodeAllocation[nodeID], p.NodePreemptions[nodeID], p.NodeUpdate[nodeID]} {
		for i := len(allocs) - 1; i >= 0; i-- {
			alloc := allocs[i]
			if alloc.ID != allocID {
				continue
			}
			namespace := alloc.Namespace
			if namespace == "" && p.Job != nil {
				namespace = p.Job.Namespace
			}
			if counts, err := q.inQuota(namespace); err != nil || !counts {
				return QuotaResources{}, err
			}
			before, err := q.existing(allocID)
			return AllocQuotaResources(alloc).Sub(before), err
		}
	}
	return QuotaResources{}, nil
}

// QuotaPlanDelta returns the change in the usage of a quota that applying the plan would
// cause, as KeepQuotaDelta counts it. It leaves the plan as it is.
func QuotaPlanDelta(plan *Plan, inQuota func(namespace string) (bool, error),
	existing func(allocID string) (QuotaResources, error)) (QuotaResources, error) {

	if plan == nil {
		return QuotaResources{}, nil
	}
	anew := &Plan{Job: plan.Job, NodeUpdate: plan.NodeUpdate, NodePreemptions: plan.NodePreemptions, NodeAllocation: plan.NodeAllocation}
	anew.KeepQuotaDelta("", inQuota, existing)
	return anew.QuotaDelta()
}
