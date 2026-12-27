// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package client

import (
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/shoenig/test/must"
	"github.com/shoenig/test/wait"

	"github.com/bacanoo-io/norca/norca/ci"
	"github.com/bacanoo-io/norca/norca/client/config"
	cstructs "github.com/bacanoo-io/norca/norca/client/structs"
	"github.com/bacanoo-io/norca/norca/helper/uuid"
	"github.com/bacanoo-io/norca/norca/norca"
	"github.com/bacanoo-io/norca/norca/norca/mock"
	"github.com/bacanoo-io/norca/norca/norca/structs"
	"github.com/bacanoo-io/norca/norca/testutil"
)

// drainRecorder passes every RPC on and keeps the drain updates the client
// sends.
type drainRecorder struct {
	config.RPCHandler

	mu      sync.Mutex
	updates []structs.NodeUpdateDrainRequest
}

func (d *drainRecorder) RPC(method string, args, reply any) error {
	if method == "Node.UpdateDrain" {
		d.mu.Lock()
		d.updates = append(d.updates, *args.(*structs.NodeUpdateDrainRequest))
		d.mu.Unlock()
	}
	return d.RPCHandler.RPC(method, args, reply)
}

func (d *drainRecorder) drainUpdates() []structs.NodeUpdateDrainRequest {
	d.mu.Lock()
	defer d.mu.Unlock()
	return append([]structs.NodeUpdateDrainRequest(nil), d.updates...)
}

// getNode reads the node from the server with token.
func getNode(t *testing.T, srv *norca.Server, token, nodeID string) *structs.Node {
	t.Helper()
	req := structs.NodeSpecificRequest{
		NodeID:       nodeID,
		QueryOptions: structs.QueryOptions{Region: "global", AuthToken: token},
	}
	var resp structs.SingleNodeResponse
	must.NoError(t, srv.RPC("Node.GetNode", &req, &resp))
	return resp.Node
}

// waitRegistered waits until the client registered its node.
func waitRegistered(t *testing.T, c *Client) {
	t.Helper()
	select {
	case <-c.registeredCh:
	case <-time.After(10 * time.Second):
		t.Fatal("client did not register")
	}
}

// runSlowToDrainJob runs two allocations that migrate one at a time. On the
// only node the replacement of the first is never placed, so a drain that
// follows the migrate block holds the second until its deadline.
func runSlowToDrainJob(t *testing.T, srv *norca.Server) {
	t.Helper()
	job := mock.Job()
	job.ID = "slow-drain-" + uuid.Short()
	job.Constraints = nil
	job.TaskGroups[0].Constraints = nil
	job.TaskGroups[0].Count = 2
	job.TaskGroups[0].Migrate = structs.DefaultMigrateStrategy()
	job.TaskGroups[0].Migrate.MaxParallel = 1
	job.TaskGroups[0].Migrate.MinHealthyTime = 100 * time.Millisecond
	job.TaskGroups[0].Networks = []*structs.NetworkResource{}
	job.TaskGroups[0].Tasks[0] = &structs.Task{
		Name:      "mock",
		Driver:    "mock_driver",
		Config:    map[string]any{"run_for": "10m"},
		LogConfig: structs.DefaultLogConfig(),
		Resources: &structs.Resources{CPU: 50, MemoryMB: 25},
	}
	testutil.WaitForRunning(t, srv.RPC, job.Copy())
}

