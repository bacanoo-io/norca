// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package autoscaler

import (
	"fmt"
	"math"
	"reflect"
	"strconv"
	"sync"
	"testing"
	"time"

	"github.com/bacanoo-io/norca/norca/ci"
	"github.com/bacanoo-io/norca/norca/norca/metricsstore"
	"github.com/bacanoo-io/norca/norca/norca/state"
	"github.com/bacanoo-io/norca/norca/norca/structs"
	"github.com/shoenig/test/must"
)

// fakeObjectScaler emulates the scale subresource and the event log of
// custom objects on the state store.
type fakeObjectScaler struct {
	t     *testing.T
	l     sync.Mutex
	store *state.StateStore
	clock *fakeClock
	index uint64
	reqs  []*structs.CustomObjectScaleRequest

	statusWrites int
	fieldWrites  map[string]int // those that change a field of the status
	isBusy       bool           // another writer is faster each time
}

func (f *fakeObjectScaler) object(group, kind, ns, name string) (*structs.ObjectKind, *structs.CustomObject) {
	k, err := f.store.ObjectKindByName(nil, group, kind)
	must.NoError(f.t, err)
	obj, err := f.store.CustomObjectByName(nil, group, kind, ns, name)
	must.NoError(f.t, err)
	return k, obj
}

func (f *fakeObjectScaler) ScaleObject(args *structs.CustomObjectScaleRequest) (*structs.CustomObjectScaleResponse, error) {
	f.l.Lock()
	defer f.l.Unlock()
	f.reqs = append(f.reqs, args)

	kind, obj := f.object(args.Group, args.Kind, args.Namespace, args.Name)
	prev := structs.ScaleOf(kind, obj).Replicas
	next := obj.Copy()
	must.NoError(f.t, structs.SetObjectPathValue(next, kind.Scale.SpecPath, float64(args.Replicas)))
	next.Generation++
	f.index++
	must.NoError(f.t, f.store.UpsertCustomObject(structs.MsgTypeTestSetup, f.index, next, obj.ModifyIndex))

	meta := map[string]string{
		structs.ObjectEventMetaCount:         strconv.FormatInt(args.Replicas, 10),
		structs.ObjectEventMetaPreviousCount: strconv.FormatInt(prev, 10),
	}
	for k, v := range args.Meta {
		meta[k] = v
	}
	f.index++
	must.NoError(f.t, f.store.AppendObjectEvents(structs.MsgTypeTestSetup, f.index, &structs.CustomObjectEventsStateRequest{
		Group: args.Group, Kind: args.Kind, Namespace: args.Namespace, Name: args.Name, ObjectID: obj.ID,
		Events: []*structs.ObjectEvent{{Reason: structs.ObjectScaleReason, Message: args.Message, Meta: meta}},
		Time:   f.clock.Now().UnixNano(),
	}))
	return &structs.CustomObjectScaleResponse{}, nil
}

func (f *fakeObjectScaler) UpdateObjectStatus(args *structs.CustomObjectStatusRequest) error {
	f.l.Lock()
	defer f.l.Unlock()
	_, obj := f.object(args.Group, args.Kind, args.Namespace, args.Name)
	if f.isBusy || args.CAS != nil && *args.CAS != obj.ModifyIndex {
		return fmt.Errorf("cas: object was changed")
	}
	f.statusWrites++
	if f.fieldWrites == nil {
		f.fieldWrites = map[string]int{}
	}
	for _, key := range []string{"conditions", refusalKey, waitsKey} {
		if !reflect.DeepEqual(obj.Status[key], args.Status[key]) {
			f.fieldWrites[key]++
		}
	}
	next := obj.Copy()
	next.Status = structs.CopyObjectMap(args.Status)
	f.index++
	return f.store.UpsertCustomObject(structs.MsgTypeTestSetup, f.index, next, obj.ModifyIndex)
}

func (f *fakeObjectScaler) RecordObjectEvents(args *structs.CustomObjectEventsRequest) error {
	f.l.Lock()
	defer f.l.Unlock()
	_, obj := f.object(args.Group, args.Kind, args.Namespace, args.Name)
	f.index++
	return f.store.AppendObjectEvents(structs.MsgTypeTestSetup, f.index, &structs.CustomObjectEventsStateRequest{
		Group: args.Group, Kind: args.Kind, Namespace: args.Namespace, Name: args.Name, ObjectID: obj.ID,
		Events: args.Events, Time: f.clock.Now().UnixNano(),
	})
}

