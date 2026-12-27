// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package objectgc

import (
	"context"
	"testing"
	"time"

	"github.com/hashicorp/go-memdb"
	"github.com/shoenig/test/must"

	"github.com/bacanoo-io/norca/norca/ci"
	"github.com/bacanoo-io/norca/norca/norca/structs"
)

// duringPass runs change right after the first deletion of a pass.
func (h *harness) duringPass(change func()) {
	del := h.gc.deps.DeleteObject
	h.gc.deps.DeleteObject = func(obj *structs.CustomObject, approved []string) error {
		err := del(obj, approved)
		if len(h.deleted) == 1 {
			change()
		}
		return err
	}
}

// The state changes while a pass deletes one dependent after the other: the current state
// decides on the rest.
func TestCollect_ChangesDuringAPass(t *testing.T) {
	ci.Parallel(t)
	deps := []string{"dep-1", "dep-2", "dep-3"}
	setup := func(t *testing.T) *harness {
		h := newHarness(t)
		h.object("owner")
		for _, name := range deps {
			h.object(name, "owner")
		}
		h.job("app", "owner")
		return h
	}

	t.Run("the owner is created again", func(t *testing.T) {
		ci.Parallel(t)
		h := setup(t)
		must.NoError(t, h.remove(h.get("owner"), structs.ObjectPropagationBackground))
		h.duringPass(func() { h.object("owner") })
		must.True(t, h.collect())
		must.False(t, h.collect())
		must.Len(t, 1, h.deleted)
		must.SliceEmpty(t, h.stopped)
	})

	t.Run("another owner is created", func(t *testing.T) {
		ci.Parallel(t)
		h := setup(t)
		h.update("dep-2", func(obj *structs.CustomObject) {
			obj.Owners = append(obj.Owners, &structs.ObjectOwnerReference{Kind: "example.com/Thing", Namespace: "default", Name: "second"})
		})
		h.update("dep-1", func(obj *structs.CustomObject) { obj.Finalizers = []string{"example.com/wait"} })
		must.NoError(t, h.remove(h.get("owner"), structs.ObjectPropagationBackground))
		h.duringPass(func() { h.object("second") })
		h.collect()
		must.NotNil(t, h.get("dep-2"))
		must.Nil(t, h.get("dep-3"))
	})

	t.Run("a job gets rid of its owner", func(t *testing.T) {
		ci.Parallel(t)
		h := setup(t)
		must.NoError(t, h.remove(h.get("owner"), structs.ObjectPropagationBackground))
		h.duringPass(func() {
			job := h.getJob("app").Copy()
			job.Meta = nil
			must.NoError(t, h.store.UpsertJob(structs.MsgTypeTestSetup, h.next(), nil, job))
		})
		h.collect()
		must.Len(t, len(deps), h.deleted)
		must.SliceEmpty(t, h.stopped)
	})

	t.Run("the leadership is lost", func(t *testing.T) {
		ci.Parallel(t)
		h := setup(t)
		must.NoError(t, h.remove(h.get("owner"), structs.ObjectPropagationBackground))
		ctx, cancel := context.WithCancel(t.Context())
		h.duringPass(cancel)
		_, err := h.gc.Collect(ctx, memdb.NewWatchSet(), h.store)
		must.ErrorIs(t, err, context.Canceled)
		must.Len(t, 1, h.deleted)
		must.SliceEmpty(t, h.stopped)
	})
}

// The first pass of a term starts when the last one of the term before has ended.
func TestCollector_NextTermWaits(t *testing.T) {
	ci.Parallel(t)
	h := newHarness(t)
	h.object("owner")
	h.object("dep-1", "owner")
	must.NoError(t, h.remove(h.get("owner"), structs.ObjectPropagationBackground))
	entered, letGo := make(chan struct{}, 2), make(chan struct{})
	del := h.gc.deps.DeleteObject
	h.gc.deps.DeleteObject = func(obj *structs.CustomObject, approved []string) error {
		entered <- struct{}{}
		<-letGo
		return del(obj, approved)
	}
	h.gc.SetEnabled(true)
	t.Cleanup(func() { h.gc.SetEnabled(false) })
	<-entered
	h.gc.SetEnabled(false)
	h.gc.SetEnabled(true) // does not wait itself
	select {
	case <-entered:
		t.Fatal("two passes at once")
	case <-time.After(200 * time.Millisecond):
	}
	close(letGo)
}
