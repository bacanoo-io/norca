// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package autoscaler

import (
	"errors"
	"fmt"
	"maps"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/bacanoo-io/norca/norca/norca/autoscaler/sdk"
	"github.com/bacanoo-io/norca/norca/norca/state"
	"github.com/bacanoo-io/norca/norca/norca/structs"
)

// Custom object targets (operator framework): a task group scaling policy
// can scale a custom object through its scale subresource instead of the
// group itself,
//
//	scaling {
//	  min = 1
//	  max = 7
//	  policy {
//	    target "custom-object" {
//	      kind      = "db.example.com/PostgresCluster"
//	      name      = "billing"
//	      namespace = "prod"   # defaults to the job's namespace
//	      dry-run   = "true"   # only record what would be done
//	    }
//	    check "cpu" { ... }
//	  }
//	}
//
// The checks are evaluated on the task group of the policy (typically a
// group the object's controller derives from the object), and the decision
// is written to the object's scale subresource; the controller then derives
// the group count from the object. The cooldown and the oscillation
// protection are derived from the object's event log, where every change
// of the scale is recorded, so they survive leader changes as for groups.

const (
	// TargetCustomObject is the name of the target block of policies that
	// scale a custom object.
	TargetCustomObject = "custom-object"

	targetKeyKind      = "kind"
	targetKeyName      = "name"
	targetKeyNamespace = "namespace"
	targetKeyDryRun    = "dry-run"

	// Reasons of the object log events written by the autoscaler besides
	// the "Scaled" events of the scale subresource.
	objectReasonSuspended = "ScalingSuspended"
	objectReasonDryRun    = "ScalingDryRun"
)

// ObjectScaler executes scaling actions on custom objects. On the server it
// is the internal CustomObject.Scale and CustomObject.RecordEvents RPCs,
// made with the autoscaler's system identity.
type ObjectScaler interface {
	ScaleObject(args *structs.CustomObjectScaleRequest) (*structs.CustomObjectScaleResponse, error)
	RecordObjectEvents(args *structs.CustomObjectEventsRequest) error

	// UpdateObjectStatus replaces the status of an object; the autoscaler
	// writes status.decision of a node group this way.
	UpdateObjectStatus(args *structs.CustomObjectStatusRequest) error
}

// objectTarget is a custom object scaled by a policy.
type objectTarget struct {
	group     string
	kind      string
	namespace string
	name      string

	// isDryRun is the dry-run key of the target block.
	isDryRun bool
}

func (o *objectTarget) String() string {
	return fmt.Sprintf("%s/%s/%s/%s", o.namespace, o.group, o.kind, o.name)
}

// ObjectTargetRef is the custom object a scaling policy scales instead of
// its task group.
type ObjectTargetRef struct {
	// Group and Kind make the kind reference "group/Kind".
	Group string
	Kind  string

	// Namespace is the namespace the target names: that of the target
	// block, or that of the policy's target when the block names none. An
	// object of a cluster-scoped kind is in no namespace, whatever it says.
	Namespace string

	Name string
}

// KindRef returns the "group/Kind" reference of the target's kind.
func (o *ObjectTargetRef) KindRef() string {
	return structs.ObjectKindRef(o.Group, o.Kind)
}

// PolicyObjectTarget returns the custom object a scaling policy scales: the
// object of its custom-object target block, or the node group a derived
// policy scales. It returns nil when the policy scales its task group, and an
// error when the target block is invalid.
func PolicyObjectTarget(p *structs.ScalingPolicy) (*ObjectTargetRef, error) {
	if p == nil {
		return nil, nil
	}
	o, err := objectTargetFromPolicy(p)
	if err != nil || o == nil {
		return nil, err
	}
	return &ObjectTargetRef{Group: o.group, Kind: o.kind, Namespace: o.namespace, Name: o.name}, nil
}

// JobTargetRef is a task group a scaling policy targets.
type JobTargetRef struct {
	Namespace string
	Job       string
	Group     string
}

// PolicyJobTargets returns the task groups a policy of a task group may
// target, as the policy document parser merges them: without a target block
// the Target the servers set; with one, each block's values over that Target
// (parseTarget), which the parser takes for the evaluated policy, so the
// short queries of the checks are completed with its group, and which an
// external engine may scale. Every block is returned, since the parser takes
// any one of several. A custom-object block, whose checks query the task
// group of the policy, a block that names no job and group, and the policy of
// a node group return none. An empty namespace is the default one.
func PolicyJobTargets(p *structs.ScalingPolicy) []JobTargetRef {
	if p == nil || p.Target[structs.ScalingTargetNodeGroup] != "" {
		return nil
	}
	var targets []*sdk.ScalingPolicyTarget
	if p.Policy[keyTarget] == nil {
		targets = append(targets, parseTarget(nil, p.Target))
	} else {
		blocks := parseBlocks(normalizeBlocks(p.Policy[keyTarget]))
		for _, name := range slices.Sorted(maps.Keys(blocks)) {
			if name != TargetCustomObject {
				targets = append(targets, parseTarget(normalizeBlocks(blocks[name]), p.Target))
			}
		}
	}
	var refs []JobTargetRef
	for _, t := range targets {
		if t == nil || !t.IsJobTaskGroupTarget() {
			continue
		}
		ref := JobTargetRef{
			Namespace: t.Config[sdk.TargetConfigKeyNamespace],
			Job:       t.Config[sdk.TargetConfigKeyJob],
			Group:     t.Config[sdk.TargetConfigKeyTaskGroup],
		}
		if ref.Namespace == "" {
			ref.Namespace = structs.DefaultNamespace
		}
		if !slices.Contains(refs, ref) {
			refs = append(refs, ref)
		}
	}
	return refs
}

