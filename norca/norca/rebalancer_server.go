// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package norca

import (
	"fmt"
	"time"

	"github.com/bacanoo-io/norca/norca/acl"
	"github.com/bacanoo-io/norca/norca/norca/rebalancer"
	"github.com/bacanoo-io/norca/norca/norca/structs"
)

// rebalancerACLPolicy is the only permission of the rebalancer's system
// identity: it may drain nodes and change their eligibility, nothing else.
// It may not write the placement hint of an allocation itself
// (Alloc.UpdateDesiredTransition needs a management token and refuses the
// hint for every caller): the drainer writes it from the drain.
const rebalancerACLPolicy = `node { policy = "write" }`

// rebalancerWriteTimeout bounds a write of the rebalancer, so that losing
// leadership, which waits for the running pass, never waits on a hung
// write.
const rebalancerWriteTimeout = 10 * time.Second

// rebalancerWriteHold is how long a write of the rebalancer that timed out
// may still apply after the timeout (rebalancer.Deps.WriteHold). The call
// goes on in the background: raftApply may wait up to enqueueLimit to
// enqueue the log, and the hold adds rebalancerWriteTimeout for the time
// the call takes to reach the apply and the enqueued log to commit.
const rebalancerWriteHold = enqueueLimit + rebalancerWriteTimeout

// errRebalancerNotLeader is the error of a write of the rebalancer on a
// server that is not the leader. It is rebalancer.ErrNotLeader, so that a
// manual move that loses leadership before its write fails as one refused
// at its entry.
var errRebalancerNotLeader = rebalancer.ErrNotLeader

var (
	// rebalancerACLToken is the system identity of the rebalancer. It is
	// never stored in the state store; the leader recognizes it by the
	// in-memory secret generated when leadership is established.
	rebalancerACLToken = &structs.ACLToken{
		AccessorID: structs.RebalancerAccessorID,
		Name:       "Built-in rebalancer",
		Type:       structs.ACLClientToken,
	}

	// rebalancerACL is the resolved ACL of rebalancerACLToken.
	rebalancerACL = func() *acl.ACL {
		policy, err := acl.Parse(rebalancerACLPolicy)
		if err != nil {
			panic(err)
		}
		aclObj, err := acl.NewACL(false, []*acl.Policy{policy})
		if err != nil {
			panic(err)
		}
		return aclObj
	}()
)

// setupRebalancer creates the rebalancer. It runs only on the leader (see
// establishLeadership) and only when enabled in the configuration.
func (s *Server) setupRebalancer() error {
	cfg := s.config.Rebalancer
	if cfg == nil {
		cfg = rebalancer.DefaultConfig()
	}

	r, err := rebalancer.New(s.logger, cfg, &rebalancer.Deps{
		Snapshot:  func() (rebalancer.StateReader, error) { return s.fsm.State().Snapshot() },
		Applier:   &rebalancerApplier{srv: s},
		Publish:   s.publishRebalanceEvent,
		WriteHold: rebalancerWriteHold,
	})
	if err != nil {
		return err
	}
	s.rebalancer = r
	return nil
}

// setRebalancerSecret sets the secret of the rebalancer's system identity.
// It is only valid on the current leader.
func (s *Server) setRebalancerSecret(secret string) {
	s.rebalancerSecretLock.Lock()
	defer s.rebalancerSecretLock.Unlock()
	s.rebalancerSecret = secret
}

// getRebalancerSecret returns the secret of the rebalancer's system
// identity, "" when this server is not the leader.
func (s *Server) getRebalancerSecret() string {
	s.rebalancerSecretLock.Lock()
	defer s.rebalancerSecretLock.Unlock()
	return s.rebalancerSecret
}

// isRebalancerSecret reports whether secretID is the secret of the
// rebalancer's system identity.
func (s *Server) isRebalancerSecret(secretID string) bool {
	secret := s.getRebalancerSecret()
	return secret != "" && constantTimeEqual(secretID, secret)
}

// isRebalancerRequest reports whether a request was sent by the rebalancer:
// it carries the secret of its system identity, which only this leader
// knows. The check does not depend on ACLs being enabled, so the drains of
// the rebalancer carry its accessor in every cluster.
func (s *Server) isRebalancerRequest(args interface{ GetAuthToken() string }) bool {
	return s.isRebalancerSecret(args.GetAuthToken())
}

// rebalanceRequester returns who asked for a manual move, for the meta
// norca.rebalance.requested_by and the events of the move: the accessor ID
// of the ACL token, the identity of a client node or a workload, or "" for
// the anonymous token or no identity (ACLs off), which Move records as
// "anonymous".
func rebalanceRequester(identity *structs.AuthenticatedIdentity) string {
	return drainIdentity(identity)
}