func (f *fakeObjectScaler) requests() []*structs.CustomObjectScaleRequest {
	f.l.Lock()
	defer f.l.Unlock()
	return append([]*structs.CustomObjectScaleRequest(nil), f.reqs...)
}

func objectTargetDoc(name string) map[string]interface{} {
	return targetValuePolicy(map[string]interface{}{
		"target": []interface{}{
			map[string]interface{}{
				TargetCustomObject: []interface{}{
					map[string]interface{}{"kind": "db.example.com/PostgresCluster", "name": name},
				},
			},
		},
	})
}

func newObjectHarness(t *testing.T) (*harness, *fakeObjectScaler) {
	return newObjectHarnessDoc(t, objectTargetDoc("billing"))
}

// newObjectHarnessDoc is newObjectHarness with the policy document doc.
func newObjectHarnessDoc(t *testing.T, doc map[string]interface{}) (*harness, *fakeObjectScaler) {
	h := newHarness(t, structs.ScalingPolicyEngineBuiltin, doc, nil)
	objects := &fakeObjectScaler{t: t, store: h.store, clock: h.clock, index: 5000}
	h.deps.ObjectScaler = objects

	must.NoError(t, h.store.UpsertObjectKind(structs.MsgTypeTestSetup, 4000, &structs.ObjectKind{
		Group: "db.example.com", Kind: "PostgresCluster", Namespaced: true, Schema: `{"type":"object"}`,
		Scale: &structs.ObjectKindScale{SpecPath: "spec.replicas", StatusPath: "status.readyReplicas"},
	}))
	must.NoError(t, h.store.UpsertCustomObject(structs.MsgTypeTestSetup, 4001, &structs.CustomObject{
		ID: "pg-id", Group: "db.example.com", Kind: "PostgresCluster", Namespace: h.job.Namespace, Name: "billing",
		Generation: 1, Spec: map[string]any{"replicas": float64(2)},
	}, 0))
	h.newRunner()
	return h, objects
}

func TestAutoscaler_ObjectTarget(t *testing.T) {
	ci.Parallel(t)
	h, objects := newObjectHarness(t)

	// The policy's checks run on its group (fake APM at twice the target);
	// the decision goes to the object's scale subresource.
	must.NoError(t, h.evaluate())
	reqs := objects.requests()
	must.Len(t, 1, reqs)
	must.Eq(t, int64(4), reqs[0].Replicas)
	must.Eq(t, "billing", reqs[0].Name)
	must.Eq(t, h.job.Namespace, reqs[0].Namespace)
	must.Eq(t, structs.ScalingPolicyEngineBuiltin, reqs[0].Meta[metaKeyEngine])
	must.Len(t, 0, h.scaler.requests())

	obj, err := h.store.CustomObjectByName(nil, "db.example.com", "PostgresCluster", h.job.Namespace, "billing")
	must.NoError(t, err)
	must.Eq[any](t, float64(4), obj.Spec["replicas"])

	// The cooldown is derived from the object's event log, so a new leader
	// respects it.
	h.newRunner()
	h.clock.Advance(30 * time.Second)
	must.NoError(t, h.evaluate())
	must.Len(t, 1, objects.requests())

	// After the cooldown the observed count (the status) is the base.
	h.clock.Advance(time.Minute)
	status := obj.Copy()
	status.Status = map[string]any{"readyReplicas": float64(3)}
	must.NoError(t, h.store.UpsertCustomObject(structs.MsgTypeTestSetup, 4100, status, obj.ModifyIndex))
	must.NoError(t, h.evaluate())
	reqs = objects.requests()
	must.Len(t, 2, reqs)
	must.Eq(t, int64(6), reqs[1].Replicas)
}

