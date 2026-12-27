// Copyright (c) HashiCorp, Inc.
// Modifications Copyright (c) 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package client

import (
	"context"
	"fmt"
	"time"

	"github.com/bacanoo-io/norca/norca/client/config"
	cstructs "github.com/bacanoo-io/norca/norca/client/structs"
	"github.com/bacanoo-io/norca/norca/helper"
	"github.com/bacanoo-io/norca/norca/helper/uuid"
	"github.com/bacanoo-io/norca/norca/norca/structs"
)

const (
	// selfDrainMetaKey is the key of the drain meta that carries the ID of
	// the drain the client started on its own shutdown.
	selfDrainMetaKey = "norca_self_drain"

	// selfDrainRestoreMessage is the drain meta message of the update that
	// gives the node back its eligibility after its shutdown drain.
	selfDrainRestoreMessage = "eligible again after a shutdown drain"
)

// DrainSelf drains the node on the shutdown of the client (drain_on_shutdown)
// and waits until the drain is done or its time is up. The record of the
// drain is stored first, so that the restarted client knows the drain was
// its own; only for a node that is eligible and not draining (see
// selfDrainStart).
func (c *Client) DrainSelf() error {
	conf := c.GetConfig()
	drainSpec := conf.Drain
	if drainSpec == nil {
		return nil
	}

	logger := c.logger.Named("drain")

	now := time.Now()
	record := c.startSelfDrain(now)
	meta := map[string]string{"message": "shutting down"}
	drainID := ""
	if record != nil {
		meta[selfDrainMetaKey] = record.ID
		drainID = record.ID
	}

	spec := structs.DrainSpec{
		Deadline:         drainSpec.Deadline,
		IgnoreSystemJobs: drainSpec.IgnoreSystemJobs,
	}
	if drainSpec.Force {
		// A negative deadline is a forced drain: the servers stop every
		// allocation at once.
		spec.Deadline = -1 * time.Second
	}
	drainReq := &structs.NodeUpdateDrainRequest{
		NodeID: c.NodeID(),
		DrainStrategy: &structs.DrainStrategy{
			DrainSpec: spec,
			StartedAt: now,
			Shutdown:  true,
		},
		MarkEligible: false,
		Meta:         meta,
		WriteRequest: structs.WriteRequest{
			Region: c.Region(), AuthToken: c.secretNodeID()},
	}
	if spec.Deadline > 0 {
		drainReq.DrainStrategy.ForceDeadline = now.Add(spec.Deadline)
	}

	var drainResp structs.NodeDrainUpdateResponse
	err := c.RPC("Node.UpdateDrain", drainReq, &drainResp)
	if err != nil {
		return err
	}

	// The wait ends with the time of the drain and a margin: if the context
	// ended at the deadline, the servers would reach the deadline but not
	// record it before the wait ends, and the wait would report a spurious
	// error. A drain without a deadline is waited for without a limit; the
	// agent and the init system (ex systemd) still end it eventually.
	ctx := context.Background()
	if timeout, limited := drainSpec.SelfDrainTimeout(conf.MaxKillTimeout); limited {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, timeout)
		defer cancel()
	}
	statusCheckInterval := time.Second

	logger.Info("monitoring self-drain", "drain_id", drainID, "force", drainSpec.Force)
	err = c.pollServerForDrainStatus(ctx, statusCheckInterval)
	switch err {
	case nil:
		logger.Debug("self-drain complete")
		return nil
	case context.DeadlineExceeded, context.Canceled:
		logger.Error("self-drain exceeded deadline")
		return fmt.Errorf("self-drain exceeded deadline")
	default:
		logger.Error("could not check node status, falling back to local status checks", "error", err)
	}

	err = c.pollLocalStatusForDrainStatus(ctx, statusCheckInterval, drainSpec)
	if err != nil {
		return fmt.Errorf("self-drain exceeded deadline")
	}

	logger.Debug("self-drain complete")
	return nil
}

