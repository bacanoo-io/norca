// Copyright (c) HashiCorp, Inc.
// Modifications Copyright (c) 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package norca

import (
	"errors"
	"maps"
	"slices"
	"sync"
	"time"

	log "github.com/hashicorp/go-hclog"
	memdb "github.com/hashicorp/go-memdb"
	metrics "github.com/hashicorp/go-metrics"

	"github.com/bacanoo-io/norca/norca/helper"
	"github.com/bacanoo-io/norca/norca/norca/structs"
)

const (
	// heartbeatNotLeader is the error string returned when the heartbeat request
	// couldn't be completed since the server is not the leader.
	heartbeatNotLeader = "failed to reset heartbeat since server is not leader"

	// NodeHeartbeatEventMissed is the event used when the Nodes heartbeat is
	// missed.
	NodeHeartbeatEventMissed = "Node heartbeat missed"

	// invalidateRetryInterval is the retryInterval of the servers.
	invalidateRetryInterval = 10 * time.Second
)

var (
	// heartbeatNotLeaderErr is the error returned when the heartbeat request
	// couldn't be completed since the server is not the leader.
	heartbeatNotLeaderErr = errors.New(heartbeatNotLeader)

	// errHeartbeatTooLate answers a heartbeat that came while the leader gave the node up.
	errHeartbeatTooLate = errors.New("the heartbeat came too late, the node was given up in this moment; send another one")
)

// nodeHeartbeater is used to track expiration times of node heartbeats. If it
// detects an expired node, the node status is updated to be 'down'.
type nodeHeartbeater struct {
	srv    *Server
	logger log.Logger

	// heartbeatTimers track the expiration time of each heartbeat that has
	// a TTL. On expiration, the node status is updated to be 'down'.
	heartbeatTimers     map[string]*nodeTimer
	heartbeatTimersLock sync.Mutex

	// unheard are the nodes, by ID, that were not down when this server became the leader, and of
	// which it has not heard since. They look ready in the state and can be gone all the same.
	// A node leaves it with its first heartbeat, or once its timer expired and it was marked, so
	// it is empty after failoverTTL. It is nil until the timers are set up, and has the
	// lock of the timers.
	unheard map[string]struct{}

	// losses are the nodes, by ID, that are being marked because their timer ran out. The
	// channel is closed when that is done. It has the lock of the timers.
	losses map[string]chan struct{}

	// retryInterval is how long the leader waits, and up to as long again, before it tries again to
	// mark a node whose heartbeat is missing.
	retryInterval time.Duration
}

// nodeTimer is the timer of the next heartbeat of a node (Norca).
type nodeTimer struct {
	*time.Timer
	end time.Time // when the timer runs out

	// told is the latest time until which the node can have been told to wait. The timer never
	// ends before it, and the grace: the node may count on it, when the answer to a later
	// heartbeat, which gave it less, did not arrive.
	told time.Time

	clock nodeClock // what the heartbeats said about the clock of the node
}

// newNodeHeartbeater returns a new node heartbeater used to detect and act on
// failed node heartbeats.
func newNodeHeartbeater(s *Server) *nodeHeartbeater {
	return &nodeHeartbeater{
		srv:           s,
		logger:        s.logger.Named("heartbeat"),
		retryInterval: invalidateRetryInterval,
	}
}

// initializeHeartbeatTimers is used when a leader is newly elected to create
// a new map to track heartbeat expiration and to reset all the timers from
// the previously known set of timers.
func (h *nodeHeartbeater) initializeHeartbeatTimers() error {
	// Scan all nodes and reset their timer
	snap, err := h.srv.fsm.State().Snapshot()
	if err != nil {
		return err
	}

	// Get an iterator over nodes
	ws := memdb.NewWatchSet()
	iter, err := snap.Nodes(ws)
	if err != nil {
		return err
	}

	h.heartbeatTimersLock.Lock()
	defer h.heartbeatTimersLock.Unlock()
	h.unheard = map[string]struct{}{}

	var expected []string    // the nodes that are not down
	var wentDown []time.Time // when the others went down
	for raw := iter.Next(); raw != nil; raw = iter.Next() {
		node := raw.(*structs.Node)
		if node.TerminalStatus() {
			// The stored time has no fraction of a second.
			wentDown = append(wentDown, time.Unix(node.StatusUpdatedAt+1, 0))
			continue
		}
		// One with a timer sent a heartbeat while the leader still began.
		if _, isHeard := h.heartbeatTimers[node.ID]; !isHeard {
			h.unheard[node.ID] = struct{}{}
		}
		expected = append(expected, node.ID)
	}

	now := time.Now()
	ttl, told := h.failoverTTL(len(expected), wentDown)
	if ttl > h.srv.config.FailoverHeartbeatTTL {
		h.logger.Info("the nodes can have been told to wait longer than failover_heartbeat_ttl for their next heartbeat",
			"nodes", len(expected), "ttl", ttl)
	}
	for _, id := range expected {
		h.resetHeartbeatTimerLocked(id, ttl).told = now.Add(told)
	}
	return nil
}