func TestAutoscaler_ObjectTargetNotReady(t *testing.T) {
	ci.Parallel(t)
	h, objects := newObjectHarness(t)

	// An object being deleted is not scaled.
	obj, err := h.store.CustomObjectByName(nil, "db.example.com", "PostgresCluster", h.job.Namespace, "billing")
	must.NoError(t, err)
	deleting := obj.Copy()
	deleting.DeletionTime = 1
	must.NoError(t, h.store.UpsertCustomObject(structs.MsgTypeTestSetup, 4100, deleting, obj.ModifyIndex))
	must.NoError(t, h.evaluate())
	must.Len(t, 0, objects.requests())

	// A missing object is skipped.
	must.NoError(t, h.store.DeleteCustomObject(structs.MsgTypeTestSetup, 4101, "db.example.com", "PostgresCluster", h.job.Namespace, "billing", 0))
	must.NoError(t, h.evaluate())
	must.Len(t, 0, objects.requests())
}

func TestAutoscaler_ObjectTargetOscillation(t *testing.T) {
	ci.Parallel(t)
	h, objects := newObjectHarness(t)

	// Earlier scaling decisions in alternating directions, recorded in the
	// object's event log.
	_, obj := objects.object("db.example.com", "PostgresCluster", h.job.Namespace, "billing")
	for i, step := range [][2]int64{{2, 4}, {4, 2}, {2, 4}} {
		h.index++
		must.NoError(t, h.store.AppendObjectEvents(structs.MsgTypeTestSetup, h.index, &structs.CustomObjectEventsStateRequest{
			Group: "db.example.com", Kind: "PostgresCluster", Namespace: h.job.Namespace, Name: "billing", ObjectID: obj.ID,
			Events: []*structs.ObjectEvent{{Reason: structs.ObjectScaleReason, Message: strconv.Itoa(i), Meta: map[string]string{
				structs.ObjectEventMetaPreviousCount: strconv.FormatInt(step[0], 10),
				structs.ObjectEventMetaCount:         strconv.FormatInt(step[1], 10),
				metaKeyEngine:                        structs.ScalingPolicyEngineBuiltin,
			}}},
			Time: h.clock.Now().Add(-9 * time.Minute).Add(time.Duration(i) * time.Minute).UnixNano(),
		}))
	}

	// The next change of direction suspends the policy and records a
	// warning in the log instead of scaling.
	h.apm.value = 10
	must.NoError(t, h.evaluate())
	must.Len(t, 0, objects.requests())
	log, err := h.store.ObjectEventLog(nil, "db.example.com", "PostgresCluster", h.job.Namespace, "billing")
	must.NoError(t, err)
	last := log.Events[len(log.Events)-1]
	must.Eq(t, objectReasonSuspended, last.Reason)
	must.Eq(t, structs.ObjectEventTypeWarning, last.Type)

	// The suspension survives a leader change.
	h.newRunner()
	h.apm.value = 100
	must.NoError(t, h.evaluate())
	must.Len(t, 0, objects.requests())
}

func TestAutoscaler_ObjectTargetValidation(t *testing.T) {
	ci.Parallel(t)

	p := &structs.ScalingPolicy{
		Type:    structs.ScalingPolicyTypeHorizontal,
		Target:  map[string]string{structs.ScalingTargetNamespace: "prod", structs.ScalingTargetJob: "j", structs.ScalingTargetGroup: "g"},
		Policy:  objectTargetDoc("billing"),
		Enabled: true,
		Max:     5,
	}
	o, err := objectTargetFromPolicy(p)
	must.NoError(t, err)
	must.Eq(t, &objectTarget{group: "db.example.com", kind: "PostgresCluster", namespace: "prod", name: "billing"}, o)

	// Other targets are task group targets.
	p.Policy = targetValuePolicy(nil)
	o, err = objectTargetFromPolicy(p)
	must.NoError(t, err)
	must.Nil(t, o)

	p.Policy = objectTargetDoc("")
	must.ErrorContains(t, ValidatePolicy(p, nil), "missing name")
}

const reportedObjectTarget = "db.example.com/PostgresCluster/billing"

// reportedObjectUsageHarness returns the harness of reportedObjectHarness with
// its usage collector, and no report.
func reportedObjectUsageHarness(t *testing.T, name string) (*harness, *fakeObjectScaler, *usageCollector) {
	t.Helper()

	doc := usagePolicy(name, 5)
	doc["target"] = objectTargetDoc("billing")["target"]
	h, objects := newObjectHarnessDoc(t, doc)
	h.updatePolicy(func(p *structs.ScalingPolicy) { p.Min, p.Max = 1, 7 })
	return h, objects, h.withUsage(time.Minute)
}