// startSelfDrain stops the restore of the eligibility after an earlier
// shutdown drain, reads the node from the servers and stores the record of
// the drain that starts at now when the eligibility may come back after it
// (see selfDrainStart). It returns the record, nil when it stores none: the
// node then stays ineligible after the restart, until an operator marks it
// eligible. The drain goes on either way.
func (c *Client) startSelfDrain(now time.Time) *cstructs.SelfDrain {
	logger := c.logger.Named("drain")

	// From now on the record is this drain's: no restore may use it.
	c.selfDrainLock.Lock()
	c.selfDraining = true
	previous, err := c.stateDB.GetSelfDrain()
	c.selfDrainLock.Unlock()
	if err != nil {
		logger.Error("could not read the record of an earlier shutdown drain", "error", err)
		previous = nil
	}

	nodeReq := &structs.NodeSpecificRequest{
		NodeID:   c.NodeID(),
		SecretID: c.secretNodeID(),
		QueryOptions: structs.QueryOptions{
			Region: c.Region(), AuthToken: c.secretNodeID()},
	}
	var nodeResp structs.SingleNodeResponse
	readErr := c.RPC("Node.GetNode", nodeReq, &nodeResp)
	record, reason := selfDrainStart(previous, nodeResp.Node, readErr, now)

	c.selfDrainLock.Lock()
	defer c.selfDrainLock.Unlock()
	if err := c.stateDB.PutSelfDrain(record); err != nil {
		if record != nil {
			logger.Error("could not store the record of the shutdown drain; the node stays ineligible after the restart",
				"error", err)
			return nil
		}
		logger.Error("could not delete the record of an earlier shutdown drain", "error", err)
	}
	if record == nil {
		logger.Info("the node stays ineligible after its shutdown drain", "reason", reason)
	}
	return record
}

// drainsItself returns whether the client drains its node for its shutdown.
func (c *Client) drainsItself() bool {
	c.selfDrainLock.Lock()
	defer c.selfDrainLock.Unlock()
	return c.selfDraining
}

// selfDrainStart decides whether the shutdown drain that starts at now gets
// a record, so that the restarted client may make the node eligible again.
// It does only for a node that is eligible and not draining: a node that an
// operator drains or marked ineligible stays so. A node still ineligible or
// draining after an earlier shutdown drain whose restore has not happened
// keeps the record of that drain. When the node could not be read
// (readErr), there is no record: the cautious side. reason says why there
// is none.
func selfDrainStart(previous *cstructs.SelfDrain, node *structs.Node, readErr error, now time.Time) (*cstructs.SelfDrain, string) {
	switch {
	case readErr != nil:
		return nil, "the node could not be read from the servers: " + readErr.Error()
	case node == nil:
		return nil, "the servers do not know the node"
	case node.SchedulingEligibility != structs.NodeSchedulingEligible || node.DrainStrategy != nil:
		if restore, _ := selfDrainRestore(previous, node); restore {
			return previous, ""
		}
		if node.RebalanceRestores() {
			return nil, "the rebalancer makes it eligible after the restart"
		}
		if node.DrainStrategy != nil {
			return nil, "the node was draining when the shutdown drain started"
		}
		return nil, "the node was ineligible when the shutdown drain started"
	}
	return &cstructs.SelfDrain{ID: uuid.Generate(), StartedAt: now.UTC()}, ""
}

// restoreAfterSelfDrain gives the node back its scheduling eligibility after
// the drain the client started on its last shutdown, when that drain made
// the node ineligible and nothing else has since (see selfDrainRestore). The
// record of the drain is deleted afterwards, whatever the decision. It
// reports whether the client is done with the record; false asks for another
// attempt, at the next heartbeat.
func (c *Client) restoreAfterSelfDrain() (done bool) {
	c.selfDrainLock.Lock()
	defer c.selfDrainLock.Unlock()

	// This client drains itself for its shutdown: the record is that drain's,
	// for the next start.
	if c.selfDraining {
		return true
	}

	logger := c.logger.Named("drain")
	record, err := c.stateDB.GetSelfDrain()
	if err != nil {
		logger.Error("could not read the record of the shutdown drain", "error", err)
		return false
	}
	if record == nil {
		return true
	}

	nodeReq := &structs.NodeSpecificRequest{
		NodeID:   c.NodeID(),
		SecretID: c.secretNodeID(),
		QueryOptions: structs.QueryOptions{
			Region: c.Region(), AuthToken: c.secretNodeID()},
	}
	var nodeResp structs.SingleNodeResponse
	if err := c.RPC("Node.GetNode", nodeReq, &nodeResp); err != nil {
		logger.Warn("could not read the node after its shutdown drain, retrying at the next heartbeat",
			"drain_id", record.ID, "error", err)
		return false
	}

	restore, reason := selfDrainRestore(record, nodeResp.Node)
	if restore {
		drainReq := &structs.NodeUpdateDrainRequest{
			NodeID:        c.NodeID(),
			DrainStrategy: nil,
			MarkEligible:  true,
			Meta:          map[string]string{"message": selfDrainRestoreMessage},
			WriteRequest: structs.WriteRequest{
				Region: c.Region(), AuthToken: c.secretNodeID()},
		}
		var drainResp structs.NodeDrainUpdateResponse
		if err := c.RPC("Node.UpdateDrain", drainReq, &drainResp); err != nil {
			logger.Warn("could not mark the node eligible after its shutdown drain, retrying at the next heartbeat",
				"drain_id", record.ID, "error", err)
			return false
		}
		logger.Info("node eligible again after its shutdown drain", "drain_id", record.ID)
	} else {
		logger.Info("not restoring the eligibility after the shutdown drain",
			"drain_id", record.ID, "reason", reason)
	}

	if err := c.stateDB.PutSelfDrain(nil); err != nil {
		logger.Error("could not delete the record of the shutdown drain", "error", err)
		return false
	}
	return true
}

