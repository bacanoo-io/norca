// Copyright (c) HashiCorp, Inc.
// Modifications Copyright (c) 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package command

import (
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/bacanoo-io/norca/norca/api"
	"github.com/bacanoo-io/norca/norca/ci"
	"github.com/bacanoo-io/norca/norca/command/agent"
	"github.com/bacanoo-io/norca/norca/norca/mock"
	"github.com/bacanoo-io/norca/norca/norca/structs"
	"github.com/bacanoo-io/norca/norca/testutil"
	"github.com/mitchellh/cli"
	"github.com/posener/complete"
	"github.com/shoenig/test/must"
	"github.com/stretchr/testify/assert"
)

func TestNodeStatusCommand_Implements(t *testing.T) {
	ci.Parallel(t)
	var _ cli.Command = &NodeStatusCommand{}
}

func TestNodeStatusCommand_Self(t *testing.T) {
	ci.Parallel(t)
	// Start in dev mode so we get a node registration
	srv, client, url := testServer(t, true, func(c *agent.Config) {
		c.NodeName = "mynode"
	})
	defer srv.Shutdown()

	ui := cli.NewMockUi()
	cmd := &NodeStatusCommand{Meta: Meta{Ui: ui}}

	// Wait for a node to appear
	var nodeID string
	testutil.WaitForResult(func() (bool, error) {
		nodes, _, err := client.Nodes().List(nil)
		if err != nil {
			return false, err
		}
		if len(nodes) == 0 {
			return false, fmt.Errorf("missing node")
		}
		nodeID = nodes[0].ID
		return true, nil
	}, func(err error) {
		t.Fatalf("err: %s", err)
	})

	// Query self node
	if code := cmd.Run([]string{"-address=" + url, "-self"}); code != 0 {
		t.Fatalf("expected exit 0, got: %d", code)
	}
	out := ui.OutputWriter.String()
	if !strings.Contains(out, "mynode") {
		t.Fatalf("expect to find mynode, got: %s", out)
	}
	if !strings.Contains(out, "No allocations placed") {
		t.Fatalf("should not dump allocations")
	}
	ui.OutputWriter.Reset()

	// Request full id output
	if code := cmd.Run([]string{"-address=" + url, "-self", "-verbose"}); code != 0 {
		t.Fatalf("expected exit 0, got: %d", code)
	}
	out = ui.OutputWriter.String()
	if !strings.Contains(out, nodeID) {
		t.Fatalf("expected full node id %q, got: %s", nodeID, out)
	}
	ui.OutputWriter.Reset()
}

func TestNodeStatusCommand_Run(t *testing.T) {
	ci.Parallel(t)
	// Start in dev mode so we get a node registration
	srv, client, url := testServer(t, true, func(c *agent.Config) {
		c.NodeName = "mynode"
	})
	defer srv.Shutdown()

	ui := cli.NewMockUi()
	cmd := &NodeStatusCommand{Meta: Meta{Ui: ui}}

	// Wait for a node to appear
	var nodeID string
	testutil.WaitForResult(func() (bool, error) {
		nodes, _, err := client.Nodes().List(nil)
		if err != nil {
			return false, err
		}
		if len(nodes) == 0 {
			return false, fmt.Errorf("missing node")
		}
		nodeID = nodes[0].ID
		return true, nil
	}, func(err error) {
		t.Fatalf("err: %s", err)
	})

	// Query all node statuses
	if code := cmd.Run([]string{"-address=" + url}); code != 0 {
		t.Fatalf("expected exit 0, got: %d", code)
	}
	out := ui.OutputWriter.String()
	if !strings.Contains(out, "mynode") {
		t.Fatalf("expect to find mynode, got: %s", out)
	}
	ui.OutputWriter.Reset()

	// Query a single node
	if code := cmd.Run([]string{"-address=" + url, nodeID}); code != 0 {
		t.Fatalf("expected exit 0, got: %d", code)
	}
	out = ui.OutputWriter.String()
	if !strings.Contains(out, "mynode") {
		t.Fatalf("expect to find mynode, got: %s", out)
	}
	ui.OutputWriter.Reset()

	// Query single node in short view
	if code := cmd.Run([]string{"-address=" + url, "-short", nodeID}); code != 0 {
		t.Fatalf("expected exit 0, got: %d", code)
	}
	out = ui.OutputWriter.String()
	if !strings.Contains(out, "mynode") {
		t.Fatalf("expect to find mynode, got: %s", out)
	}
	if !strings.Contains(out, "No allocations placed") {
		t.Fatalf("should not dump allocations")
	}

	// Query a single node based on a prefix that is even without the hyphen
	if code := cmd.Run([]string{"-address=" + url, nodeID[:13]}); code != 0 {
		t.Fatalf("expected exit 0, got: %d", code)
	}
	out = ui.OutputWriter.String()
	if !strings.Contains(out, "mynode") {
		t.Fatalf("expect to find mynode, got: %s", out)
	}
	if !strings.Contains(out, nodeID) {
		t.Fatalf("expected node id %q, got: %s", nodeID, out)
	}
	ui.OutputWriter.Reset()

	// Request full id output
	if code := cmd.Run([]string{"-address=" + url, "-verbose", nodeID[:4]}); code != 0 {
		t.Fatalf("expected exit 0, got: %d", code)
	}
	out = ui.OutputWriter.String()
	if !strings.Contains(out, nodeID) {
		t.Fatalf("expected full node id %q, got: %s", nodeID, out)
	}
	ui.OutputWriter.Reset()

	// Identifiers with uneven length should produce a query result
	if code := cmd.Run([]string{"-address=" + url, nodeID[:3]}); code != 0 {
		t.Fatalf("expected exit 0, got: %d", code)
	}
	out = ui.OutputWriter.String()
	if !strings.Contains(out, "mynode") {
		t.Fatalf("expect to find mynode, got: %s", out)
	}
}

