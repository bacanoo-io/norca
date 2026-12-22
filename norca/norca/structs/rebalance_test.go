// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package structs

import (
	"bytes"
	"testing"
	"time"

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
	must.Nil(t, empty.MigrateHintSoft)

	empty.Merge(&DesiredTransition{MigrateHintSoft: &yes})
	must.Eq(t, &yes, empty.MigrateHintSoft)
	empty.Merge(&DesiredTransition{Migrate: &yes})
	must.Eq(t, &yes, empty.MigrateHintSoft)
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

func TestNode_LastDrainIsSelf(t *testing.T) {
	ci.Parallel(t)

	const id = "8a1e3f0c-5b2d-4c6e-9f7a-1d2c3b4a5e6f"
	must.Eq(t, "node:"+id, SelfDrainAccessor(id))

	cases := []struct {
		name      string
		lastDrain *DrainMetadata
		want      bool
	}{
		{name: "own mark", lastDrain: &DrainMetadata{AccessorID: "node:" + id}, want: true},
		{name: "bare node ID", lastDrain: &DrainMetadata{AccessorID: id}},
		{name: "no accessor", lastDrain: &DrainMetadata{AccessorID: ""}},
		{name: "rebalancer", lastDrain: &DrainMetadata{AccessorID: RebalancerAccessorID}},
		{name: "mark of another node", lastDrain: &DrainMetadata{AccessorID: "node:9b2f4e1d-6c3e-4d7f-8a8b-2e3d4c5b6f70"}},
		{name: "no last drain"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			n := &Node{ID: id, LastDrain: tc.lastDrain}
			must.Eq(t, tc.want, n.LastDrainIsSelf())
		})
	}
}

func TestNode_SelfDrainMarkApplies(t *testing.T) {
	ci.Parallel(t)

	const id = "8a1e3f0c-5b2d-4c6e-9f7a-1d2c3b4a5e6f"
	draining := &DrainStrategy{}
	cases := []struct {
		name string
		node *Node
		want bool
	}{
		{name: "not draining", node: &Node{ID: id}, want: true},
		{name: "not draining after an operator drain",
			node: &Node{ID: id, LastDrain: &DrainMetadata{AccessorID: "ops"}}, want: true},
		{name: "draining under its own mark",
			node: &Node{ID: id, DrainStrategy: draining, LastDrain: &DrainMetadata{AccessorID: "node:" + id}}, want: true},
		{name: "draining under an operator",
			node: &Node{ID: id, DrainStrategy: draining, LastDrain: &DrainMetadata{AccessorID: "ops"}}},
		{name: "draining under the rebalancer",
			node: &Node{ID: id, DrainStrategy: draining, LastDrain: &DrainMetadata{AccessorID: RebalancerAccessorID}}},
		{name: "draining with ACLs off",
			node: &Node{ID: id, DrainStrategy: draining, LastDrain: &DrainMetadata{AccessorID: ""}}},
		{name: "draining without a last drain", node: &Node{ID: id, DrainStrategy: draining}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			must.Eq(t, tc.want, tc.node.SelfDrainMarkApplies())
		})
	}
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

func TestNode_CheckRebalanceDrainUpdate(t *testing.T) {
	ci.Parallel(t)

	own := &DrainMetadata{AccessorID: RebalancerAccessorID, Meta: map[string]string{DrainMetaRebalance: "true"}}
	cases := []struct {
		name    string
		node    *Node
		start   bool
		refused bool
	}{
		{name: "start on an eligible node", node: &Node{SchedulingEligibility: NodeSchedulingEligible}, start: true},
		{
			name:  "start on a draining node",
			node:  &Node{SchedulingEligibility: NodeSchedulingIneligible, DrainStrategy: &DrainStrategy{}},
			start: true, refused: true,
		},
		{
			name:  "start on an ineligible node",
			node:  &Node{SchedulingEligibility: NodeSchedulingIneligible},
			start: true, refused: true,
		},
		{
			name: "start on a protected node",
			node: &Node{SchedulingEligibility: NodeSchedulingEligible,
				Meta: map[string]string{NodeMetaRebalanceProtect: "true"}},
			start: true, refused: true,
		},
		{
			name: "cancel of a running own drain",
			node: &Node{SchedulingEligibility: NodeSchedulingIneligible, DrainStrategy: &DrainStrategy{}, LastDrain: own},
		},
		{
			name: "cancel of a drain of an operator",
			node: &Node{SchedulingEligibility: NodeSchedulingIneligible, DrainStrategy: &DrainStrategy{},
				LastDrain: &DrainMetadata{AccessorID: "ops"}},
			refused: true,
		},
		{name: "cancel on a node that does not drain", node: &Node{LastDrain: own}, refused: true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			err := tc.node.CheckRebalanceDrainUpdate(tc.start)
			if tc.refused {
				must.ErrorIs(t, err, ErrRebalanceDrainChanged)
				return
			}
			must.NoError(t, err)
		})
	}
}