// A forced drain on shutdown stops every allocation at once: it does not
// wait for the migrate block, which here would hold the second allocation
// until the deadline of an hour.
func TestClient_SelfDrain_Force(t *testing.T) {
	ci.Parallel(t)

	srv, _, cleanupSRV := testServer(t, nil)
	defer cleanupSRV()
	testutil.WaitForLeader(t, srv.RPC)

	recorder := &drainRecorder{RPCHandler: srv}
	c1, cleanupC1 := TestClient(t, func(c *config.Config) {
		c.RPCHandler = recorder
		c.DevMode = false
		c.Drain = &config.DrainConfig{Deadline: time.Hour, Force: true}
	})
	defer cleanupC1()
	waitRegistered(t, c1)

	runSlowToDrainJob(t, srv)

	errCh := make(chan error, 1)
	go func() { errCh <- c1.Leave() }()
	select {
	case err := <-errCh:
		must.NoError(t, err)
	case <-time.After(30 * time.Second):
		t.Fatal("the forced drain did not end; it waits for the migrate block")
	}

	updates := recorder.drainUpdates()
	must.Len(t, 1, updates)
	strategy := updates[0].DrainStrategy
	must.NotNil(t, strategy)
	must.Eq(t, -1*time.Second, strategy.Deadline)
	must.True(t, strategy.ForceDeadline.IsZero())
	must.Eq(t, "shutting down", updates[0].Meta["message"])
	must.NotEq(t, "", updates[0].Meta[selfDrainMetaKey])
}

// The decision to give the node back its eligibility after the shutdown
// drain of the record.
func TestSelfDrainRestore(t *testing.T) {
	ci.Parallel(t)

	started := time.Unix(1700000000, 0)
	record := &cstructs.SelfDrain{ID: "drain-1", StartedAt: started}

	// drained is the node after its own shutdown drain completed; edit
	// changes the copy of a case.
	drained := func(edit func(*structs.Node)) *structs.Node {
		node := mock.Node()
		node.SchedulingEligibility = structs.NodeSchedulingIneligible
		node.LastDrain = &structs.DrainMetadata{
			StartedAt:  started,
			UpdatedAt:  started.Add(time.Minute),
			Status:     structs.DrainStatusComplete,
			AccessorID: structs.SelfDrainAccessor(node.ID),
			Meta:       map[string]string{"message": "shutting down", selfDrainMetaKey: "drain-1"},
		}
		node.Events = []*structs.NodeEvent{
			// An ineligible event older than the drain does not count.
			{Message: structs.NodeEligibilityEventIneligible, Timestamp: started.Add(-time.Hour)},
			{Message: norca.NodeDrainEventDrainSet, Subsystem: structs.NodeEventSubsystemDrain, Timestamp: started},
		}
		if edit != nil {
			edit(node)
		}
		return node
	}

	cases := []struct {
		name        string
		record      *cstructs.SelfDrain
		node        *structs.Node
		wantRestore bool
	}{
		{
			name:        "own drain",
			record:      record,
			node:        drained(nil),
			wantRestore: true,
		},
		{
			name:   "own drain still running",
			record: record,
			node: drained(func(n *structs.Node) {
				n.DrainStrategy = &structs.DrainStrategy{DrainSpec: structs.DrainSpec{Deadline: time.Hour}}
				n.LastDrain.Status = structs.DrainStatusDraining
			}),
			wantRestore: true,
		},
		{
			// The meta stays when the operator gives none.
			name:   "operator took the running drain over",
			record: record,
			node: drained(func(n *structs.Node) {
				n.DrainStrategy = &structs.DrainStrategy{DrainSpec: structs.DrainSpec{Deadline: time.Hour}}
				n.LastDrain.Status = structs.DrainStatusDraining
				n.LastDrain.AccessorID = "7a6b1c1e-operator"
			}),
		},
		{
			name:   "operator took the running drain over with ACLs off",
			record: record,
			node: drained(func(n *structs.Node) {
				n.DrainStrategy = &structs.DrainStrategy{DrainSpec: structs.DrainSpec{Deadline: time.Hour}}
				n.LastDrain.Status = structs.DrainStatusDraining
				n.LastDrain.AccessorID = ""
			}),
		},
		{
			name:   "drain the operator took over is complete",
			record: record,
			node:   drained(func(n *structs.Node) { n.LastDrain.AccessorID = "" }),
		},
		{
			name:   "operator drain later",
			record: record,
			node: drained(func(n *structs.Node) {
				n.LastDrain = &structs.DrainMetadata{
					StartedAt: started.Add(10 * time.Minute),
					Status:    structs.DrainStatusComplete,
					Meta:      map[string]string{"message": "maintenance"},
				}
			}),
		},
		{
			name:   "operator drain later with no meta",
			record: record,
			node: drained(func(n *structs.Node) {
				n.LastDrain = &structs.DrainMetadata{StartedAt: started.Add(10 * time.Minute)}
			}),
		},
		{
			// The drain took over one that the rebalancer started after the
			// client read the node.
			name:   "the rebalancer restores the node",
			record: record,
			node:   drained(func(n *structs.Node) { n.LastDrain.RebalanceRestore = true }),
		},
		{
			name:   "eligibility disabled later",
			record: record,
			node: drained(func(n *structs.Node) {
				n.Events = append(n.Events, &structs.NodeEvent{
					Message:   structs.NodeEligibilityEventIneligible,
					Subsystem: structs.NodeEventSubsystemCluster,
					Timestamp: started.Add(5 * time.Minute),
				})
			}),
		},
		{
			name:   "already eligible",
			record: record,
			node: drained(func(n *structs.Node) {
				n.SchedulingEligibility = structs.NodeSchedulingEligible
			}),
		},
		{
			name:   "no record",
			record: nil,
			node:   drained(nil),
		},
		{
			name:   "no last drain",
			record: record,
			node:   drained(func(n *structs.Node) { n.LastDrain = nil }),
		},
		{
			name:   "unknown node",
			record: record,
			node:   nil,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			restore, reason := selfDrainRestore(tc.record, tc.node)
			must.Eq(t, tc.wantRestore, restore)
			if tc.wantRestore {
				must.Eq(t, "", reason)
			} else {
				must.NotEq(t, "", reason)
			}
		})
	}
}