// reportedObjectHarness returns a harness whose policy scales the object
// billing from the reported value replication_lag_seconds against a target of
// 5, with a collector that takes reports, and a function that hands the
// collector a report of the value for the object and one for the group.
func reportedObjectHarness(t *testing.T, name string) (*harness, *fakeObjectScaler, func(object, group float64)) {
	t.Helper()

	h, objects, c := reportedObjectUsageHarness(t, name)
	return h, objects, func(object, group float64) {
		now := h.clock.Now()
		values := func(v float64) map[string]float64 { return map[string]float64{"replication_lag_seconds": v} }
		c.recordReported(now, &structs.ReportedMetrics{
			Namespace: h.job.Namespace, Target: structs.MetricsTarget{Object: reportedObjectTarget},
			Values: values(object), At: now, Server: "srv",
		})
		c.recordReported(now, &structs.ReportedMetrics{
			Namespace: h.job.Namespace,
			Target:    structs.MetricsTarget{Job: h.job.ID, Group: h.job.TaskGroups[0].Name},
			Values:    values(group), At: now, Server: "srv",
		})
	}
}

// A policy that scales an object reads the value reported for the object: 15
// against a target of 5 asks for three times the 2 replicas, 6, and nothing
// is written to the task group.
func TestAutoscaler_ObjectReportedScales(t *testing.T) {
	ci.Parallel(t)

	h, objects, report := reportedObjectHarness(t, "reported.replication_lag_seconds")
	// The value of the group says 1: it must not be the one that is read.
	report(15, 1)
	must.NoError(t, h.evaluate())

	reqs := objects.requests()
	must.Len(t, 1, reqs)
	must.Eq(t, int64(6), reqs[0].Replicas)
	must.Eq(t, "billing", reqs[0].Name)
	must.Len(t, 0, h.scaler.requests())
}

// The group.reported name of the same policy reads the value of the group.
func TestAutoscaler_ObjectGroupReportedScales(t *testing.T) {
	ci.Parallel(t)

	h, objects, report := reportedObjectHarness(t, "group.reported.replication_lag_seconds")
	report(1, 10)
	must.NoError(t, h.evaluate())

	reqs := objects.requests()
	must.Len(t, 1, reqs)
	must.Eq(t, int64(4), reqs[0].Replicas)
}

func TestUsageAPM_ObjectPolicyReported(t *testing.T) {
	ci.Parallel(t)

	clock := &fakeClock{now: time.Unix(1_700_000_000, 0)}
	c := newUsageCollector()
	c.setActive(true, 5*time.Minute, clock.Now())
	group := webKey("api")
	object := &objectTarget{group: "db.example.com", kind: "PostgresCluster", namespace: "default", name: "billing"}
	msg := func(m structs.MetricsTarget, v float64) *structs.ReportedMetrics {
		return &structs.ReportedMetrics{Namespace: "default", Target: m, Values: map[string]float64{"lag": v},
			At: clock.Now(), Server: "srv"}
	}
	c.recordReported(clock.Now(), msg(structs.MetricsTarget{Object: reportedObjectTarget}, 15))
	c.recordReported(clock.Now(), msg(structs.MetricsTarget{Job: "api", Group: "web"}, 3))
	c.recordReported(clock.Now(), msg(structs.MetricsTarget{Job: "other", Group: "web"}, 9))

	read := func(apm *usageAPM, q string) (float64, error) { return queryReportedValue(apm, clock, q) }
	apm := reportedAPM(c, clock, 10*time.Second)
	apm.target = group
	apm.object = object

	v, err := read(apm, "reported.lag")
	must.NoError(t, err)
	must.Eq(t, 15.0, v)
	v, err = read(apm, "group.reported.lag")
	must.NoError(t, err)
	must.Eq(t, 3.0, v)

	// The canonical form of the query names the group of the policy; a
	// suffix that names another group reads that group.
	v, err = read(apm, "reported.lag/web/api@default")
	must.NoError(t, err)
	must.Eq(t, 15.0, v)
	v, err = read(apm, "reported.lag/web/other@default")
	must.NoError(t, err)
	must.Eq(t, 9.0, v)

	// A policy without an object reads the group for both names.
	plain := reportedAPM(c, clock, 10*time.Second)
	plain.target = group
	v, err = read(plain, "reported.lag")
	must.NoError(t, err)
	must.Eq(t, 3.0, v)

	// An object that has no value is no data.
	apm.object = &objectTarget{group: "db.example.com", kind: "PostgresCluster", namespace: "default", name: "orders"}
	_, err = read(apm, "reported.lag")
	must.ErrorIs(t, err, errNoReportedValue)
}