// objectTargetFromPolicy returns the custom object target of a policy, nil
// if the policy scales its task group, or an error if the target block is
// invalid.
func objectTargetFromPolicy(p *structs.ScalingPolicy) (*objectTarget, error) {
	if name := p.Target[structs.ScalingTargetNodeGroup]; name != "" {
		return &objectTarget{group: structs.NodeScalingGroup, kind: structs.NodeGroupKind, name: name}, nil
	}
	raw, ok := p.Policy[keyTarget]
	if !ok {
		return nil, nil
	}
	blocks := parseBlocks(normalizeBlocks(raw))
	body, ok := blocks[TargetCustomObject]
	if !ok {
		return nil, nil
	}
	if len(blocks) > 1 {
		return nil, errors.New("policy.target: only one target block is allowed")
	}
	cfg := parseBlock(normalizeBlocks(body))
	if cfg == nil {
		return nil, fmt.Errorf("policy.target[%s]: invalid block", TargetCustomObject)
	}
	str := func(key string) string {
		s, _ := cfg[key].(string)
		return strings.TrimSpace(s)
	}

	kindRef, name := str(targetKeyKind), str(targetKeyName)
	group, kind, err := structs.ParseObjectKindRef(kindRef)
	if err != nil {
		return nil, fmt.Errorf("policy.target[%s].kind: %v", TargetCustomObject, err)
	}
	if name == "" {
		return nil, fmt.Errorf("policy.target[%s]: missing name", TargetCustomObject)
	}
	namespace := str(targetKeyNamespace)
	if namespace == "" {
		namespace = p.Target[structs.ScalingTargetNamespace]
	}
	if namespace == "" {
		namespace = structs.DefaultNamespace
	}
	// Read as the block of the other target is (parseTarget): a string or a
	// boolean.
	isDryRun := fmt.Sprint(cfg[targetKeyDryRun]) == "true"
	return &objectTarget{group: group, kind: kind, namespace: namespace, name: name, isDryRun: isDryRun}, nil
}

// readObjectTarget reads the state of a custom object target. A nil result
// means the object or its kind does not exist. The task group of the policy
// is read too, for the quota check.
func readObjectTarget(store *state.StateStore, key targetKey, o *objectTarget) (*targetState, error) {
	kind, err := store.ObjectKindByName(nil, o.group, o.kind)
	if err != nil {
		return nil, err
	}
	if kind == nil {
		return nil, nil
	}
	if kind.Scale == nil {
		return nil, fmt.Errorf("object kind %q has no scale subresource", kind.KindRef())
	}
	namespace := o.namespace
	if !kind.Namespaced {
		namespace = ""
	}
	obj, err := store.CustomObjectByName(nil, o.group, o.kind, namespace, o.name)
	if err != nil {
		return nil, err
	}
	if obj == nil {
		return nil, nil
	}

	// The observed count, if the status reports it, like the running
	// allocations of a group; the desired count otherwise.
	scale := structs.ScaleOf(kind, obj)
	count := scale.Replicas
	if scale.StatusReplicas != nil {
		count = *scale.StatusReplicas
	}

	t := &targetState{
		status:      &sdk.TargetStatus{Ready: !obj.Deleting(), Count: count, Meta: map[string]string{}},
		desired:     scale.Replicas,
		modifyIndex: obj.ModifyIndex,
		modified:    time.Unix(0, obj.ModifyTime),
	}

	if key.kind == "" {
		if job, err := store.JobByID(nil, key.namespace, key.job); err == nil && job != nil {
			t.job = job
			t.group = job.LookupTaskGroup(key.group)
		}
	}

	log, err := store.ObjectEventLog(nil, o.group, o.kind, namespace, o.name)
	if err != nil {
		return nil, err
	}
	if log != nil {
		t.events = objectScalingEvents(log.Events)
	}
	return t, nil
}

// objectScalingEvents converts the scaling entries of an object's event log
// into scaling events, newest first, so the cooldown and the oscillation
// protection work as for task groups.
func objectScalingEvents(events []*structs.ObjectEvent) []*structs.ScalingEvent {
	var out []*structs.ScalingEvent
	for i := len(events) - 1; i >= 0; i-- {
		e := events[i]
		meta := make(map[string]interface{}, len(e.Meta))
		for k, v := range e.Meta {
			meta[k] = v
		}
		se := &structs.ScalingEvent{
			Time:    e.LastTime,
			Message: e.Message,
			Meta:    meta,
		}
		switch {
		case e.Reason == structs.ObjectScaleReason:
			count, err1 := strconv.ParseInt(e.Meta[structs.ObjectEventMetaCount], 10, 64)
			prev, err2 := strconv.ParseInt(e.Meta[structs.ObjectEventMetaPreviousCount], 10, 64)
			if err1 != nil || err2 != nil {
				continue
			}
			se.Count = &count
			se.PreviousCount = prev
		case e.Meta[metaKeySuspendedUntil] != "":
			se.Error = true
		default:
			continue
		}
		out = append(out, se)
	}
	return out
}