func TestSelfDrainStart(t *testing.T) {
	ci.Parallel(t)

	now := time.Unix(1700000600, 0)
	started := time.Unix(1700000000, 0)
	previous := &cstructs.SelfDrain{ID: "drain-1", StartedAt: started}

	node := func(edit func(*structs.Node)) *structs.Node {
		n := mock.Node()
		n.SchedulingEligibility = structs.NodeSchedulingEligible
		n.DrainStrategy = nil
		n.LastDrain = nil
		if edit != nil {
			edit(n)
		}
		return n
	}
	// ownDrain is the state after the earlier shutdown drain of previous.
	ownDrain := func(n *structs.Node) {
		n.SchedulingEligibility = structs.NodeSchedulingIneligible
		n.LastDrain = &structs.DrainMetadata{
			StartedAt:  started,
			Status:     structs.DrainStatusComplete,
			AccessorID: structs.SelfDrainAccessor(n.ID),
			Meta:       map[string]string{"message": "shutting down", selfDrainMetaKey: "drain-1"},
		}
	}
	operatorDrain := func(n *structs.Node) {
		n.SchedulingEligibility = structs.NodeSchedulingIneligible
		n.DrainStrategy = &structs.DrainStrategy{DrainSpec: structs.DrainSpec{Deadline: time.Hour}}
		n.LastDrain = &structs.DrainMetadata{
			StartedAt: now.Add(-time.Minute),
			Status:    structs.DrainStatusDraining,
			Meta:      map[string]string{"message": "maintenance"},
		}
	}

	cases := []struct {
		name     string
		previous *cstructs.SelfDrain
		node     *structs.Node
		readErr  error
		want     string // "new", "previous" or "" (no record)
	}{
		{name: "eligible node", node: node(nil), want: "new"},
		{name: "eligible node with an old record", previous: previous, node: node(nil), want: "new"},
		{
			name: "ineligible before the shutdown",
			node: node(func(n *structs.Node) {
				n.SchedulingEligibility = structs.NodeSchedulingIneligible
				n.Events = append(n.Events, &structs.NodeEvent{
					Message: structs.NodeEligibilityEventIneligible, Timestamp: now.Add(-10 * time.Minute),
				})
			}),
		},
		{name: "operator drain running at the shutdown", node: node(operatorDrain)},
		{name: "operator drain running after an own drain", previous: previous, node: node(operatorDrain)},
		{name: "earlier own drain not restored yet", previous: previous, node: node(ownDrain), want: "previous"},
		{
			name:     "earlier own drain still running",
			previous: previous,
			node: node(func(n *structs.Node) {
				ownDrain(n)
				n.DrainStrategy = &structs.DrainStrategy{DrainSpec: structs.DrainSpec{Deadline: time.Hour}}
				n.LastDrain.Status = structs.DrainStatusDraining
			}),
			want: "previous",
		},
		{
			name:     "earlier own drain taken over by an operator",
			previous: previous,
			node: node(func(n *structs.Node) {
				ownDrain(n)
				n.DrainStrategy = &structs.DrainStrategy{DrainSpec: structs.DrainSpec{Deadline: time.Hour}}
				n.LastDrain.Status = structs.DrainStatusDraining
				n.LastDrain.AccessorID = ""
			}),
		},
		{
			name:     "earlier own drain, then marked ineligible",
			previous: previous,
			node: node(func(n *structs.Node) {
				ownDrain(n)
				n.Events = append(n.Events, &structs.NodeEvent{
					Message: structs.NodeEligibilityEventIneligible, Timestamp: started.Add(time.Minute),
				})
			}),
		},
		{name: "the node cannot be read", node: nil, readErr: errors.New("no servers")},
		{name: "unknown node", node: nil},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			record, reason := selfDrainStart(tc.previous, tc.node, tc.readErr, now)
			switch tc.want {
			case "new":
				must.NotNil(t, record)
				must.NotEq(t, previous.ID, record.ID)
				must.Eq(t, 36, len(record.ID))
				must.Eq(t, now.UTC(), record.StartedAt)
				must.Eq(t, "", reason)
			case "previous":
				must.Eq(t, previous, record)
				must.Eq(t, "", reason)
			default:
				must.Nil(t, record)
				must.NotEq(t, "", reason)
			}
		})
	}
}