func TestNodeStatusCommand_Fails(t *testing.T) {
	ci.Parallel(t)
	srv, _, url := testServer(t, false, nil)
	defer srv.Shutdown()

	ui := cli.NewMockUi()
	cmd := &NodeStatusCommand{Meta: Meta{Ui: ui}}

	// Fails on misuse
	if code := cmd.Run([]string{"some", "bad", "args"}); code != 1 {
		t.Fatalf("expected exit code 1, got: %d", code)
	}
	if out := ui.ErrorWriter.String(); !strings.Contains(out, commandErrorText(cmd)) {
		t.Fatalf("expected help output, got: %s", out)
	}
	ui.ErrorWriter.Reset()

	// Fails on connection failure
	if code := cmd.Run([]string{"-address=nope"}); code != 1 {
		t.Fatalf("expected exit code 1, got: %d", code)
	}
	if out := ui.ErrorWriter.String(); !strings.Contains(out, "Error querying node status") {
		t.Fatalf("expected failed query error, got: %s", out)
	}
	ui.ErrorWriter.Reset()

	// Fails on nonexistent node
	if code := cmd.Run([]string{"-address=" + url, "12345678-abcd-efab-cdef-123456789abc"}); code != 1 {
		t.Fatalf("expected exit 1, got: %d", code)
	}
	if out := ui.ErrorWriter.String(); !strings.Contains(out, "No node(s) with prefix") {
		t.Fatalf("expected not found error, got: %s", out)
	}
	ui.ErrorWriter.Reset()

	// Fail on identifier with too few characters
	if code := cmd.Run([]string{"-address=" + url, "1"}); code != 1 {
		t.Fatalf("expected exit 1, got: %d", code)
	}
	if out := ui.ErrorWriter.String(); !strings.Contains(out, "must contain at least two characters.") {
		t.Fatalf("expected too few characters error, got: %s", out)
	}
	ui.ErrorWriter.Reset()

	// Failed on both -json and -t options are specified
	if code := cmd.Run([]string{"-address=" + url, "-json", "-t", "{{.ID}}"}); code != 1 {
		t.Fatalf("expected exit 1, got: %d", code)
	}
	if out := ui.ErrorWriter.String(); !strings.Contains(out, "Both json and template formatting are not allowed") {
		t.Fatalf("expected getting formatter error, got: %s", out)
	}
	ui.ErrorWriter.Reset()

	// Fail if -quiet is passed with -verbose
	if code := cmd.Run([]string{"-address=" + url, "-quiet", "-verbose"}); code != 1 {
		t.Fatalf("expected exit 1, got: %d", code)
	}

	if out := ui.ErrorWriter.String(); !strings.Contains(out, "-quiet cannot be used with -verbose or -json") {
		t.Fatalf("expected getting formatter error, got: %s", out)
	}
	ui.ErrorWriter.Reset()

	// Fail if -quiet is passed with -json
	if code := cmd.Run([]string{"-address=" + url, "-quiet", "-json"}); code != 1 {
		t.Fatalf("expected exit 1, got: %d", code)
	}

	if out := ui.ErrorWriter.String(); !strings.Contains(out, "-quiet cannot be used with -verbose or -json") {
		t.Fatalf("expected getting formatter error, got: %s", out)
	}
}