func TestScaledObjectKeys(t *testing.T) {
	ci.Parallel(t)

	h, _ := newObjectHarness(t)
	policy := func(mutate func(p *structs.ScalingPolicy)) *structs.ScalingPolicy {
		p := &structs.ScalingPolicy{
			Type:    structs.ScalingPolicyTypeHorizontal,
			Target:  map[string]string{structs.ScalingTargetNamespace: h.job.Namespace, structs.ScalingTargetJob: "j", structs.ScalingTargetGroup: "g"},
			Policy:  objectTargetDoc("billing"),
			Enabled: true,
			Max:     5,
		}
		mutate(p)
		return p
	}

	got := ScaledObjectKeys(nil, h.store, policy(func(*structs.ScalingPolicy) {}))
	must.Eq(t, []metricsstore.ObjectKey{{Namespace: h.job.Namespace, Kind: "db.example.com/PostgresCluster", Name: "billing"}}, got)

	must.SliceEmpty(t, ScaledObjectKeys(nil, h.store, policy(func(p *structs.ScalingPolicy) { p.Enabled = false })))
	must.SliceEmpty(t, ScaledObjectKeys(nil, h.store, policy(func(p *structs.ScalingPolicy) { p.Policy = targetValuePolicy(nil) })))
	must.SliceEmpty(t, ScaledObjectKeys(nil, h.store, nil))

	// The objects of a cluster-scoped kind have no namespace.
	must.NoError(t, h.store.UpsertObjectKind(structs.MsgTypeTestSetup, 4500, &structs.ObjectKind{
		Group: "db.example.com", Kind: "Region", Namespaced: false, Schema: `{"type":"object"}`,
		Scale: &structs.ObjectKindScale{SpecPath: "spec.replicas"},
	}))
	got = ScaledObjectKeys(nil, h.store, policy(func(p *structs.ScalingPolicy) {
		p.Policy = map[string]interface{}{"target": []interface{}{map[string]interface{}{
			TargetCustomObject: []interface{}{map[string]interface{}{"kind": "db.example.com/Region", "name": "eu"}},
		}}}
	}))
	must.Eq(t, []metricsstore.ObjectKey{{Kind: "db.example.com/Region", Name: "eu"}}, got)
}

func TestPolicyObjectTarget(t *testing.T) {
	ci.Parallel(t)

	policy := func(target map[string]interface{}) *structs.ScalingPolicy {
		p := &structs.ScalingPolicy{
			Type:   structs.ScalingPolicyTypeHorizontal,
			Target: map[string]string{structs.ScalingTargetNamespace: "prod", structs.ScalingTargetJob: "j", structs.ScalingTargetGroup: "g"},
			Policy: targetValuePolicy(nil),
		}
		if target != nil {
			p.Policy["target"] = []interface{}{map[string]interface{}{TargetCustomObject: []interface{}{target}}}
		}
		return p
	}

	tests := []struct {
		name     string
		policy   *structs.ScalingPolicy
		expected *ObjectTargetRef
		err      string
	}{
		{name: "nil policy"},
		{name: "group target", policy: policy(nil)},
		{
			name:     "namespace of the block",
			policy:   policy(map[string]interface{}{"kind": "db.example.com/PostgresCluster", "name": "billing", "namespace": "other"}),
			expected: &ObjectTargetRef{Group: "db.example.com", Kind: "PostgresCluster", Namespace: "other", Name: "billing"},
		},
		{
			name:     "namespace of the policy target",
			policy:   policy(map[string]interface{}{"kind": "db.example.com/PostgresCluster", "name": "billing"}),
			expected: &ObjectTargetRef{Group: "db.example.com", Kind: "PostgresCluster", Namespace: "prod", Name: "billing"},
		},
		{
			name:   "invalid kind",
			policy: policy(map[string]interface{}{"kind": "PostgresCluster", "name": "billing"}),
			err:    "policy.target[custom-object].kind",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := PolicyObjectTarget(tt.policy)
			if tt.err != "" {
				must.ErrorContains(t, err, tt.err)
				return
			}
			must.NoError(t, err)
			must.Eq(t, tt.expected, got)
		})
	}
	ref := &ObjectTargetRef{Group: "db.example.com", Kind: "PostgresCluster"}
	must.Eq(t, "db.example.com/PostgresCluster", ref.KindRef())
}

