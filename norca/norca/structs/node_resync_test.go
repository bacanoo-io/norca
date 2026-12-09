// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package structs

import (
	"reflect"
	"testing"
)

func TestNode_CopyResync(t *testing.T) {
	t.Parallel()

	n := &Node{ID: "n1", Resync: &NodeResync{Lineage: "a", Reason: NodeResyncReasonIndex}}
	c := n.Copy()
	c.Resync.Lineage = "b"
	c.Resync.Reported.Index = 7

	if n.Resync.Lineage != "a" || n.Resync.Reported.Index != 0 {
		t.Fatalf("the copy shares the mark with the original: %+v", n.Resync)
	}
	if (*NodeResync)(nil).Copy() != nil {
		t.Fatal("copy of a nil mark is not nil")
	}
	if (&Node{ID: "n2"}).Copy().Resync != nil {
		t.Fatal("copy of a node without a mark has one")
	}
}

func TestNodeResync_RequestMsgpackRoundTrip(t *testing.T) {
	t.Parallel()

	req := &NodeResyncRequest{
		NodeID:       "n1",
		Reason:       NodeResyncReasonLineage,
		Reported:     StateOrigin{Lineage: "old", Index: 42, AutoResync: true},
		Lineage:      "new",
		AppliedIndex: 99,
		Manual:       true,
		Lost:         []string{"a1", "a2"},
		Evals:        []*Evaluation{{ID: "e1", JobID: "j"}},
		NodeEvent:    &NodeEvent{Message: "resync", Subsystem: "Cluster"},
		UpdatedAt:    1234,
		WriteRequest: WriteRequest{Region: "global", Namespace: "ns"},
	}

	buf, err := Encode(NodeResyncRequestType|IgnoreUnknownTypeFlag, req)
	if err != nil {
		t.Fatalf("encode: %v", err)
	}
	var got NodeResyncRequest
	if err := Decode(buf[1:], &got); err != nil {
		t.Fatalf("decode: %v", err)
	}

	if got.NodeID != req.NodeID || got.Reason != req.Reason || got.Reported != req.Reported ||
		got.Lineage != req.Lineage || got.AppliedIndex != req.AppliedIndex || got.Manual != req.Manual ||
		got.UpdatedAt != req.UpdatedAt || got.Region != "global" || got.Namespace != "ns" {
		t.Fatalf("scalar fields differ: %+v", got)
	}
	if !reflect.DeepEqual(got.Lost, req.Lost) {
		t.Fatalf("Lost = %v", got.Lost)
	}
	if len(got.Evals) != 1 || got.Evals[0].ID != "e1" || got.Evals[0].JobID != "j" {
		t.Fatalf("Evals = %+v", got.Evals)
	}
	if got.NodeEvent == nil || got.NodeEvent.Message != "resync" || got.NodeEvent.Subsystem != "Cluster" {
		t.Fatalf("NodeEvent = %+v", got.NodeEvent)
	}
}

func TestMessageType_NodeResyncString(t *testing.T) {
	t.Parallel()

	if got := NodeResyncRequestType.String(); got != "NodeResyncRequestType" {
		t.Fatalf("String() = %q", got)
	}
}