func TestNodeStatusCommand_AutocompleteArgs(t *testing.T) {
	ci.Parallel(t)
	assert := assert.New(t)

	srv, client, url := testServer(t, true, nil)
	defer srv.Shutdown()

	// Wait for a node to appear
	var nodeID string
	testutil.WaitForResult(func() (bool, error) {
		nodes, _, err := client.Nodes().List(nil)
		if err != nil {
			return false, err
		}
		if len(nodes) == 0 {
			return false, fmt.Errorf("missing node")
		}
		nodeID = nodes[0].ID
		return true, nil
	}, func(err error) {
		t.Fatalf("err: %s", err)
	})

	ui := cli.NewMockUi()
	cmd := &NodeStatusCommand{Meta: Meta{Ui: ui, flagAddress: url}}

	prefix := nodeID[:len(nodeID)-5]
	args := complete.Args{Last: prefix}
	predictor := cmd.AutocompleteArgs()

	res := predictor.Predict(args)
	assert.Equal(1, len(res))
	assert.Equal(nodeID, res[0])
}

// TestNodeStatusCommand_Resync checks that the open resync mark of a node is
// shown without -verbose, and that a node without a mark shows no Resync row.
func TestNodeStatusCommand_Resync(t *testing.T) {
	ci.Parallel(t)
	srv, client, url := testServer(t, false, nil)
	defer srv.Shutdown()
	testutil.WaitForLeader(t, srv.Agent.RPC)
	state := srv.Agent.Server().State()

	at := time.Date(2026, 12, 9, 10, 0, 0, 0, time.UTC).UnixNano()

	plain := mock.Node()
	must.NoError(t, state.UpsertNode(structs.MsgTypeTestSetup, 1001, plain))

	// A registration cannot set the mark (it is the server's), so it is
	// committed the way the leader does.
	marked := mock.Node()
	must.NoError(t, state.UpsertNode(structs.MsgTypeTestSetup, 1002, marked))
	must.NoError(t, state.NodeResync(structs.MsgTypeTestSetup, 1003, &structs.NodeResyncRequest{
		NodeID:    marked.ID,
		Lineage:   "lineage-abc",
		Reason:    structs.NodeResyncReasonLineage,
		UpdatedAt: at,
	}))

	manual := mock.Node()
	must.NoError(t, state.UpsertNode(structs.MsgTypeTestSetup, 1004, manual))
	must.NoError(t, state.NodeResync(structs.MsgTypeTestSetup, 1005, &structs.NodeResyncRequest{
		NodeID:    manual.ID,
		Lineage:   "lineage-abc",
		Reason:    structs.NodeResyncReasonIndex,
		Manual:    true,
		UpdatedAt: at,
	}))

	apiNode, _, err := client.Nodes().Info(marked.ID, nil)
	must.NoError(t, err)
	must.NotNil(t, apiNode.Resync)
	must.Eq(t, "lineage-abc", apiNode.Resync.Lineage)

	run := func(id string) string {
		ui := cli.NewMockUi()
		cmd := &NodeStatusCommand{Meta: Meta{Ui: ui}}
		must.Eq(t, 0, cmd.Run([]string{"-address=" + url, id}))
		return ui.OutputWriter.String()
	}

	out := run(marked.ID)
	must.StrContains(t, out, "Resync")
	must.StrContains(t, out, "lineage (requested 2026-12-09T10:00:00Z, cluster history lineage-abc)")
	must.StrNotContains(t, out, "manual")

	out = run(manual.ID)
	must.StrContains(t, out, "index (requested 2026-12-09T10:00:00Z, cluster history lineage-abc), manual")

	must.StrNotContains(t, run(plain.ID), "Resync")
}