// heartbeatInterval returns the shortest time that a node is told to wait for its next heartbeat
// when n nodes send them. The longest is twice as much.
func (h *nodeHeartbeater) heartbeatInterval(n int) time.Duration {
	return helper.RateScaledInterval(h.srv.config.MaxHeartbeatsPerSecond, h.srv.config.MinHeartbeatTTL, n)
}

// failoverTTL returns how long a new leader waits for the first heartbeat of a node, when it
// expects those of n nodes and others went down at the given times. It does not know what the
// previous leader told a node, so it waits as long as that can have been, and the grace, but not
// less than FailoverHeartbeatTTL. told is how long the node can have been told to wait.
func (h *nodeHeartbeater) failoverTTL(n int, wentDown []time.Time) (ttl, told time.Duration) {
	now := time.Now()
	longest := 2 * h.heartbeatInterval(n)

	// Before a node went down it counted too, and the others were told to wait longer. What is
	// left of that wait matters when many went down just now.
	slices.SortFunc(wentDown, func(a, b time.Time) int { return b.Compare(a) })
	for i, at := range wentDown {
		since := max(0, now.Sub(at)) // the clock of the previous leader can be ahead
		longest = max(longest, 2*h.heartbeatInterval(n+i+1)-since)
	}
	return max(h.srv.config.FailoverHeartbeatTTL, longest+h.srv.config.HeartbeatGrace), longest
}

// resetHeartbeatTimer is used to reset the TTL of a heartbeat.
// This can be used for new heartbeats and existing ones.
//
// A heartbeat can come before it is due and be given less time than the one before. When this
// answer does not arrive, the node goes on with the one before, so that one holds too (Norca).
func (h *nodeHeartbeater) resetHeartbeatTimer(id string) (time.Duration, error) {
	h.heartbeatTimersLock.Lock()
	defer h.heartbeatTimersLock.Unlock()
	return h.resetHeartbeatTimerOfLeaderLocked(id)
}

func (h *nodeHeartbeater) resetHeartbeatTimerOfLeaderLocked(id string) (time.Duration, error) {
	// Do not create a timer for the node since we are not the leader. This
	// check avoids the race in which leadership is lost but a timer is created
	// on this server since it was servicing an RPC during a leadership loss.
	if !h.srv.IsLeader() {
		h.logger.Debug("ignoring resetting node TTL since this server is not the leader", "node_id", id)
		return 0, heartbeatNotLeaderErr
	}

	delete(h.unheard, id)

	// Compute the target TTL value
	ttl := h.heartbeatInterval(len(h.heartbeatTimers))
	ttl += helper.RandomStagger(ttl)

	// Reset the TTL
	now := time.Now()
	told := now.Add(ttl)
	if before, ok := h.heartbeatTimers[id]; ok && before.told.After(told) {
		told = before.told
	}
	h.resetHeartbeatTimerLocked(id, told.Sub(now)+h.srv.config.HeartbeatGrace).told = told
	return ttl, nil
}

// heartbeat starts the timer of a node that was heard, and returns the time that it is told.
//
// When the node is being marked in this moment, it waits for the end of that. It returns an error
// if the node was given up, also when that was after the caller read the state. With a new time
// the node would go on with its allocations for that time, while they are replaced. The client
// tries again after a second or two, and is taken back then as a node that was down (Norca).
func (h *nodeHeartbeater) heartbeat(id string) (time.Duration, error) {
	for {
		h.heartbeatTimersLock.Lock()
		loss := h.losses[id]
		if loss == nil {
			defer h.heartbeatTimersLock.Unlock()
			// Under the lock, so that no loss can begin between the two. One that ended has
			// written the status.
			if err := h.givenUp(id); err != nil {
				return 0, err
			}
			return h.resetHeartbeatTimerOfLeaderLocked(id)
		}
		h.heartbeatTimersLock.Unlock()

		select {
		case <-loss:
		case <-h.srv.shutdownCh:
			return 0, heartbeatNotLeaderErr
		}
	}
}

