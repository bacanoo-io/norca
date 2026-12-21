// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package structs

import (
	"bytes"
	"testing"

	"github.com/bacanoo-io/norca/norca/ci"
	"github.com/hashicorp/go-msgpack/codec"
	"github.com/shoenig/test/must"
)

func rebalanceJob(jobType string, migrate *MigrateStrategy) *Job {
	return &Job{Type: jobType, TaskGroups: []*TaskGroup{{Name: "g", Migrate: migrate}}}
}

func TestMigrateStrategy_ValidateRebalanceScope(t *testing.T) {
	ci.Parallel(t)

	for _, scope := range []string{"", "datacenter", "region"} {
		m := DefaultMigrateStrategy()
		m.RebalanceScope = scope
		must.NoError(t, m.Validate())
	}

	m := DefaultMigrateStrategy()
	m.RebalanceScope = "zone"
	must.ErrorContains(t, m.Validate(), `RebalanceScope must be "datacenter" or "region", not "zone"`)

	must.False(t, DefaultMigrateStrategy().Rebalance)
}

func TestDesiredTransition_MergeKeepsMigrateHint(t *testing.T) {
	ci.Parallel(t)

	dc, node := "dc1", "n1"
	yes := true

	d := &DesiredTransition{MigrateDatacenter: &dc}
	d.Merge(&DesiredTransition{Migrate: &yes})
	must.True(t, d.ShouldMigrate())
	gotDC, gotNode := d.MigrateHint()
	must.Eq(t, "dc1", gotDC)
	must.Eq(t, "", gotNode)

	empty := &DesiredTransition{}
	empty.Merge(&DesiredTransition{Migrate: &yes, MigrateDatacenter: &dc, MigrateNode: &node})
	must.True(t, empty.ShouldMigrate())
	gotDC, gotNode = empty.MigrateHint()
	must.Eq(t, "dc1", gotDC)
	must.Eq(t, "n1", gotNode)
}

func TestAllocation_AllowsRebalance(t *testing.T) {
	ci.Parallel(t)

	optIn := &MigrateStrategy{Rebalance: true}

	must.True(t, (&Allocation{TaskGroup: "g", Job: rebalanceJob(JobTypeService, optIn)}).AllowsRebalance())
	must.False(t, (&Allocation{TaskGroup: "g", Job: rebalanceJob(JobTypeBatch, optIn)}).AllowsRebalance())
	must.False(t, (&Allocation{TaskGroup: "g", Job: rebalanceJob(JobTypeService, nil)}).AllowsRebalance())
	must.False(t, (&Allocation{TaskGroup: "g", Job: rebalanceJob(JobTypeService, &MigrateStrategy{})}).AllowsRebalance())
	must.False(t, (&Allocation{TaskGroup: "g"}).AllowsRebalance())
}

func TestJob_RebalanceHelpers(t *testing.T) {
	ci.Parallel(t)

	var nilJob *Job
	must.False(t, nilJob.AllowsRebalance("g"))
	must.False(t, nilJob.RebalanceNarrowed("g"))

	narrow := rebalanceJob(JobTypeService, &MigrateStrategy{Rebalance: true, RebalanceScope: RebalanceScopeDatacenter})
	plain := rebalanceJob(JobTypeService, &MigrateStrategy{Rebalance: true})
	must.False(t, narrow.AllowsRebalance("missing"))
	must.False(t, narrow.RebalanceNarrowed("missing"))
	must.True(t, narrow.RebalanceNarrowed("g"))
	must.False(t, plain.RebalanceNarrowed("g"))

	must.True(t, (&Allocation{TaskGroup: "g", Job: narrow}).RebalanceNarrowed(plain))
	must.True(t, (&Allocation{TaskGroup: "g", Job: plain}).RebalanceNarrowed(narrow))
	must.False(t, (&Allocation{TaskGroup: "g", Job: plain}).RebalanceNarrowed(plain))
	must.False(t, (&Allocation{TaskGroup: "g", Job: plain}).RebalanceNarrowed(nil))
	must.True(t, (&Allocation{TaskGroup: "g", Job: narrow}).RebalanceNarrowed(nil))
}

func TestRebalanceHintApplies(t *testing.T) {
	ci.Parallel(t)

	must.True(t, RebalanceHintApplies("datacenter", false))
	must.True(t, RebalanceHintApplies("region", true))
	must.False(t, RebalanceHintApplies("region", false))
}

func TestDesiredTransition_MigrateHintRoundTrip(t *testing.T) {
	ci.Parallel(t)

	dc, node, yes := "dc2", "node-7", true
	in := &DesiredTransition{Migrate: &yes, MigrateDatacenter: &dc, MigrateNode: &node}

	var buf bytes.Buffer
	must.NoError(t, codec.NewEncoder(&buf, MsgpackHandle).Encode(in))

	var out DesiredTransition
	must.NoError(t, codec.NewDecoder(&buf, MsgpackHandle).Decode(&out))
	must.Eq(t, in, &out)

	gotDC, gotNode := out.MigrateHint()
	must.Eq(t, "dc2", gotDC)
	must.Eq(t, "node-7", gotNode)
}