// kvLines parses a formatKV block into its lines, each as key and value.
func kvLines(t *testing.T, out string) [][2]string {
	t.Helper()
	var lines [][2]string
	for _, line := range strings.Split(strings.TrimSpace(out), "\n") {
		k, v, ok := strings.Cut(line, " = ")
		must.True(t, ok, must.Sprintf("line %q is not a key/value pair", line))
		lines = append(lines, [2]string{strings.TrimSpace(k), strings.TrimSpace(v)})
	}
	return lines
}

func TestFormatLastDrain(t *testing.T) {
	ci.Parallel(t)

	started := time.Date(2026, 12, 21, 10, 0, 0, 0, time.UTC)
	updated := started.Add(5 * time.Minute)
	counted := started.Add(-2 * time.Hour)

	t.Run("nil", func(t *testing.T) {
		must.Eq(t, "No drain yet", formatLastDrain("n-1", nil))
	})

	t.Run("rebalancer drain", func(t *testing.T) {
		out := formatLastDrain("n-1", &api.DrainMetadata{
			StartedAt:  started,
			UpdatedAt:  updated,
			Status:     api.DrainStatusComplete,
			AccessorID: "rebalancer",
			Meta: map[string]string{
				"norca.rebalance.scope":         "datacenter",
				"norca.rebalance.reason":        "fragmentation",
				"norca.rebalance.fragmentation": "0.41",
				"norca.rebalance.requested_by":  "acc-1",
			},
		})
		must.Eq(t, [][2]string{
			{"Status", "complete"},
			{"Started", "2026-12-21T10:00:00Z"},
			{"Updated", "2026-12-21T10:05:00Z"},
			{"Started By", "rebalancer"},
			{"Requested By", "acc-1"},
			{"norca.rebalance.fragmentation", "0.41"},
			{"norca.rebalance.reason", "fragmentation"},
			{"norca.rebalance.requested_by", "acc-1"},
			{"norca.rebalance.scope", "datacenter"},
		}, kvLines(t, out))
	})

	t.Run("operator drain without meta", func(t *testing.T) {
		out := formatLastDrain("n-1", &api.DrainMetadata{
			StartedAt:  started,
			UpdatedAt:  updated,
			Status:     api.DrainStatusDraining,
			AccessorID: "acc-op",
		})
		must.Eq(t, [][2]string{
			{"Status", "draining"},
			{"Started", "2026-12-21T10:00:00Z"},
			{"Updated", "2026-12-21T10:05:00Z"},
			{"Started By", "acc-op"},
		}, kvLines(t, out))
	})

	t.Run("empty accessor", func(t *testing.T) {
		out := formatLastDrain("n-1", &api.DrainMetadata{
			StartedAt: started,
			UpdatedAt: updated,
			Status:    api.DrainStatusComplete,
		})
		must.Eq(t, [][2]string{
			{"Status", "complete"},
			{"Started", "2026-12-21T10:00:00Z"},
			{"Updated", "2026-12-21T10:05:00Z"},
			{"Started By", "-"},
		}, kvLines(t, out))
	})

	t.Run("own shutdown drain with counted start", func(t *testing.T) {
		out := formatLastDrain("n-1", &api.DrainMetadata{
			StartedAt:        started,
			UpdatedAt:        updated,
			Status:           api.DrainStatusComplete,
			AccessorID:       "node:n-1",
			CountedStartedAt: counted,
		})
		must.Eq(t, [][2]string{
			{"Status", "complete"},
			{"Started", "2026-12-21T10:00:00Z"},
			{"Updated", "2026-12-21T10:05:00Z"},
			{"Counted Start", "2026-12-21T08:00:00Z"},
			{"Started By", "node:n-1"},
		}, kvLines(t, out))
	})

	t.Run("no counted start after a takeover", func(t *testing.T) {
		// An operator took the node's own drain over: the carried start no
		// longer applies, the cooldown runs from Started.
		out := formatLastDrain("n-1", &api.DrainMetadata{
			StartedAt:        started,
			UpdatedAt:        updated,
			Status:           api.DrainStatusCanceled,
			AccessorID:       "acc-op",
			CountedStartedAt: counted,
		})
		must.Eq(t, [][2]string{
			{"Status", "canceled"},
			{"Started", "2026-12-21T10:00:00Z"},
			{"Updated", "2026-12-21T10:05:00Z"},
			{"Started By", "acc-op"},
		}, kvLines(t, out))
	})

	t.Run("no counted start under another node's mark", func(t *testing.T) {
		out := formatLastDrain("n-1", &api.DrainMetadata{
			StartedAt:        started,
			UpdatedAt:        updated,
			Status:           api.DrainStatusComplete,
			AccessorID:       "node:n-2",
			CountedStartedAt: counted,
		})
		must.StrNotContains(t, out, "Counted Start")
	})

	t.Run("no counted start line when zero", func(t *testing.T) {
		out := formatLastDrain("n-1", &api.DrainMetadata{
			StartedAt:  started,
			UpdatedAt:  updated,
			Status:     api.DrainStatusComplete,
			AccessorID: "node:n-1",
		})
		must.StrNotContains(t, out, "Counted Start")
	})
}