// After its own shutdown drain, a restarted client with the same state gives
// its node back the eligibility; after an operator marked the node
// ineligible again, it does not. Both forget the record. The servers run
// with ACLs: the node secret reads and drains its own node.
func TestClient_SelfDrain_RestoreEligibility(t *testing.T) {
	ci.Parallel(t)

	// disable and drain are what an operator does to the node.
	disable := func(t *testing.T, srv *norca.Server, root *structs.ACLToken, nodeID string) {
		req := &structs.NodeUpdateEligibilityRequest{
			NodeID:       nodeID,
			Eligibility:  structs.NodeSchedulingIneligible,
			WriteRequest: structs.WriteRequest{Region: "global", AuthToken: root.SecretID},
		}
		var resp structs.NodeEligibilityUpdateResponse
		must.NoError(t, srv.RPC("Node.UpdateEligibility", req, &resp))
	}
	drain := func(t *testing.T, srv *norca.Server, root *structs.ACLToken, nodeID string) {
		req := &structs.NodeUpdateDrainRequest{
			NodeID:        nodeID,
			DrainStrategy: &structs.DrainStrategy{DrainSpec: structs.DrainSpec{Deadline: time.Hour}},
			Meta:          map[string]string{"message": "maintenance"},
			WriteRequest:  structs.WriteRequest{Region: "global", AuthToken: root.SecretID},
		}
		var resp structs.NodeDrainUpdateResponse
		must.NoError(t, srv.RPC("Node.UpdateDrain", req, &resp))
	}

	cases := []struct {
		name string
		// before runs before the shutdown, after while the agent is down.
		before, after func(t *testing.T, srv *norca.Server, root *structs.ACLToken, nodeID string)
		wantRecord    bool
		wantEligible  string
	}{
		{
			name:         "own drain",
			wantRecord:   true,
			wantEligible: structs.NodeSchedulingEligible,
		},
		{
			name:         "eligibility disabled while the agent is down",
			after:        disable,
			wantRecord:   true,
			wantEligible: structs.NodeSchedulingIneligible,
		},
		{
			name:         "ineligible before the shutdown",
			before:       disable,
			wantEligible: structs.NodeSchedulingIneligible,
		},
		{
			// The node has no allocations: the drain of the operator may
			// be done by the shutdown, and the node ineligible.
			name:         "operator drain at the shutdown",
			before:       drain,
			wantEligible: structs.NodeSchedulingIneligible,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ci.Parallel(t)

			srv, _, root, cleanupSRV := testACLServer(t, nil)
			defer cleanupSRV()
			testutil.WaitForLeader(t, srv.RPC)

			// The two clients share the state dir: the second is the first
			// one restarted.
			stateDir := t.TempDir()
			recorder := &drainRecorder{RPCHandler: srv}
			newClient := func() (*Client, func() error) {
				return TestClient(t, func(c *config.Config) {
					c.RPCHandler = recorder
					c.ACLEnabled = true
					c.DevMode = false
					c.StateDir = stateDir
					c.Drain = &config.DrainConfig{Deadline: 10 * time.Second}
				})
			}

			c1, cleanupC1 := newClient()
			waitRegistered(t, c1)
			nodeID := c1.NodeID()
			if tc.before != nil {
				tc.before(t, srv, root, nodeID)
			}
			must.NoError(t, c1.Leave())

			record, err := c1.stateDB.GetSelfDrain()
			must.NoError(t, err)
			node := getNode(t, srv, root.SecretID, nodeID)
			must.Eq(t, structs.NodeSchedulingIneligible, node.SchedulingEligibility)
			must.NotNil(t, node.LastDrain)
			if tc.wantRecord {
				must.NotNil(t, record)
				must.Eq(t, record.ID, node.LastDrain.Meta[selfDrainMetaKey])
			} else {
				must.Nil(t, record, must.Sprint("a record of the shutdown drain of a node the operator made ineligible"))
				must.MapNotContainsKey(t, node.LastDrain.Meta, selfDrainMetaKey)
			}
			must.NoError(t, cleanupC1())

			if tc.after != nil {
				tc.after(t, srv, root, nodeID)
			}

			c2, cleanupC2 := newClient()
			defer func() { must.NoError(t, cleanupC2()) }()
			must.Eq(t, nodeID, c2.NodeID())

			must.Wait(t, wait.InitialSuccess(
				wait.ErrorFunc(func() error {
					record, err := c2.stateDB.GetSelfDrain()
					if err != nil {
						return err
					}
					if record != nil {
						return errors.New("the record of the shutdown drain is still stored")
					}
					return nil
				}),
				wait.Timeout(20*time.Second),
				wait.Gap(50*time.Millisecond),
			))
			must.Eq(t, tc.wantEligible, getNode(t, srv, root.SecretID, nodeID).SchedulingEligibility)

			// The restore is the only drain update of the second client.
			var restores []structs.NodeUpdateDrainRequest
			for _, update := range recorder.drainUpdates() {
				if update.Meta["message"] == selfDrainRestoreMessage {
					restores = append(restores, update)
				}
			}
			if tc.wantEligible == structs.NodeSchedulingEligible {
				must.Len(t, 1, restores)
				must.Nil(t, restores[0].DrainStrategy)
				must.True(t, restores[0].MarkEligible)
			} else {
				must.SliceEmpty(t, restores)
			}
		})
	}
}

