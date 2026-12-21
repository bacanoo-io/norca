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

func TestTaskGroup_CopyMigrate(t *testing.T) {
	ci.Parallel(t)

	m := DefaultMigrateStrategy()
	m.Rebalance = true
	m.RebalanceScope = RebalanceScopeDatacenter
	job := rebalanceJob(JobTypeService, m)

	cp := job.Copy()
	must.Eq(t, job.TaskGroups[0].Migrate, cp.TaskGroups[0].Migrate)
	cp.TaskGroups[0].Migrate.Rebalance = false
	cp.TaskGroups[0].Migrate.RebalanceScope = RebalanceScopeRegion

	must.True(t, job.AllowsRebalance("g"), must.Sprint("the copy changed the opt-in of the original"))
	must.True(t, job.RebalanceNarrowed("g"), must.Sprint("the copy changed the scope of the original"))
	must.Nil(t, (&TaskGroup{Name: "g"}).Copy().Migrate)
	must.Nil(t, (*MigrateStrategy)(nil).Copy())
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

func TestNode_RebalanceDrainScope(t *testing.T) {
	ci.Parallel(t)

	lastDrain := func(accessor string) *DrainMetadata {
		return &DrainMetadata{
			AccessorID: accessor,
			Meta:       map[string]string{DrainMetaRebalanceScope: RebalanceScopeRegion},
		}
	}
	draining := &DrainStrategy{}

	must.Eq(t, "region", (&Node{DrainStrategy: draining, LastDrain: lastDrain("rebalancer")}).RebalanceDrainScope())
	must.Eq(t, "", (&Node{LastDrain: lastDrain("rebalancer")}).RebalanceDrainScope(),
		must.Sprint("a finished drain has no scope"))
	must.Eq(t, "", (&Node{DrainStrategy: draining, LastDrain: lastDrain("ops")}).RebalanceDrainScope(),
		must.Sprint("an operator drain has no scope"))
	must.Eq(t, "", (&Node{DrainStrategy: draining, LastDrain: lastDrain("")}).RebalanceDrainScope(),
		must.Sprint("a drain with ACLs off has no scope"))
	must.Eq(t, "", (&Node{DrainStrategy: draining}).RebalanceDrainScope())

	var nilNode *Node
	must.Eq(t, "", nilNode.RebalanceDrainScope())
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

func TestTaskGroup_RebalancePins(t *testing.T) {
	ci.Parallel(t)

	withTask := func(r *Resources) *TaskGroup {
		return &TaskGroup{Tasks: []*Task{{Name: "t", Resources: r}}}
	}
	static := []Port{{Label: "http", Value: 8080}}

	cases := []struct {
		name string
		tg   *TaskGroup
		want []string
	}{
		{"nil group", nil, nil},
		{"no pins", withTask(&Resources{}), nil},
		{"group static port", &TaskGroup{Networks: Networks{{ReservedPorts: static}}}, []string{"static ports"}},
		{"task static port", withTask(&Resources{Networks: Networks{{ReservedPorts: static}}}), []string{"static ports"}},
		{"devices", withTask(&Resources{Devices: ResourceDevices{{Name: "gpu"}}}), []string{"devices"}},
		{"host volume", &TaskGroup{Volumes: map[string]*VolumeRequest{"v": {Type: VolumeTypeHost}}}, []string{"host volumes"}},
		{"csi volume is no pin", &TaskGroup{Volumes: map[string]*VolumeRequest{"v": {Type: VolumeTypeCSI}}}, nil},
		{"sticky disk", &TaskGroup{EphemeralDisk: &EphemeralDisk{Sticky: true}}, []string{"a sticky ephemeral disk that does not migrate"}},
		{"sticky migrating disk", &TaskGroup{EphemeralDisk: &EphemeralDisk{Sticky: true, Migrate: true}}, nil},
		{"migrate without sticky", &TaskGroup{EphemeralDisk: &EphemeralDisk{Migrate: true}}, nil},
		{
			"all in order",
			&TaskGroup{
				Networks:      Networks{{ReservedPorts: static}},
				Volumes:       map[string]*VolumeRequest{"v": {Type: VolumeTypeHost}},
				EphemeralDisk: &EphemeralDisk{Sticky: true},
				Tasks:         []*Task{{Name: "t", Resources: &Resources{Devices: ResourceDevices{{Name: "gpu"}}}}},
			},
			[]string{"static ports", "devices", "host volumes", "a sticky ephemeral disk that does not migrate"},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			must.Eq(t, tc.want, tc.tg.RebalancePins())
		})
	}
}

func TestRebalanceEvent_Keys(t *testing.T) {
	ci.Parallel(t)

	node := &RebalanceEvent{NodePool: "default", Datacenter: "dc1", NodeID: "n1"}
	must.Eq(t, "n1", node.EventKey())
	must.Eq(t, []string{"default", "dc1"}, node.EventFilterKeys())

	unit := &RebalanceEvent{NodePool: "default", Datacenter: "*"}
	must.Eq(t, "default/*", unit.EventKey())
	must.Eq(t, []string{"default", "*"}, unit.EventFilterKeys())
}