// givenUp returns an error if the state has the node as one that was given up, or not at all.
func (h *nodeHeartbeater) givenUp(id string) error {
	node, err := h.srv.State().NodeByID(nil, id)
	if err != nil {
		return err
	}
	if node == nil || node.TerminalStatus() || node.Status == structs.NodeStatusDisconnected {
		return errHeartbeatTooLate
	}
	return nil
}

// beginLossLocked removes the timer of a node that ran out, and makes the heartbeats of the node
// wait until endLossLocked. The lock of the timers is held.
func (h *nodeHeartbeater) beginLossLocked(id string) {
	if timer, ok := h.heartbeatTimers[id]; ok {
		timer.Stop()
		delete(h.heartbeatTimers, id)
	}
	if _, ok := h.losses[id]; !ok {
		if h.losses == nil {
			h.losses = map[string]chan struct{}{}
		}
		h.losses[id] = make(chan struct{})
	}
}

func (h *nodeHeartbeater) endLossLocked(id string) {
	if loss, ok := h.losses[id]; ok {
		close(loss)
		delete(h.losses, id)
	}
}

// unheardNodes returns a function that reports whether the leader has not heard of the node since
// it took over, nil when it has heard of all. Until the timers are set up it has heard of none.
func (h *nodeHeartbeater) unheardNodes() func(nodeID string) bool {
	h.heartbeatTimersLock.Lock()
	defer h.heartbeatTimersLock.Unlock()
	switch {
	case h.unheard == nil:
		return func(string) bool { return true }
	case len(h.unheard) == 0:
		return nil
	}
	unheard := maps.Clone(h.unheard)
	return func(nodeID string) bool {
		_, ok := unheard[nodeID]
		return ok
	}
}

// resetHeartbeatTimerLocked is used to reset a heartbeat timer
// assuming the heartbeatTimerLock is already held
func (h *nodeHeartbeater) resetHeartbeatTimerLocked(id string, ttl time.Duration) *nodeTimer {
	// Ensure a timer map exists
	if h.heartbeatTimers == nil {
		h.heartbeatTimers = make(map[string]*nodeTimer)
	}

	// Renew the heartbeat timer if it exists
	end := time.Now().Add(ttl)
	if timer, ok := h.heartbeatTimers[id]; ok {
		timer.end = end
		timer.Reset(ttl)
		return timer
	}

	// Create a new timer to track expiration of this heartbeat
	timer := &nodeTimer{end: end}
	timer.Timer = time.AfterFunc(ttl, func() {
		if h.expired(id, timer) {
			h.invalidateHeartbeat(id)
		}
	})
	h.heartbeatTimers[id] = timer
	return timer
}

// expired tells whether a timer that fired has run out, and begins the loss of its node. It has
// not when a heartbeat came in that moment: its node was told to go on. Nor is it the timer of the
// node any more when the node was given up, or cleared, since it fired (Norca).
func (h *nodeHeartbeater) expired(id string, timer *nodeTimer) bool {
	h.heartbeatTimersLock.Lock()
	defer h.heartbeatTimersLock.Unlock()
	if h.heartbeatTimers[id] != timer || time.Now().Before(timer.end) {
		return false
	}
	h.beginLossLocked(id)
	return true
}

// invalidateHeartbeat is invoked when a heartbeat TTL is reached and we
// need to invalidate the heartbeat.
//
// When that fails it is tried again. The node sends nothing that would start a new timer, so it
// would look ready until the next change of the leader, and its allocations would have no
// replacement (Norca).
func (h *nodeHeartbeater) invalidateHeartbeat(id string) {
	defer metrics.MeasureSince([]string{"server", "heartbeat", "invalidate"}, time.Now())
	h.heartbeatTimersLock.Lock()
	h.beginLossLocked(id)
	h.heartbeatTimersLock.Unlock()

	// It looks ready until its new status is written below.
	failed := false
	defer func() {
		h.heartbeatTimersLock.Lock()
		defer h.heartbeatTimersLock.Unlock()
		h.endLossLocked(id)
		if !failed {
			delete(h.unheard, id)
			return
		}
		// A timer that is there is of a heartbeat that came meanwhile.
		if _, ok := h.heartbeatTimers[id]; !ok && h.srv.IsLeader() {
			h.resetHeartbeatTimerLocked(id, h.retryInterval+helper.RandomStagger(h.retryInterval))
		}
	}()

	// Do not invalidate the node since we are not the leader. This check avoids
	// the race in which leadership is lost but a timer is created on this
	// server since it was servicing an RPC during a leadership loss.
	if !h.srv.IsLeader() {
		h.logger.Debug("ignoring node TTL since this server is not the leader", "node_id", id)
		return
	}

	// A node that was garbage collected while its timer ran has no status
	// left to change.
	node, err := h.srv.State().NodeByID(nil, id)
	if err != nil {
		h.logger.Error("error retrieving node by id", "error", err)
		return
	}
	if node == nil {
		h.logger.Debug("ignoring node TTL of a node that no longer exists", "node_id", id)
		return
	}

	h.logger.Warn("node TTL expired", "node_id", id)

	canDisconnect, hasPendingReconnects := h.disconnectState(id)

	// Make a request to update the node status
	req := structs.NodeUpdateStatusRequest{
		NodeID:    id,
		Status:    structs.NodeStatusDown,
		NodeEvent: structs.NewNodeEvent().SetSubsystem(structs.NodeEventSubsystemCluster).SetMessage(NodeHeartbeatEventMissed),
		WriteRequest: structs.WriteRequest{
			Region: h.srv.config.Region,
			// clean room bugfix: Node.UpdateStatus now checks the caller;
			// the leader marks the node down with its own token.
			AuthToken: h.srv.getLeaderAcl(),
		},
	}

	if canDisconnect && hasPendingReconnects {
		req.Status = structs.NodeStatusDisconnected
	}
	if node.Status == structs.NodeStatusDown {
		// The try before wrote the status, and something after it failed.
		req.NodeEvent = nil
	}
	var resp structs.NodeUpdateResponse

	if err := h.srv.RPC("Node.UpdateStatus", &req, &resp); err != nil {
		h.logger.Error("update node status failed, it is tried again", "node_id", id, "error", err)
		failed = true
	}
}

