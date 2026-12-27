// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package controller_test

import (
	"bytes"
	"context"
	"log/slog"
	"testing"
	"time"

	"github.com/bacanoo-io/norca/norca/api"
	"github.com/bacanoo-io/norca/norca/controller"
	"github.com/bacanoo-io/norca/norca/controller/fake"
	"github.com/shoenig/test/must"
)

func TestLifecycle_Finalizers(t *testing.T) {
	b := fake.New()
	objects, err := controller.NewNativeObjects(widgetKind, b)
	must.NoError(t, err)
	ctx := context.Background()

	obj, err := objects.Create(ctx, &controller.Object{Key: controller.ObjectKey{Namespace: "default", Name: "a"}})
	must.NoError(t, err)
	obj, err = objects.AddFinalizer(ctx, obj, "example.com/x")
	must.NoError(t, err)
	must.Eq(t, []string{"example.com/x"}, obj.Finalizers)

	// A spec update keeps the finalizer.
	obj.Spec = []byte(`{"size":2}`)
	obj, err = objects.Update(ctx, obj)
	must.NoError(t, err)
	must.True(t, obj.HasFinalizer("example.com/x"))

	// The deletion marks the object; the default predicate reconciles it.
	b.RemoveObject(widgetKind, "default", "a")
	marked, err := objects.Get(ctx, obj.Key)
	must.NoError(t, err)
	must.True(t, marked.Deleting())
	must.True(t, controller.SpecChanged(obj, marked))

	_, err = objects.RemoveFinalizer(ctx, marked, "example.com/x")
	must.NoError(t, err)
	_, err = objects.Get(ctx, obj.Key)
	must.ErrorIs(t, err, controller.ErrNotFound)

	// Variables storage has no finalizers.
	vars, err := controller.NewObjects(widgetKind, b)
	must.NoError(t, err)
	_, err = vars.AddFinalizer(ctx, obj, "example.com/y")
	must.ErrorIs(t, err, controller.ErrUnsupported)
	must.NoError(t, vars.RecordEvent(ctx, obj.Key, controller.EventTypeNormal, "Ignored", ""))
}

func TestLifecycle_EventRecorder(t *testing.T) {
	b := fake.New()
	objects, err := controller.NewNativeObjects(widgetKind, b)
	must.NoError(t, err)
	ctx := context.Background()
	key := controller.ObjectKey{Namespace: "default", Name: "a"}
	_, err = objects.Create(ctx, &controller.Object{Key: key})
	must.NoError(t, err)

	rec := controller.NewEventRecorder(objects, time.Hour)
	rec.Event(ctx, key, controller.EventTypeNormal, "Reconciled", "ok")
	rec.Event(ctx, key, controller.EventTypeNormal, "Reconciled", "ok")
	must.Eq(t, 1, b.Calls("RecordObjectEvents"))
	rec.Event(ctx, key, controller.EventTypeWarning, "Failed", "boom")
	rec.Event(ctx, key, controller.EventTypeNormal, "Reconciled", "ok")
	must.Eq(t, 3, b.Calls("RecordObjectEvents"))

	events := b.ObjectEvents(widgetKind, "default", "a")
	must.Len(t, 3, events)
	must.Eq(t, "Failed", events[1].Reason)

	// Missing objects are not an error.
	rec.Event(ctx, controller.ObjectKey{Namespace: "default", Name: "missing"}, controller.EventTypeNormal, "X", "")
}

func TestLifecycle_OwnersAndAdoption(t *testing.T) {
	b := fake.New()
	ctx := context.Background()
	owner := &controller.Object{Kind: widgetKind, Key: controller.ObjectKey{Namespace: "default", Name: "o"}, ID: "id-o"}

	job := api.NewServiceJob("j", "j", "global", 50)
	controller.SetOwner(job, owner)
	controller.SetManagedBy(job, "workload:default/ctrl")
	must.Eq(t, widgetKind.String(), job.Meta[controller.OwnerKindMetaKey])
	must.Eq(t, "workload:default/ctrl", job.Meta[api.JobMetaManagedBy])
	must.True(t, controller.IsOwnedBy(job.Meta, owner))
	key, ok := controller.OwnerFromMeta(widgetKind, job.Meta)
	must.True(t, ok)
	must.Eq(t, owner.Key, key)

	// Groups differing only in dots and dashes have distinct owner
	// references, even without the owner kind.
	other := controller.Kind{Group: "example-com", Kind: widgetKind.Kind}
	_, ok = controller.OwnerFromMeta(other, job.Meta)
	must.False(t, ok)
	otherOwner := &controller.Object{Kind: other, Key: owner.Key}
	must.NotEq(t, controller.OwnerRef(owner), controller.OwnerRef(otherOwner))
	delete(job.Meta, controller.OwnerKindMetaKey)
	_, ok = controller.OwnerFromMeta(other, job.Meta)
	must.False(t, ok)
	must.False(t, controller.IsOwnedBy(job.Meta, otherOwner))
	controller.SetOwner(job, owner)

	// Objects owned by objects.
	child := &controller.Object{Kind: widgetKind, Key: controller.ObjectKey{Namespace: "default", Name: "c"}}
	controller.SetObjectOwner(child, owner)
	controller.SetObjectOwner(child, owner)
	must.Len(t, 1, child.Owners)
	must.True(t, controller.IsObjectOwnedBy(child, owner))

	// Adoption: owned jobs are found, unowned jobs matching the selector
	// get the owner reference, others are left alone.
	b.PutJob(job)
	legacy := api.NewServiceJob("legacy", "legacy", "global", 50)
	legacy.Meta = map[string]string{"app": "o"}
	b.PutJob(legacy)
	unrelated := api.NewServiceJob("unrelated", "unrelated", "global", 50)
	unrelated.Meta = map[string]string{"app": "x"}
	b.PutJob(unrelated)

	owned, err := controller.AdoptJobs(ctx, b, "default", owner, map[string]string{"app": "o"})
	must.NoError(t, err)
	must.Len(t, 2, owned)
	must.True(t, controller.IsOwnedBy(b.GetJob("default", "legacy").Meta, owner))
	must.False(t, controller.IsOwnedBy(b.GetJob("default", "unrelated").Meta, owner))
}