// A client that shuts down while its node waits for the rebalancer leaves the
// restore to the servers: it keeps no record and does not make the node eligible.
// Only the registration after its restart tells the servers that it is back.
func TestClient_SelfDrain_RebalancerRestores(t *testing.T) {
	ci.Parallel(t)

	srv, _, cleanupSRV := testServer(t, nil)
	defer cleanupSRV()
	testutil.WaitForLeader(t, srv.RPC)

	stateDir := t.TempDir()
	recorder := &drainRecorder{RPCHandler: srv}
	newClient := func() (*Client, func() error) {
		return TestClient(t, func(c *config.Config) {
			c.RPCHandler = recorder
			c.DevMode = false
			c.StateDir = stateDir
			c.Drain = &config.DrainConfig{Deadline: 10 * time.Second}
		})
	}
	c1, cleanupC1 := newClient()
	waitRegistered(t, c1)
	nodeID := c1.NodeID()

	// The rebalance drain. The node has no allocations, so it completes.
	index, err := srv.State().LatestIndex()
	must.NoError(t, err)
	must.NoError(t, srv.State().UpdateNodeDrain(structs.NodeUpdateDrainRequestType, index+1, nodeID,
		&structs.DrainStrategy{DrainSpec: structs.DrainSpec{IgnoreSystemJobs: true}}, false, time.Now().Unix(),
		nil, map[string]string{structs.DrainMetaRebalance: "true"}, structs.RebalancerAccessorID))

	must.NoError(t, c1.Leave())
	record, err := c1.stateDB.GetSelfDrain()
	must.NoError(t, err)
	must.Nil(t, record)
	must.NoError(t, c1.registerNode(c1.secretNodeID()))
	node := getNode(t, srv, "", nodeID)
	must.True(t, node.LastDrainIsSelf())
	must.True(t, node.LastDrain.RebalanceRestore)
	must.True(t, node.LastDrain.ClientAway, must.Sprint("also after a late registration of the client that stops"))
	must.NoError(t, cleanupC1())

	c2, cleanupC2 := newClient()
	defer func() { must.NoError(t, cleanupC2()) }()
	must.Wait(t, wait.InitialSuccess(
		wait.BoolFunc(func() bool { return !getNode(t, srv, "", nodeID).LastDrain.ClientAway }),
		wait.Timeout(20*time.Second),
		wait.Gap(50*time.Millisecond),
	))
	must.Eq(t, nodeID, c2.NodeID())
	must.Wait(t, wait.InitialSuccess(
		wait.BoolFunc(func() bool { return getNode(t, srv, "", nodeID).RebalanceRestoreBlock() == "" }),
		wait.Timeout(20*time.Second),
		wait.Gap(50*time.Millisecond),
	))
	must.True(t, c2.restoreAfterSelfDrain())
	for _, update := range recorder.drainUpdates() {
		must.NotEq(t, selfDrainRestoreMessage, update.Meta["message"])
	}
	must.Eq(t, structs.NodeSchedulingIneligible, getNode(t, srv, "", nodeID).SchedulingEligibility)
}

