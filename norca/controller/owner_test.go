// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package controller

import (
	"encoding/json"
	"testing"

	"github.com/bacanoo-io/norca/norca/api"
	"github.com/shoenig/test/must"
)

// An object of a cluster-scoped kind has no namespace: its owner reference
// starts with the "/", and the server writes the same value.
func TestOwnerFromMeta_ClusterScoped(t *testing.T) {
	kind := Kind{Group: "example.com", Kind: "Cluster"}
	obj := &Object{Kind: kind, Key: ObjectKey{Name: "c1"}}
	job := &api.Job{}
	SetOwner(job, obj)
	must.Eq(t, "/crd/example-com/Cluster/c1", job.Meta[OwnerMetaKey])
	must.True(t, IsOwnedBy(job.Meta, obj))

	key, ok := OwnerFromMeta(kind, job.Meta)
	must.True(t, ok)
	must.Eq(t, ObjectKey{Name: "c1"}, key)

	// A value without any "/" is still not an owner reference.
	_, ok = OwnerFromMeta(kind, map[string]string{OwnerMetaKey: "c1"})
	must.False(t, ok)
}

// The changes of the jobs of a cluster-scoped object reach the owner.
func TestOwnedJobsSource_ClusterScopedOwner(t *testing.T) {
	kind := Kind{Group: "example.com", Kind: "Cluster"}
	obj := &Object{Kind: kind, Key: ObjectKey{Name: "c1"}}
	job := &api.Job{ID: pointerOf("j"), Namespace: pointerOf("default")}
	SetOwner(job, obj)

	var got []ObjectKey
	sc := &SourceContext{kind: kind, Enqueue: func(k ObjectKey) { got = append(got, k) }}
	src := &OwnedJobsSource{owned: map[string]ownedJob{}}
	raw, err := json.Marshal(map[string]any{"Job": job})
	must.NoError(t, err)
	var payload map[string]any
	must.NoError(t, json.Unmarshal(raw, &payload))
	src.apply(&api.Event{Topic: api.TopicJob, Namespace: "default", Payload: payload}, sc)
	must.Eq(t, []ObjectKey{{Name: "c1"}}, got)

	owner, ok := src.lookup("default", "j")
	must.True(t, ok)
	must.Eq(t, ObjectKey{Name: "c1"}, owner)
}

// The allocations of a purged job stop after the event of the purge. An owner
// that waits for their end is still told.
func TestOwnedJobsSource_AllocationsOfPurgedJob(t *testing.T) {
	kind := Kind{Group: "example.com", Kind: "Cluster"}
	job := &api.Job{ID: pointerOf("j"), Namespace: pointerOf("default"), ModifyIndex: pointerOf(uint64(5))}
	SetOwner(job, &Object{Kind: kind, Key: ObjectKey{Name: "c1"}})

	var got []ObjectKey
	sc := &SourceContext{kind: kind, Enqueue: func(k ObjectKey) { got = append(got, k) }}
	src := &OwnedJobsSource{owned: map[string]ownedJob{"default/j": {owner: ObjectKey{Name: "c1"}, modifyIndex: 5}}}
	for _, ev := range []api.Event{
		{Topic: api.TopicJob, Type: "JobDeregistered", Index: 9, Payload: map[string]any{"Job": job}},
		{Topic: api.TopicAllocation, Index: 10, Payload: map[string]any{"Allocation": &api.Allocation{Namespace: "default", JobID: "j"}}},
	} {
		raw, err := json.Marshal(ev)
		must.NoError(t, err)
		var decoded api.Event
		must.NoError(t, json.Unmarshal(raw, &decoded))
		src.apply(&decoded, sc)
	}
	must.Eq(t, []ObjectKey{{Name: "c1"}, {Name: "c1"}}, got)
}

func pointerOf[T any](v T) *T { return &v }