func objectSeed(start time.Time, key metricsstore.ObjectKey, values map[string]structs.TaskGroupUsageValue) UsageSeed {
	return UsageSeed{
		At:      start.Add(-40 * time.Second),
		End:     start.Add(-10 * time.Second),
		Objects: map[metricsstore.ObjectKey]map[string]structs.TaskGroupUsageValue{key: values},
	}
}

// The values the store has for an object are seeded like those of a group: a
// seed alone (no group usage) creates the target, the value is current from
// the end of its interval for the default time to live, and a value that is
// not usable is left out.
func TestUsageCollector_SeedObjectReported(t *testing.T) {
	ci.Parallel(t)

	start := time.Unix(1_700_000_000, 0)
	clock := &fakeClock{now: start}
	c := newUsageCollector()
	c.setActive(true, 5*time.Minute, start)
	apm := reportedAPM(c, clock, 10*time.Second)
	apm.target = webKey("api")
	apm.object = &objectTarget{group: "db.example.com", kind: "PostgresCluster", namespace: "default", name: "billing"}

	key := metricsstore.ObjectKey{Namespace: "default", Kind: "db.example.com/PostgresCluster", Name: "billing"}
	seed := objectSeed(start, key, map[string]structs.TaskGroupUsageValue{"lag": {Avg: 7, Max: 9}})
	must.Eq(t, 1, c.seed(start, time.Time{}, []UsageSeed{seed}))
	must.Eq(t, 1, c.numGroups())

	v, err := queryReportedValue(apm, clock, "reported.lag")
	must.NoError(t, err)
	must.Eq(t, 7.0, v)
	// The group of the policy has no value of that name.
	_, err = queryReportedValue(apm, clock, "group.reported.lag")
	must.ErrorIs(t, err, errNoReportedValue)

	clock.Advance(19 * time.Second)
	_, err = queryReportedValue(apm, clock, "reported.lag")
	must.NoError(t, err)
	clock.Advance(time.Second)
	_, err = queryReportedValue(apm, clock, "reported.lag")
	must.ErrorIs(t, err, errNoReportedValue)

	bad := newUsageCollector()
	bad.setActive(true, 5*time.Minute, start)
	seed = objectSeed(start, key, map[string]structs.TaskGroupUsageValue{"lag": {Avg: math.NaN()}, "Bad": {Avg: 1}})
	must.Eq(t, 0, bad.seed(start, time.Time{}, []UsageSeed{seed}))
	// A seed that takes nothing leaves no empty entry behind.
	must.Eq(t, 0, bad.numGroups())
}

// After a leader change the policy of an object scales from the seeded value:
// without it the check has no data and nothing is scaled or told.
func TestAutoscaler_ObjectReportedSeededNoNoData(t *testing.T) {
	ci.Parallel(t)

	rec := &eventRecorder{}
	h, objects, _ := reportedObjectUsageHarness(t, "reported.replication_lag_seconds")
	h.deps.PublishEvent = rec.publish
	h.withUsage(time.Minute)

	// Nothing seeded: no data.
	_ = h.evaluate()
	must.Len(t, 0, objects.requests())
	must.Len(t, 1, noDataEvents(rec))

	// The values of the previous leader are seeded: 15 asks for 6 replicas.
	rec2 := &eventRecorder{}
	h.deps.PublishEvent = rec2.publish
	c := h.withUsage(5 * time.Minute)
	now := h.clock.Now()
	key := metricsstore.ObjectKey{Namespace: h.job.Namespace, Kind: "db.example.com/PostgresCluster", Name: "billing"}
	h.clock.Advance(time.Minute)
	must.Eq(t, 1, c.seed(h.clock.Now(), time.Time{}, []UsageSeed{{
		At: now.Add(-20 * time.Second), End: h.clock.Now().Add(-5 * time.Second),
		Objects: map[metricsstore.ObjectKey]map[string]structs.TaskGroupUsageValue{
			key: {"replication_lag_seconds": {Avg: 15, Max: 15}},
		},
	}}))
	must.NoError(t, h.evaluate())
	must.Len(t, 0, noDataEvents(rec2))
	reqs := objects.requests()
	must.Len(t, 1, reqs)
	must.Eq(t, int64(6), reqs[0].Replicas)
}

