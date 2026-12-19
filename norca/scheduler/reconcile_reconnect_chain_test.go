// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package scheduler

import (
	"slices"
	"testing"
	"time"

	"github.com/bacanoo-io/norca/norca/helper/pointer"
	"github.com/bacanoo-io/norca/norca/helper/uuid"
	"github.com/bacanoo-io/norca/norca/norca/mock"
	"github.com/bacanoo-io/norca/norca/norca/structs"
)

func TestReplacementChain(t *testing.T) {
	link := func(id, next string) *structs.Allocation {
		return &structs.Allocation{ID: id, NextAllocation: next}
	}
	cases := []struct {
		name     string
		original *structs.Allocation
		others   []*structs.Allocation
		want     []string
	}{
		{name: "no replacement", original: link("o", ""), want: nil},
		{name: "one replacement", original: link("o", "a"), others: []*structs.Allocation{link("a", "")}, want: []string{"a"}},
		{
			name:     "replacement of a replacement",
			original: link("o", "a"),
			others:   []*structs.Allocation{link("a", "b"), link("b", ""), link("x", "")},
			want:     []string{"a", "b"},
		},
		{
			name:     "link to an allocation that is gone",
			original: link("o", "a"),
			others:   []*structs.Allocation{link("a", "gone")},
			want:     []string{"a"},
		},
		{
			name:     "link back into the chain",
			original: link("o", "a"),
			others:   []*structs.Allocation{link("a", "b"), link("b", "a")},
			want:     []string{"a", "b"},
		},
		{
			name:     "link back to the original",
			original: link("o", "a"),
			others:   []*structs.Allocation{link("a", "o")},
			want:     []string{"a"},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			all := allocSet{tc.original.ID: tc.original}
			for _, a := range tc.others {
				all[a.ID] = a
			}
			var got []string
			for _, a := range replacementChain(tc.original, all) {
				got = append(got, a.ID)
			}
			if !slices.Equal(got, tc.want) {
				t.Fatalf("chain = %v, want %v", got, tc.want)
			}
		})
	}
}

// TestReconciler_ReconnectAfterFailedReplacement reconnects an allocation of
// a node that came back, whose replacement failed meanwhile.
func TestReconciler_ReconnectAfterFailedReplacement(t *testing.T) {
	type outcome struct {
		stopped string // "original" or "second"
		desc    string
	}
	cases := []struct {
		name string
		// rescheduled: the failed replacement has a replacement of its
		// own, with the scores below.
		rescheduled                bool
		originalScore, secondScore float64
		want                       outcome
	}{
		{
			name:        "second replacement scores better",
			rescheduled: true, originalScore: 0.1, secondScore: 0.9,
			want: outcome{stopped: "original", desc: allocNotNeeded},
		},
		{
			name:        "original scores better",
			rescheduled: true, originalScore: 0.9, secondScore: 0.1,
			want: outcome{stopped: "second", desc: allocReconnected},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			h := NewHarness(t)
			var nodes []*structs.Node
			for range 3 {
				n := mock.Node()
				nodes = append(nodes, n)
				mustUpsertNode(t, h, n)
			}

			job := mock.Job()
			tg := job.TaskGroups[0]
			tg.Count = 1
			tg.MaxClientDisconnect = pointer.Of(time.Hour)
			if err := h.State.UpsertJob(structs.MsgTypeTestSetup, h.NextIndex(), nil, job); err != nil {
				t.Fatal(err)
			}

			allocOf := func(node *structs.Node, status string, score float64) *structs.Allocation {
				a := mock.Alloc()
				a.Job = job
				a.JobID = job.ID
				a.TaskGroup = tg.Name
				a.Name = structs.AllocName(job.ID, tg.Name, 0)
				a.NodeID = node.ID
				a.ClientStatus = status
				a.Metrics = &structs.AllocMetric{ScoreMetaData: []*structs.NodeScoreMeta{{NodeID: node.ID, NormScore: score}}}
				return a
			}

			original := allocOf(nodes[0], structs.AllocClientStatusRunning, tc.originalScore)
			original.AllocStates = []*structs.AllocState{{
				Field: structs.AllocStateFieldClientStatus,
				Value: structs.AllocClientStatusUnknown,
				Time:  time.Now().Add(-time.Minute),
			}}
			failed := allocOf(nodes[1], structs.AllocClientStatusFailed, 0.5)
			failed.PreviousAllocation = original.ID
			original.NextAllocation = failed.ID
			names := map[string]string{original.ID: "original", failed.ID: "failed"}
			allocs := []*structs.Allocation{original, failed}

			if tc.rescheduled {
				failed.DesiredStatus = structs.AllocDesiredStatusStop
				second := allocOf(nodes[2], structs.AllocClientStatusRunning, tc.secondScore)
				second.PreviousAllocation = failed.ID
				failed.NextAllocation = second.ID
				names[second.ID] = "second"
				allocs = append(allocs, second)
			}
			mustUpsertAllocs(t, h, allocs...)

			eval := &structs.Evaluation{
				Namespace: job.Namespace, ID: uuid.Generate(), Priority: job.Priority,
				TriggeredBy: structs.EvalTriggerReconnect, JobID: job.ID,
				Status: structs.EvalStatusPending, Type: structs.JobTypeService,
			}
			if err := h.State.UpsertEvals(structs.MsgTypeTestSetup, h.NextIndex(), []*structs.Evaluation{eval}); err != nil {
				t.Fatal(err)
			}
			if err := h.Process(NewServiceScheduler, eval); err != nil {
				t.Fatal(err)
			}
			if len(h.Plans) != 1 {
				t.Fatalf("%d plans, want 1", len(h.Plans))
			}

			var got []outcome
			for _, updates := range h.Plans[0].NodeUpdate {
				for _, u := range updates {
					got = append(got, outcome{stopped: names[u.ID], desc: u.DesiredDescription})
				}
			}
			if len(got) != 1 || got[0] != tc.want {
				t.Fatalf("stops = %+v, want [%+v]", got, tc.want)
			}
			for _, placed := range h.Plans[0].NodeAllocation {
				for _, a := range placed {
					if a.PreviousAllocation == "" && names[a.ID] == "" {
						t.Fatalf("new allocation %s placed", a.ID)
					}
				}
			}
		})
	}
}