// racingJobs changes a job between the read of it and its registration.
type racingJobs struct {
	*fake.Backend
	race func()
}

func (r *racingJobs) ReadJob(ctx context.Context, namespace, id string) (*api.Job, error) {
	job, err := r.Backend.ReadJob(ctx, namespace, id)
	if race := r.race; race != nil {
		r.race = nil
		race()
	}
	return job, err
}

// A change of a job while it is adopted is kept: the job is read again, and
// adopted only if it still may be.
func TestAdoptJobs_JobChangesMeanwhile(t *testing.T) {
	ctx := context.Background()
	owner := &controller.Object{Kind: widgetKind, Key: controller.ObjectKey{Namespace: "default", Name: "a"}}
	other := &controller.Object{Kind: widgetKind, Key: controller.ObjectKey{Namespace: "default", Name: "b"}}
	id, group := "j", "g"
	job := func(count int, meta map[string]string) *api.Job {
		return &api.Job{ID: &id, Meta: meta, TaskGroups: []*api.TaskGroup{{Name: &group, Count: &count}}}
	}

	for name, tc := range map[string]struct {
		race    func(b *fake.Backend)
		adopted bool
		check   func(t *testing.T, j *api.Job)
	}{
		"scaled": {
			race:    func(b *fake.Backend) { b.PutJob(job(5, map[string]string{"app": "x"})) },
			adopted: true,
			check: func(t *testing.T, j *api.Job) {
				must.Eq(t, 5, *j.TaskGroups[0].Count)
				must.True(t, controller.IsOwnedBy(j.Meta, owner))
			},
		},
		"taken by another object": {
			race: func(b *fake.Backend) {
				j := job(1, map[string]string{"app": "x"})
				controller.SetOwner(j, other)
				b.PutJob(j)
			},
			check: func(t *testing.T, j *api.Job) { must.True(t, controller.IsOwnedBy(j.Meta, other)) },
		},
		"selected no more": {
			race:  func(b *fake.Backend) { b.PutJob(job(1, map[string]string{"app": "y"})) },
			check: func(t *testing.T, j *api.Job) { must.MapNotContainsKey(t, j.Meta, controller.OwnerMetaKey) },
		},
		"purged": {
			race:  func(b *fake.Backend) { b.RemoveJob("default", id, true) },
			check: func(t *testing.T, j *api.Job) { must.Nil(t, j) },
		},
	} {
		t.Run(name, func(t *testing.T) {
			b := fake.New()
			b.PutJob(job(1, map[string]string{"app": "x"}))
			r := &racingJobs{Backend: b, race: func() { tc.race(b) }}
			adopted, err := controller.AdoptJobs(ctx, r, "default", owner, map[string]string{"app": "x"})
			must.NoError(t, err)
			if tc.adopted {
				must.Len(t, 1, adopted)
				must.True(t, controller.IsOwnedBy(adopted[0].Meta, owner))
			} else {
				must.SliceEmpty(t, adopted)
			}
			tc.check(t, b.GetJob("default", id))
		})
	}
}

// The objects of kinds whose groups differ only in dots and dashes are
// stored in distinct Variables and don't overwrite each other.
func TestObjects_GroupPathsDoNotCollide(t *testing.T) {
	b := fake.New()
	ctx := context.Background()
	key := controller.ObjectKey{Namespace: "default", Name: "a"}

	dotted, err := controller.NewObjects(controller.Kind{Group: "db.example.com", Kind: "Cluster"}, b)
	must.NoError(t, err)
	dashed, err := controller.NewObjects(controller.Kind{Group: "db-example-com", Kind: "Cluster"}, b)
	must.NoError(t, err)

	_, err = dotted.Create(ctx, &controller.Object{Key: key, Spec: []byte(`{"v":"dotted"}`)})
	must.NoError(t, err)
	_, err = dashed.Create(ctx, &controller.Object{Key: key, Spec: []byte(`{"v":"dashed"}`)})
	must.NoError(t, err)

	for want, objects := range map[string]*controller.Objects{"dotted": dotted, "dashed": dashed} {
		list, _, err := objects.List(ctx, "default")
		must.NoError(t, err)
		must.Len(t, 1, list)
		must.Eq(t, `{"v":"`+want+`"}`, string(list[0].Spec))
	}
}