// A policy of a custom object with a check without a value keeps the scale of
// the object, as for a task group; a scale over the maximum still comes down
// to the maximum, and no further.
func TestAutoscaler_ObjectTargetMissingCheck(t *testing.T) {
	ci.Parallel(t)

	for _, tt := range []struct {
		name     string
		replicas float64
		value    float64 // of the check with a value, against a target of 50
		expected []int64
		hold     string
	}{
		// 8 * 10/50 = 1.6, so 2.
		{name: "held", replicas: 8, value: 10, hold: HoldNoData},
		// 8 * 60/50 = 9.6, so 10.
		{name: "raised", replicas: 8, value: 60, expected: []int64{10}},
		// 14 * 10/50 = 2.8, so 3; the maximum is 10.
		{name: "over the maximum", replicas: 14, value: 10, expected: []int64{10}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			doc := objectTargetDoc("billing")
			checks := doc["check"].([]interface{})
			doc["check"] = append(checks, map[string]interface{}{
				"lag": []interface{}{aliasCheck("lag", "q", "target-value", map[string]interface{}{"target": 5})},
			})
			h, objects := newObjectHarnessDoc(t, doc)
			obj, err := h.store.CustomObjectByName(nil, "db.example.com", "PostgresCluster", h.job.Namespace, "billing")
			must.NoError(t, err)
			obj = obj.Copy()
			obj.Spec["replicas"] = tt.replicas
			obj.Status = map[string]any{"readyReplicas": tt.replicas}
			must.NoError(t, h.store.UpsertCustomObject(structs.MsgTypeTestSetup, 4100, obj, obj.ModifyIndex))
			h.apm.value = tt.value
			aliasRunner(h, map[string]*fakeAPM{"lag": {clock: h.clock, err: errNoUsage}})

			must.NoError(t, h.evaluate())
			var got []int64
			for _, r := range objects.requests() {
				got = append(got, r.Replicas)
			}
			must.Eq(t, tt.expected, got)
			must.Eq(t, tt.hold, aliasStatus(h).HoldReason, must.Sprintf("status %+v", aliasStatus(h)))
		})
	}
}

// A check of a custom object with metric_scope = "group" uses the value as
// measured: 8 replicas are asked for and 4 are ready.
func TestAutoscaler_ObjectTargetMetricScope(t *testing.T) {
	ci.Parallel(t)

	for _, tt := range []struct {
		scope    string
		expected []int64
	}{{scope: ""}, {scope: "instance"}, {scope: "group", expected: []int64{9}}} {
		t.Run("scope "+tt.scope, func(t *testing.T) {
			check := aliasCheck("fake", "q", "threshold", map[string]interface{}{
				"lower_bound": 0.3, "delta": 1, "within_bounds_trigger": 1})
			if tt.scope != "" {
				check["metric_scope"] = tt.scope
			}
			doc := objectTargetDoc("billing")
			doc["check"] = []interface{}{map[string]interface{}{"latency": []interface{}{check}}}
			h, objects := newObjectHarnessDoc(t, doc)
			obj, err := h.store.CustomObjectByName(nil, "db.example.com", "PostgresCluster", h.job.Namespace, "billing")
			must.NoError(t, err)
			obj = obj.Copy()
			obj.Spec["replicas"] = float64(8)
			obj.Status = map[string]any{"readyReplicas": float64(4)}
			must.NoError(t, h.store.UpsertCustomObject(structs.MsgTypeTestSetup, 4100, obj, obj.ModifyIndex))
			h.apm.value = 0.4

			must.NoError(t, h.evaluate())
			var got []int64
			for _, r := range objects.requests() {
				got = append(got, r.Replicas)
			}
			must.Eq(t, tt.expected, got, must.Sprintf("status %+v", aliasStatus(h)))
		})
	}
}