func (h *nodeHeartbeater) disconnectState(id string) (bool, bool) {
	node, err := h.srv.State().NodeByID(nil, id)
	if err != nil {
		h.logger.Error("error retrieving node by id", "error", err)
		return false, false
	}
	if node == nil {
		return false, false
	}

	// Exit if the node is already down or just initializing.
	if node.Status == structs.NodeStatusDown || node.Status == structs.NodeStatusInit {
		return false, false
	}

	allocs, err := h.srv.State().AllocsByNode(nil, id)
	if err != nil {
		h.logger.Error("error retrieving allocs by node", "error", err)
		return false, false
	}

	now := time.Now().UTC()
	// Check if the node has any allocs that are configured with max_client_disconnect,
	// that are past the disconnect window, and if so, whether it has at least one
	// alloc that isn't yet expired.
	nodeCanDisconnect := false
	for _, alloc := range allocs {
		allocCanDisconnect := alloc.DisconnectTimeout(now).After(now)
		// Only process this until we find that at least one alloc is configured
		// with max_client_disconnect.
		if !nodeCanDisconnect && allocCanDisconnect {
			nodeCanDisconnect = true
		}
		// Only process this until we find one that we want to run and has not
		// yet expired.
		if allocCanDisconnect &&
			alloc.DesiredStatus == structs.AllocDesiredStatusRun &&
			!alloc.Expired(now) {
			return true, true
		}
	}

	return nodeCanDisconnect, false
}

// clearHeartbeatTimer is used to clear the heartbeat time for
// a single heartbeat. This is used when a heartbeat is destroyed
// explicitly and no longer needed.
func (h *nodeHeartbeater) clearHeartbeatTimer(id string) error {
	h.heartbeatTimersLock.Lock()
	defer h.heartbeatTimersLock.Unlock()

	if timer, ok := h.heartbeatTimers[id]; ok {
		timer.Stop()
		delete(h.heartbeatTimers, id)
	}
	delete(h.unheard, id)
	return nil
}

// clearAllHeartbeatTimers is used when a leader is stepping
// down and we no longer need to track any heartbeat timers.
func (h *nodeHeartbeater) clearAllHeartbeatTimers() error {
	h.heartbeatTimersLock.Lock()
	defer h.heartbeatTimersLock.Unlock()

	for _, t := range h.heartbeatTimers {
		t.Stop()
	}
	h.heartbeatTimers, h.unheard = nil, nil
	return nil
}

// heartbeatStats is a long running routine used to capture
// the number of active heartbeats being tracked
func (h *nodeHeartbeater) heartbeatStats() {
	for {
		select {
		case <-time.After(5 * time.Second):
			metrics.SetGauge([]string{"server", "heartbeat", "active"}, float32(h.activeHeartbeats()))

		case <-h.srv.shutdownCh:
			return
		}
	}
}

// activeHeartbeats returns the number of nodes whose heartbeat is tracked
// (on the leader; none elsewhere).
func (h *nodeHeartbeater) activeHeartbeats() int {
	h.heartbeatTimersLock.Lock()
	defer h.heartbeatTimersLock.Unlock()
	return len(h.heartbeatTimers)
}
