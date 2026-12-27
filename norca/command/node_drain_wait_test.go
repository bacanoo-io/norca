// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package command

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"

	"github.com/mitchellh/cli"
	"github.com/shoenig/test/must"

	"github.com/bacanoo-io/norca/norca/api"
	"github.com/bacanoo-io/norca/norca/ci"
)

// TestNodeDrainCommand_Monitor_Volumes: the monitor of a drain that waits for volumes
// already says so, and does not wait for the next change of the node.
func TestNodeDrainCommand_Monitor_Volumes(t *testing.T) {
	ci.Parallel(t)
	const id = "12345678-abcd-efab-cdef-123456789abc"
	node := api.Node{ID: id, DrainStrategy: &api.DrainStrategy{}, Events: []*api.NodeEvent{{
		Subsystem: api.NodeEventSubsystemDrain, Message: api.NodeDrainEventWaiting, CreateIndex: 20,
		Details: map[string]string{"volumes": "1", "plugins": "ceph", "allocations": "a1"},
	}}}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var out any = node
		index := 20
		switch {
		case r.URL.Path == "/v1/nodes":
			out = []*api.NodeListStub{{ID: id}}
		case strings.HasSuffix(r.URL.Path, "/allocations"):
			out = []*api.Allocation{}
		case r.URL.Query().Get("index") == "20": // the next change is the end of the drain
			out, index = api.Node{ID: id}, 21
		}
		w.Header().Set("X-Nomad-Index", strconv.Itoa(index))
		_ = json.NewEncoder(w).Encode(out)
	}))
	defer srv.Close()

	ui := cli.NewMockUi()
	cmd := &NodeDrainCommand{Meta: Meta{Ui: ui}}
	must.Zero(t, cmd.Run([]string{"-address=" + srv.URL, "-monitor", id}))
	out := ui.OutputWriter.String()
	must.StrContains(t, out, "keeps its CSI plugins until its volumes are released: 1 volume(s) of the plugin(s) ceph")
	must.StrContains(t, out, "Drain complete for node "+id)
}