// selfDrainRestore decides whether the node gets back its scheduling
// eligibility after the shutdown drain of record. It does only when the last
// drain of the node is that drain (a later drain of an operator replaces
// LastDrain) and still the node's own, the node is ineligible, and no one
// marked it ineligible after the drain started. The drain may still run: the
// restore then ends it. reason says why not.
//
// The meta alone does not tell whose the drain is: an operator who updates
// the running drain without a meta, or cancels it with norca node drain
// -disable, leaves the ID of record in it. The accessor does: the servers
// replace the mark of the node's own drain with every update by anyone else,
// also with ACLs off.
func selfDrainRestore(record *cstructs.SelfDrain, node *structs.Node) (restore bool, reason string) {
	switch {
	case record == nil:
		return false, "no shutdown drain is recorded"
	case node == nil:
		return false, "the servers do not know the node"
	case node.SchedulingEligibility != structs.NodeSchedulingIneligible:
		return false, "the node is already eligible"
	case node.LastDrain == nil || node.LastDrain.Meta[selfDrainMetaKey] != record.ID:
		return false, "the last drain of the node is not its shutdown drain"
	case !node.LastDrainIsSelf():
		return false, "someone else updated or canceled the shutdown drain of the node"
	case node.RebalanceRestores():
		// A rebalance drain started just before the shutdown drain. The
		// client does not know what the servers do after it (after_drain).
		return false, "the rebalancer makes the node eligible"
	}
	for _, event := range node.Events {
		if event != nil &&
			event.Message == structs.NodeEligibilityEventIneligible &&
			event.Timestamp.After(node.LastDrain.StartedAt) {
			return false, "the node was marked ineligible after its shutdown drain started"
		}
	}
	return true, ""
}

// pollServerForDrainStatus will poll the server periodically for the client's
// drain status, returning an error if the context expires or get any error from
// the RPC call. If this function returns nil, the drain was successful.
func (c *Client) pollServerForDrainStatus(ctx context.Context, interval time.Duration) error {
	timer, stop := helper.NewSafeTimer(0)
	defer stop()

	statusReq := &structs.NodeSpecificRequest{
		NodeID:   c.NodeID(),
		SecretID: c.secretNodeID(),
		QueryOptions: structs.QueryOptions{
			Region: c.Region(), AuthToken: c.secretNodeID()},
	}
	var statusResp structs.SingleNodeResponse

	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-timer.C:
			err := c.RPC("Node.GetNode", statusReq, &statusResp)
			if err != nil {
				return err
			}
			// clean room bugfix: this checked &statusResp != nil, which is
			// always true, and then read the node, which is nil when the
			// server no longer has it (with ACLs off the secret of a purged
			// node is not refused), a nil dereference. A node the server
			// forgot has no drain left to wait for.
			if statusResp.Node == nil || statusResp.Node.DrainStrategy == nil {
				return nil
			}
			timer.Reset(interval)
		}
	}
}

// pollLocalStatusForDrainStatus polls the local allocrunner state periodicially
// for the client status of all allocation runners, returning an error if the
// context expires or get any error from the RPC call. If this function returns
// nil, the drain was successful. This is a fallback function in case polling
// the server fails.
func (c *Client) pollLocalStatusForDrainStatus(ctx context.Context,
	interval time.Duration, drainSpec *config.DrainConfig) error {

	// drainIsDone is its own function scope so we can release the allocLock
	// between poll attempts
	drainIsDone := func() bool {
		c.allocLock.RLock()
		defer c.allocLock.RUnlock()
		for _, runner := range c.allocs {

			// note: allocs in runners should never be nil or have a nil Job but
			// if they do we can safely assume the runner is done with it
			alloc := runner.Alloc()
			if alloc != nil && !alloc.ClientTerminalStatus() {
				if !drainSpec.IgnoreSystemJobs {
					return false
				}
				if alloc.Job == nil {
					continue
				}
				if alloc.Job.Type != structs.JobTypeSystem {
					return false
				}
			}
		}
		return true
	}

	timer, stop := helper.NewSafeTimer(0)
	defer stop()

	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-timer.C:
			if drainIsDone() {
				return nil
			}
			timer.Reset(interval)
		}

	}
}