// List skips invalid objects and logs them.
func TestObjects_ListLogsInvalid(t *testing.T) {
	var buf bytes.Buffer
	prev := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&buf, nil)))
	t.Cleanup(func() { slog.SetDefault(prev) })

	b := fake.New()
	putWidget(b, "default", "good", `{"size":1}`)
	putWidget(b, "default", "bad", `{not json`)
	objects, err := controller.NewObjects(widgetKind, b)
	must.NoError(t, err)

	list, _, err := objects.List(context.Background(), "default")
	must.NoError(t, err)
	must.Len(t, 1, list)
	must.Eq(t, "good", list[0].Key.Name)
	must.StrContains(t, buf.String(), "ignoring invalid object")
	must.StrContains(t, buf.String(), "default/bad")
}

func TestLifecycle_ManagedByFromEnv(t *testing.T) {
	t.Setenv("NORCA_NAMESPACE", "")
	t.Setenv("NORCA_JOB_ID", "")
	must.Eq(t, "", controller.ManagedByFromEnv())
	t.Setenv("NORCA_NAMESPACE", "ops")
	t.Setenv("NORCA_JOB_ID", "lb-controller")
	must.Eq(t, "workload:ops/lb-controller", controller.ManagedByFromEnv())
	// A job ID with a slash is one escaped segment, as in the name the
	// servers give the workload identity.
	t.Setenv("NORCA_JOB_ID", "team/lb%controller")
	must.Eq(t, "workload:ops/team%2Flb%25controller", controller.ManagedByFromEnv())

	job := api.NewServiceJob("j", "j", "global", 50)
	controller.SetManagedBy(job, "")
	must.MapNotContainsKey(t, job.Meta, api.JobMetaManagedBy)
}

func TestLifecycle_PreserveScaledCounts(t *testing.T) {
	group := func(name string, count int, scaling *api.ScalingPolicy) *api.TaskGroup {
		tg := api.NewTaskGroup(name, count)
		tg.Scaling = scaling
		return tg
	}
	enabled := true
	existing := api.NewServiceJob("j", "j", "global", 50)
	existing.TaskGroups = []*api.TaskGroup{group("own", 5, nil), group("auto", 7, nil), group("object", 3, nil)}

	desired := api.NewServiceJob("j", "j", "global", 50)
	desired.TaskGroups = []*api.TaskGroup{
		group("own", 2, nil),
		group("auto", 2, &api.ScalingPolicy{Enabled: &enabled, Min: pointer(int64(1)), Max: pointer(int64(10))}),
		group("object", 2, &api.ScalingPolicy{Policy: map[string]any{
			"target": []any{map[string]any{"custom-object": []any{map[string]any{"kind": "g/K", "name": "n"}}}},
		}}),
	}
	controller.PreserveScaledCounts(desired, existing)
	must.Eq(t, 2, *desired.TaskGroups[0].Count) // no scaling block: the controller decides
	must.Eq(t, 7, *desired.TaskGroups[1].Count) // scaled by the autoscaler
	must.Eq(t, 2, *desired.TaskGroups[2].Count) // the autoscaler scales the object
}

// The preserved count stays inside the scaling bounds of the desired job:
// the server refuses a job whose count is outside of them.
func TestLifecycle_PreserveScaledCounts_Bounds(t *testing.T) {
	group := func(count int, lo, hi *int64) *api.TaskGroup {
		tg := api.NewTaskGroup("auto", count)
		tg.Scaling = &api.ScalingPolicy{Min: lo, Max: hi}
		return tg
	}
	job := func(tg *api.TaskGroup) *api.Job {
		j := api.NewServiceJob("j", "j", "global", 50)
		j.TaskGroups = []*api.TaskGroup{tg}
		return j
	}
	existing := job(api.NewTaskGroup("auto", 5))

	// The maximum was lowered below the scaled count.
	desired := job(group(2, pointer(int64(1)), pointer(int64(3))))
	controller.PreserveScaledCounts(desired, existing)
	must.Eq(t, 3, *desired.TaskGroups[0].Count)

	// The minimum was raised above the scaled count.
	desired = job(group(2, pointer(int64(8)), pointer(int64(10))))
	controller.PreserveScaledCounts(desired, existing)
	must.Eq(t, 8, *desired.TaskGroups[0].Count)

	// Inside the bounds, or without them, the scaled count is kept.
	desired = job(group(2, pointer(int64(1)), pointer(int64(10))))
	controller.PreserveScaledCounts(desired, existing)
	must.Eq(t, 5, *desired.TaskGroups[0].Count)
	desired = job(group(2, nil, nil))
	controller.PreserveScaledCounts(desired, existing)
	must.Eq(t, 5, *desired.TaskGroups[0].Count)
}

func pointer[T any](v T) *T { return &v }