// TestNodeStatusCommand_LastDrainVerbose checks that -verbose shows the last
// drain of the node, with its meta, and that the plain output does not.
func TestNodeStatusCommand_LastDrainVerbose(t *testing.T) {
	ci.Parallel(t)
	srv, client, url := testServer(t, false, nil)
	defer srv.Shutdown()
	testutil.WaitForLeader(t, srv.Agent.RPC)
	state := srv.Agent.Server().State()

	// A node with a running allocation and no client behind it: its drain
	// cannot complete, so disabling it leaves the status canceled.
	node := mock.Node()
	must.NoError(t, state.UpsertNode(structs.MsgTypeTestSetup, 1000, node))
	nodeID := node.ID
	alloc := mock.Alloc()
	alloc.NodeID = nodeID
	alloc.ClientStatus = structs.AllocClientStatusRunning
	must.NoError(t, state.UpsertJob(structs.MsgTypeTestSetup, 1001, nil, alloc.Job))
	must.NoError(t, state.UpsertAllocs(structs.MsgTypeTestSetup, 1002, []*structs.Allocation{alloc}))

	run := func(args ...string) string {
		ui := cli.NewMockUi()
		cmd := &NodeStatusCommand{Meta: Meta{Ui: ui}}
		must.Eq(t, 0, cmd.Run(append([]string{"-address=" + url}, args...)), must.Sprintf("stderr: %s", ui.ErrorWriter.String()))
		return ui.OutputWriter.String()
	}

	// A node that never drained.
	out := run("-verbose", nodeID)
	must.StrContains(t, out, "Last Drain")
	must.StrContains(t, out, "No drain yet")

	_, err := client.Nodes().UpdateDrainOpts(nodeID, &api.DrainOptions{
		DrainSpec: &api.DrainSpec{Deadline: time.Hour},
		Meta:      map[string]string{"note": "x"},
	}, nil)
	must.NoError(t, err)
	_, err = client.Nodes().UpdateDrainOpts(nodeID, &api.DrainOptions{
		MarkEligible: true,
		Meta:         map[string]string{"note": "x"},
	}, nil)
	must.NoError(t, err)

	out = run("-verbose", nodeID)
	must.StrContains(t, out, "Last Drain")
	must.StrContains(t, out, "canceled")
	must.StrContains(t, out, "note")

	out = run(nodeID)
	must.StrNotContains(t, out, "Last Drain")
}

func TestNodeStatusCommand_FormatDrain(t *testing.T) {
	ci.Parallel(t)
	assert := assert.New(t)

	node := &api.Node{}

	assert.Equal("false", formatDrain(node))

	node.DrainStrategy = &api.DrainStrategy{}
	assert.Equal("true; no deadline", formatDrain(node))

	node.DrainStrategy = &api.DrainStrategy{}
	node.DrainStrategy.Deadline = -1 * time.Second
	assert.Equal("true; force drain", formatDrain(node))

	// formatTime special cases Unix(0, 0), so increment by 1
	node.DrainStrategy = &api.DrainStrategy{}
	node.DrainStrategy.ForceDeadline = time.Unix(1, 0).UTC()
	assert.Equal("true; 1970-01-01T00:00:01Z deadline", formatDrain(node))

	node.DrainStrategy.IgnoreSystemJobs = true
	assert.Equal("true; 1970-01-01T00:00:01Z deadline; ignoring system jobs", formatDrain(node))
}
