// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package api

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/shoenig/test/must"

	"github.com/bacanoo-io/norca/norca/api/internal/testutil"
)

// TestNodes_MonitorDrain_Volumes: the monitor tells once what the drain waits for, and goes
// on until the drain ends.
func TestNodes_MonitorDrain_Volumes(t *testing.T) {
	testutil.Parallel(t)

	strategy := &DrainStrategy{DrainSpec: DrainSpec{Deadline: time.Hour}}
	event := func(index uint64, message string) *NodeEvent {
		return &NodeEvent{Subsystem: NodeEventSubsystemDrain, Message: message, CreateIndex: index,
			Details: map[string]string{"volumes": "2", "plugins": "ceph", "allocations": "a1, a2"}}
	}
	set, waits := event(10, "Node drain strategy set"), event(11, NodeDrainEventWaiting)
	heartbeat := &NodeEvent{Subsystem: NodeEventSubsystemHeartbeat, CreateIndex: 12}
	nodes := []*Node{ // by index, from 10
		{DrainStrategy: strategy, Events: []*NodeEvent{event(5, NodeDrainEventWaiting), set}},
		{DrainStrategy: strategy, Events: []*NodeEvent{set, waits}},
		{DrainStrategy: strategy, Events: []*NodeEvent{set, waits, heartbeat}},
		{Events: []*NodeEvent{set, waits, heartbeat, event(13, "Node drain complete")}},
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "/allocations") {
			w.Header().Set("X-Nomad-Index", "10")
			_, _ = w.Write([]byte("[]"))
			return
		}
		index, _ := strconv.Atoi(r.URL.Query().Get("index"))
		next := max(index+1, 10)
		w.Header().Set("X-Nomad-Index", strconv.Itoa(next))
		_ = json.NewEncoder(w).Encode(nodes[next-10])
	}))
	defer srv.Close()
	c, err := NewClient(&Config{Address: srv.URL})
	must.NoError(t, err)

	var told []string
	last := ""
	for msg := range c.Nodes().MonitorDrain(t.Context(), "n1", 9, false) {
		if strings.Contains(msg.Message, "volume") {
			told = append(told, msg.Message)
		}
		if strings.Contains(msg.Message, "Drain complete") {
			last = msg.Message
		}
	}
	must.Eq(t, []string{`Node "n1" keeps its CSI plugins until its volumes are released: ` +
		`2 volume(s) of the plugin(s) ceph, claimed by the allocation(s) a1, a2`}, told)
	must.Eq(t, "Drain complete for node n1", last)
}

func TestNode_DrainWait(t *testing.T) {
	testutil.Parallel(t)
	waits := &NodeEvent{Subsystem: NodeEventSubsystemDrain, Message: NodeDrainEventWaiting}
	other := &NodeEvent{Subsystem: NodeEventSubsystemDrain, Message: "Node drain strategy updated"}
	driver := &NodeEvent{Subsystem: NodeEventSubsystemDriver, Message: "Healthy"}
	node := &Node{DrainStrategy: &DrainStrategy{}}
	must.Nil(t, node.DrainWait())
	node.Events = []*NodeEvent{other, waits, driver}
	must.Eq(t, waits, node.DrainWait())
	node.Events = []*NodeEvent{waits, other, driver}
	must.Nil(t, node.DrainWait())
	node = &Node{Events: []*NodeEvent{waits}}
	must.Nil(t, node.DrainWait(), must.Sprint("the node does not drain any more"))
}