func TestNode_CheckRebalanceRestore(t *testing.T) {
	ci.Parallel(t)

	started := time.Unix(1_700_000_000, 0)
	event := func(subsystem, message string, at time.Time) *NodeEvent {
		return &NodeEvent{Subsystem: subsystem, Message: message, Timestamp: at}
	}
	set := event(NodeEventSubsystemDrain, NodeDrainEventDrainSet, started)
	completed := event(NodeEventSubsystemDrain, NodeDrainEventComplete, started.Add(time.Minute))
	// completedNode returns an ineligible node whose drain of the
	// rebalancer completed, with the events.
	completedNode := func(events ...*NodeEvent) *Node {
		return &Node{
			SchedulingEligibility: NodeSchedulingIneligible,
			LastDrain: &DrainMetadata{
				StartedAt:  started,
				Status:     DrainStatusComplete,
				AccessorID: RebalancerAccessorID,
				Meta:       map[string]string{DrainMetaRebalance: "true"},
			},
			Events: events,
		}
	}

	cases := []struct {
		name   string
		node   *Node
		reason string // the reason of RebalanceRestoreBlock
		ok     bool
	}{
		{name: "completed with its start and completion", node: completedNode(set, completed), ok: true},
		{
			name: "an operator marked it ineligible during the drain",
			node: completedNode(set,
				event(NodeEventSubsystemCluster, NodeEligibilityEventIneligible, started.Add(30*time.Second)), completed),
			reason: RebalanceRestoreReasonOperator,
		},
		{
			name: "an operator marked it ineligible after the completion",
			node: completedNode(set, completed,
				event(NodeEventSubsystemCluster, NodeEligibilityEventIneligible, started.Add(2*time.Minute))),
			reason: RebalanceRestoreReasonOperator,
		},
		{
			name:   "a change in the second the drain started",
			node:   completedNode(event(NodeEventSubsystemCluster, NodeEligibilityEventEligible, started), set, completed),
			reason: RebalanceRestoreReasonOperator,
		},
		{
			name: "a change before the drain started counts not",
			node: completedNode(event(NodeEventSubsystemCluster, NodeEligibilityEventIneligible, started.Add(-time.Second)),
				set, completed),
			ok: true,
		},
		{name: "the start is pruned", node: completedNode(completed), reason: RebalanceRestoreReasonNoCompletion},
		{name: "no completion", node: completedNode(set), reason: RebalanceRestoreReasonNoCompletion},
		{
			name: "eligible already",
			node: func() *Node {
				n := completedNode(set, completed)
				n.SchedulingEligibility = NodeSchedulingEligible
				return n
			}(),
		},
		{
			name: "draining again",
			node: func() *Node {
				n := completedNode(set, completed)
				n.DrainStrategy = &DrainStrategy{}
				return n
			}(),
		},
		{
			name: "the drain was canceled",
			node: func() *Node {
				n := completedNode(set, completed)
				n.LastDrain.Status = DrainStatusCanceled
				return n
			}(),
		},
		{
			name: "the last drain is an operator's",
			node: func() *Node {
				n := completedNode(set, completed)
				n.LastDrain.AccessorID = "ops"
				return n
			}(),
		},
		{name: "no drain", node: &Node{SchedulingEligibility: NodeSchedulingIneligible}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			err := tc.node.CheckRebalanceRestore()
			if tc.ok {
				must.NoError(t, err)
				must.True(t, tc.node.RebalanceRestorePending())
				must.Eq(t, "", tc.node.RebalanceRestoreBlock())
				return
			}
			must.ErrorIs(t, err, ErrRebalanceDrainChanged)
			if tc.reason != "" {
				must.True(t, tc.node.RebalanceRestorePending())
				must.Eq(t, tc.reason, tc.node.RebalanceRestoreBlock())
				must.StrContains(t, err.Error(), tc.reason)
			} else {
				must.False(t, tc.node.RebalanceRestorePending())
			}
		})
	}
}

func TestDesiredTransition_MigrateHintRoundTrip(t *testing.T) {
	ci.Parallel(t)

	dc, node, yes := "dc2", "node-7", true
	in := &DesiredTransition{Migrate: &yes, MigrateDatacenter: &dc, MigrateNode: &node, MigrateHintSoft: &yes}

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
		{"a group static port is no pin", &TaskGroup{Networks: Networks{{ReservedPorts: static}}}, nil},
		{"a task static port is no pin", withTask(&Resources{Networks: Networks{{ReservedPorts: static}}}), nil},
		{"a device is no pin", withTask(&Resources{Devices: ResourceDevices{{Name: "gpu"}}}), nil},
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
			[]string{"host volumes", "a sticky ephemeral disk that does not migrate"},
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
