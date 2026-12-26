// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package norca

import (
	"net/http"
	"time"

	metrics "github.com/hashicorp/go-metrics"

	"github.com/bacanoo-io/norca/norca/acl"
	"github.com/bacanoo-io/norca/norca/helper"
	"github.com/bacanoo-io/norca/norca/norca/drainplan"
	"github.com/bacanoo-io/norca/norca/norca/structs"
)

const (
	// maxDrainPlans is how many drain plans a server makes at a time. One uses a
	// core for as long as it takes.
	maxDrainPlans = 2

	// maxDrainPlansWaiting is how many requests wait for their turn at a server, and
	// defaultDrainPlanWait for how long: somebody who asks all the time would keep
	// the node scaling operator from an answer otherwise.
	maxDrainPlansWaiting = 8
	defaultDrainPlanWait = 5 * time.Second

	// defaultDrainPlanTime is after how long a drain plan ends with what it has.
	defaultDrainPlanTime = 10 * time.Second
)

// DrainPlan answers which allocations of a node would have no other place if it were
// drained, with the checks of the scheduler on one snapshot. It writes nothing and
// reserves nothing. A follower answers a stale request.
//
// It needs node:read. An allocation is named only to a caller with read-job in its
// namespace, as in Node.GetAllocs. The others are only counted: the reason of a refusal
// can tell the constraints of the job.
//
// The work on other nodes that go gets its places first, but is not named.
//
// A server makes a few plans at a time. A few more requests wait for their turn, up to
// 5 seconds, and the others are refused with 429. A plan ends after 10 seconds, and says
// how many allocations it did not look at. Those that only a node would take of which a new
// leader has not heard yet count as such too (Unheard): the node can be gone.
func (n *Node) DrainPlan(args *structs.NodeSpecificRequest, reply *structs.NodeDrainPlanResponse) error {
	authErr := n.srv.Authenticate(n.ctx, args)
	if done, err := n.srv.forward("Node.DrainPlan", args, args, reply); done {
		return err
	}
	n.srv.MeasureRPCRate("node", structs.RateMetricRead, args)
	if authErr != nil {
		return structs.ErrPermissionDenied
	}
	defer metrics.MeasureSince([]string{"server", "client", "drain_plan"}, time.Now())

	aclObj, err := n.srv.ResolveACL(args)
	if err != nil {
		return err
	}
	if aclObj != nil && !aclObj.AllowNodeRead() {
		return structs.ErrPermissionDenied
	}
	if args.NodeID == "" {
		return structs.NewErrRPCCoded(http.StatusBadRequest, "missing node ID")
	}

	if !n.srv.beginDrainPlan() {
		return structs.NewErrRPCCodedf(http.StatusTooManyRequests, "the server makes %d drain plans already, try again later", maxDrainPlans)
	}
	defer func() { <-n.srv.drainPlans }()

	snap, err := n.srv.State().Snapshot()
	if err != nil {
		return err
	}
	var node *structs.Node
	if helper.IsUUID(args.NodeID) {
		if node, err = snap.NodeByID(nil, args.NodeID); err != nil {
			return err
		}
	}
	if node == nil {
		return structs.NewErrRPCCoded(http.StatusNotFound, structs.NewErrUnknownNode(args.NodeID).Error())
	}

	planner := drainplan.New(n.logger, snap)
	allocs, err := planner.Allocs(node.ID)
	if err != nil {
		return err
	}
	limits := drainplan.Limits{Deadline: time.Now().Add(n.srv.drainPlanTime)}
	if n.srv.IsLeader() {
		limits.Unheard = n.srv.unheardNodes()
	}
	stuck, unchecked, err := planner.Check(node.ID, allocs, limits)
	if err != nil {
		return err
	}
	plan := &structs.NodeDrainPlan{NodeID: node.ID, Unchecked: unchecked}
	for _, s := range stuck {
		if s.Kind == drainplan.Unheard {
			plan.Unchecked++
			plan.Unheard++
			continue
		}
		if aclObj != nil && !aclObj.AllowNsOp(s.Alloc.Namespace, acl.NamespaceCapabilityReadJob) {
			if plan.Hidden == nil {
				plan.Hidden = map[string]int{}
			}
			plan.Hidden[s.Kind]++
			continue
		}
		plan.Unplaced = append(plan.Unplaced, &structs.NodeDrainPlanAlloc{
			ID: s.Alloc.ID, Name: s.Alloc.Name, Namespace: s.Alloc.Namespace, JobID: s.Alloc.JobID, TaskGroup: s.Alloc.TaskGroup,
			Kind: s.Kind, Reason: s.Reason, Nodes: s.Nodes,
		})
	}
	reply.Plan = plan
	if reply.Index, err = snap.LatestIndex(); err != nil {
		return err
	}
	n.srv.setQueryMeta(&reply.QueryMeta)
	return nil
}

// beginDrainPlan takes a place in drainPlans, and waits for it in the order of the
// requests.
func (s *Server) beginDrainPlan() bool {
	select {
	case s.drainPlans <- struct{}{}:
		return true
	default:
	}
	select {
	case s.drainPlansWaiting <- struct{}{}:
		defer func() { <-s.drainPlansWaiting }()
	default:
		return false
	}
	timer := time.NewTimer(s.drainPlanWait)
	defer timer.Stop()
	select {
	case s.drainPlans <- struct{}{}:
		return true
	case <-timer.C:
	case <-s.shutdownCh:
	}
	return false
}
