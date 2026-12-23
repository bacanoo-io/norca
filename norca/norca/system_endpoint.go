// Copyright (c) HashiCorp, Inc.
// Modifications Copyright (c) 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package norca

import (
	"fmt"

	"github.com/hashicorp/go-hclog"
	"github.com/hashicorp/go-version"

	"github.com/bacanoo-io/norca/norca/norca/structs"
)

// System endpoint is used to call invoke system tasks.
type System struct {
	srv    *Server
	ctx    *RPCContext
	logger hclog.Logger
}

func NewSystemEndpoint(srv *Server, ctx *RPCContext) *System {
	return &System{srv: srv, ctx: ctx, logger: srv.logger.Named("system")}
}

// GarbageCollect is used to trigger the system to immediately garbage collect nodes, evals
// and jobs.
func (s *System) GarbageCollect(args *structs.GenericRequest, reply *structs.GenericResponse) (retErr error) {

	authErr := s.srv.Authenticate(s.ctx, args)
	if done, err := s.srv.forward("System.GarbageCollect", args, args, reply); done {
		return err
	}
	defer s.srv.auditCall("System.GarbageCollect", args).done(&retErr)
	s.srv.MeasureRPCRate("system", structs.RateMetricWrite, args)
	if authErr != nil {
		return structs.ErrPermissionDenied
	}

	// Check management level permissions
	if acl, err := s.srv.ResolveACL(args); err != nil {
		return err
	} else if acl != nil && !acl.IsManagement() {
		return structs.ErrPermissionDenied
	}

	// Get the states current index
	snapshotIndex, err := s.srv.fsm.State().LatestIndex()
	if err != nil {
		return fmt.Errorf("failed to determine state store's index: %v", err)
	}

	s.srv.evalBroker.Enqueue(s.srv.coreJobEval(structs.CoreJobForceGC, snapshotIndex))
	return nil
}

// ReconcileJobSummaries reconciles the summaries of all the jobs in the state
// store
func (s *System) ReconcileJobSummaries(args *structs.GenericRequest, reply *structs.GenericResponse) (retErr error) {

	authErr := s.srv.Authenticate(s.ctx, args)
	if done, err := s.srv.forward("System.ReconcileJobSummaries", args, args, reply); done {
		return err
	}
	defer s.srv.auditCall("System.ReconcileJobSummaries", args).done(&retErr)
	s.srv.MeasureRPCRate("system", structs.RateMetricWrite, args)
	if authErr != nil {
		return structs.ErrPermissionDenied
	}

	// Check management level permissions
	if acl, err := s.srv.ResolveACL(args); err != nil {
		return err
	} else if acl != nil && !acl.IsManagement() {
		return structs.ErrPermissionDenied
	}

	// (Norca) The numbers of the queued allocations come from the scheduler. It reads the
	// clock, and takes ports, IDs and victims at random, so the leader runs it, and all
	// servers store what it found.
	queued, err := queuedForSummaries(s.srv.shutdownCtx, s.logger, s.srv.fsm.State(), func(min *version.Version, checkFailed bool) bool {
		return ServersMeetMinimumVersion(s.srv.Members(), s.srv.Region(), min, checkFailed)
	})
	if err != nil {
		return fmt.Errorf("reconciliation of job summaries failed: %v", err)
	}
	_, index, err := s.srv.raftApply(structs.ReconcileJobSummariesRequestType,
		&structs.JobSummariesReconcileRequest{Queued: queued})
	if err != nil {
		return fmt.Errorf("reconciliation of job summaries failed: %v", err)
	}
	reply.Index = index
	return nil
}