// rebalancerApplier writes the decisions of the rebalancer through the node
// endpoints, as internal calls with the rebalancer's system identity. This
// keeps the ACL check, the audit record, the node events and the
// evaluations of the endpoints unchanged.
//
// It writes on the leader only: a server that is not the leader, or no
// longer is, returns "not the leader" instead of forwarding the write to a
// new leader, which does not know the secret of this one (with ACLs off the
// write would become an anonymous drain that the rebalancer never
// supervises or restores). The window between the check and the write
// remains: a server deposed in it forwards the write to the new leader,
// which does not know this secret. With ACLs on the new leader refuses the
// write; with ACLs off it applies it as an anonymous write, a known limit:
// a drain so started is not the rebalancer's, and no rebalancer supervises
// or restores it. (Only a server that does not know yet that it was deposed
// keeps the write and fails it at the Raft apply.)
type rebalancerApplier struct{ srv *Server }

var _ rebalancer.Applier = (*rebalancerApplier)(nil)

// StartDrain starts a drain of the node with the meta, never forced and
// leaving the system jobs.
//
// Node.UpdateDrain applies a start of the rebalancer only to an eligible,
// unprotected node that is not draining, and a cancel only to a node that
// still drains under the rebalancer's drain, at its snapshot and again at
// the Raft apply. A node that started draining, became ineligible or was
// protected, or a drain that completed or was taken over since the pass
// read the node gives structs.ErrRebalanceDrainChanged, and nothing is
// written.
func (a *rebalancerApplier) StartDrain(nodeID string, meta map[string]string) error {
	args := &structs.NodeUpdateDrainRequest{
		NodeID: nodeID,
		DrainStrategy: &structs.DrainStrategy{
			DrainSpec: structs.DrainSpec{Deadline: 0, IgnoreSystemJobs: true},
		},
		Meta: meta,
	}
	return a.write("Node.UpdateDrain", args, &args.WriteRequest, &structs.NodeDrainUpdateResponse{})
}

// CancelDrain cancels the drain of the node, makes it eligible and replaces
// the meta of the drain with meta.
func (a *rebalancerApplier) CancelDrain(nodeID string, meta map[string]string) error {
	args := &structs.NodeUpdateDrainRequest{
		NodeID:        nodeID,
		DrainStrategy: nil,
		MarkEligible:  true,
		Meta:          meta,
	}
	return a.write("Node.UpdateDrain", args, &args.WriteRequest, &structs.NodeDrainUpdateResponse{})
}

// MarkEligible makes the node eligible after its completed rebalance drain.
// Node.UpdateEligibility marks the request as a restore by the secret and
// applies it only while structs.Node.CheckRebalanceRestore allows it, at
// its snapshot and again at the Raft apply; else it gives
// structs.ErrRebalanceDrainChanged, and nothing is written.
func (a *rebalancerApplier) MarkEligible(nodeID string) error {
	args := &structs.NodeUpdateEligibilityRequest{
		NodeID:      nodeID,
		Eligibility: structs.NodeSchedulingEligible,
	}
	return a.write("Node.UpdateEligibility", args, &args.WriteRequest, &structs.NodeEligibilityUpdateResponse{})
}

// leaderSecret returns the secret of the rebalancer's identity, or
// errRebalancerNotLeader when this server has none or is not the leader.
func (a *rebalancerApplier) leaderSecret() (string, error) {
	secret := a.srv.getRebalancerSecret()
	if secret == "" || !a.srv.IsLeader() {
		return "", errRebalancerNotLeader
	}
	return secret, nil
}

// write sends a write of the rebalancer to an endpoint of this server, with
// the secret of its identity and the region of the server, when this
// server is the leader; it checks that immediately before the call. wr is
// the WriteRequest of args.
func (a *rebalancerApplier) write(method string, args any, wr *structs.WriteRequest, reply any) error {
	secret, err := a.leaderSecret()
	if err != nil {
		return err
	}
	wr.Region = a.srv.Region()
	wr.AuthToken = secret

	err = callWithTimeout(rebalancerWriteTimeout, method, func() error {
		return a.srv.RPC(method, args, reply)
	})
	// The error of an RPC keeps only its text.
	if structs.IsErrRebalanceDrainChanged(err) {
		return structs.ErrRebalanceDrainChanged
	}
	return err
}

// callWithTimeout runs call and returns its error, or an error once timeout
// passed. A call that times out goes on in the background and may still
// apply; its result is dropped.
func callWithTimeout(timeout time.Duration, method string, call func() error) error {
	done := make(chan error, 1)
	go func() { done <- call() }()

	timer := time.NewTimer(timeout)
	defer timer.Stop()
	select {
	case err := <-done:
		return err
	case <-timer.C:
		return fmt.Errorf("%s: no answer within %s, the outcome of the write is unknown", method, timeout)
	}
}

// publishRebalanceEvent publishes an event of the Rebalance topic. The event
// is not written to Raft, so it is only published on the leader that runs
// the rebalancer.
func (s *Server) publishRebalanceEvent(eventType string, ev *structs.RebalanceEvent) {
	store := s.State()
	if store == nil {
		return
	}
	broker, err := store.EventBroker()
	if err != nil {
		return
	}
	index, _ := store.LatestIndex()
	broker.Publish(&structs.Events{
		Index: index,
		Events: []structs.Event{{
			Topic:      structs.TopicRebalance,
			Type:       eventType,
			Key:        ev.EventKey(),
			FilterKeys: ev.EventFilterKeys(),
			Index:      index,
			Payload:    ev,
		}},
	})
}
