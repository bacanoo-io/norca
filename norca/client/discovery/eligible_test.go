// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package discovery

import (
	"testing"

	"github.com/bacanoo-io/norca/norca/ci"
	"github.com/bacanoo-io/norca/norca/norca/structs"
	"github.com/shoenig/test/must"
)

func TestEligible_DatacenterPatterns(t *testing.T) {
	ci.Parallel(t)
	regs := []*structs.ServiceRegistration{reg("a", "eu-a", true), reg("b", "eu-b", true), reg("c", "us-a", true)}

	must.Eq(t, []string{"a", "b"}, ids(Eligible(regs, Query{Datacenters: []string{"eu-*"}})))
	must.Eq(t, []string{"a", "c"}, ids(Eligible(regs, Query{Datacenters: []string{"eu-a", "us-*"}})))
	must.Eq(t, []string{"a", "b", "c"}, ids(Eligible(regs, Query{})))
	// the single datacenter of the DNS is ANDed with the patterns
	must.Eq(t, []string{"b"}, ids(Eligible(regs, Query{Datacenter: "eu-b", Datacenters: []string{"eu-*"}})))
	must.Eq(t, []string{}, ids(Eligible(regs, Query{Datacenter: "us-a", Datacenters: []string{"eu-*"}})))
}

func TestEligible_ExcludeAlloc(t *testing.T) {
	ci.Parallel(t)
	a, b := reg("a", "eu-a", true), reg("b", "eu-a", true)
	a.AllocID, b.AllocID = "alloc-1", "alloc-2"

	must.Eq(t, []string{"b"}, ids(Eligible([]*structs.ServiceRegistration{a, b}, Query{ExcludeAllocID: "alloc-1"})))
	must.Eq(t, []string{"a", "b"}, ids(Eligible([]*structs.ServiceRegistration{a, b}, Query{})))
}