// A client that drains itself for its shutdown keeps the record of that
// drain: the restore of an earlier one does not touch it.
func TestClient_SelfDrain_RestoreStopsOnShutdownDrain(t *testing.T) {
	ci.Parallel(t)

	srv, _, cleanupSRV := testServer(t, nil)
	defer cleanupSRV()
	testutil.WaitForLeader(t, srv.RPC)

	c1, cleanupC1 := TestClient(t, func(c *config.Config) {
		c.RPCHandler = srv
		c.DevMode = false
		c.Drain = &config.DrainConfig{Deadline: 10 * time.Second}
	})
	defer cleanupC1()
	waitRegistered(t, c1)

	must.NoError(t, c1.Leave())
	record, err := c1.stateDB.GetSelfDrain()
	must.NoError(t, err)
	must.NotNil(t, record)

	must.True(t, c1.restoreAfterSelfDrain())
	kept, err := c1.stateDB.GetSelfDrain()
	must.NoError(t, err)
	must.Eq(t, record, kept)
	must.Eq(t, structs.NodeSchedulingIneligible, getNode(t, srv, "", c1.NodeID()).SchedulingEligibility)
}

// An operator who changes or cancels the shutdown drain of a node while it
// runs takes it over: the restarted client leaves the node as it is, also
// when the update kept the meta of the drain. ACLs are off, so the update
// carries no accessor. A shutdown drain nobody touched is ended.
func TestClient_SelfDrain_RestoreAfterTakeover(t *testing.T) {
	ci.Parallel(t)

	cases := []struct {
		name string
		// takeover is the update of the operator; meta is that of the
		// running drain. nil: nobody touches the drain.
		takeover     func(meta map[string]string) *structs.NodeUpdateDrainRequest
		wantDraining bool
		wantEligible string
	}{
		{
			name:         "own drain still running",
			wantEligible: structs.NodeSchedulingEligible,
		},
		{
			// norca node drain -enable, without -m and -meta
			name: "drain updated without a meta",
			takeover: func(map[string]string) *structs.NodeUpdateDrainRequest {
				return &structs.NodeUpdateDrainRequest{
					DrainStrategy: &structs.DrainStrategy{DrainSpec: structs.DrainSpec{Deadline: 2 * time.Hour}},
				}
			},
			wantDraining: true,
			wantEligible: structs.NodeSchedulingIneligible,
		},
		{
			// norca node drain -disable -keep-ineligible sends the meta of
			// the drain back
			name: "drain canceled, the node kept ineligible",
			takeover: func(meta map[string]string) *structs.NodeUpdateDrainRequest {
				return &structs.NodeUpdateDrainRequest{Meta: meta}
			},
			wantEligible: structs.NodeSchedulingIneligible,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ci.Parallel(t)

			srv, _, cleanupSRV := testServer(t, nil)
			defer cleanupSRV()
			testutil.WaitForLeader(t, srv.RPC)

			c1, cleanupC1 := TestClient(t, func(c *config.Config) {
				c.RPCHandler = srv
				c.DevMode = false
			})
			defer cleanupC1()
			waitRegistered(t, c1)
			runSlowToDrainJob(t, srv)

			updateDrain := func(req *structs.NodeUpdateDrainRequest, token string) {
				t.Helper()
				req.NodeID = c1.NodeID()
				req.WriteRequest = structs.WriteRequest{Region: "global", AuthToken: token}
				var resp structs.NodeDrainUpdateResponse
				must.NoError(t, srv.RPC("Node.UpdateDrain", req, &resp))
			}

			// The state a client leaves that stopped before its shutdown
			// drain was done: the record, and the drain it started.
			record := &cstructs.SelfDrain{ID: uuid.Generate(), StartedAt: time.Now().UTC()}
			must.NoError(t, c1.stateDB.PutSelfDrain(record))
			updateDrain(&structs.NodeUpdateDrainRequest{
				DrainStrategy: &structs.DrainStrategy{DrainSpec: structs.DrainSpec{Deadline: time.Hour}},
				Meta:          map[string]string{"message": "shutting down", selfDrainMetaKey: record.ID},
			}, c1.secretNodeID())

			if tc.takeover != nil {
				updateDrain(tc.takeover(getNode(t, srv, "", c1.NodeID()).LastDrain.Meta), "")
			}
			before := getNode(t, srv, "", c1.NodeID())
			must.Eq(t, record.ID, before.LastDrain.Meta[selfDrainMetaKey])

			must.True(t, c1.restoreAfterSelfDrain())

			kept, err := c1.stateDB.GetSelfDrain()
			must.NoError(t, err)
			must.Nil(t, kept)
			after := getNode(t, srv, "", c1.NodeID())
			must.Eq(t, tc.wantDraining, after.DrainStrategy != nil)
			must.Eq(t, tc.wantEligible, after.SchedulingEligibility)
			if tc.wantDraining {
				must.Eq(t, 2*time.Hour, after.DrainStrategy.Deadline)
			}
		})
	}
}
