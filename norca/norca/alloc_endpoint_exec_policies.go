// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package norca

import (
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/hashicorp/go-metrics"

	"github.com/bacanoo-io/norca/norca/acl"
	"github.com/bacanoo-io/norca/norca/norca/state"
	"github.com/bacanoo-io/norca/norca/norca/structs"
)

// CheckExecBoundPolicies answers for a client whether the caller may exec
// into the allocation as far as the ACL policies bound to its job go
// (review finding JOG-14): nil when it may, a 403 error that names the
// policies the caller doesn't hold when it may not. The client calls it with
// the caller's token after its own alloc-exec and alloc-node-exec checks,
// before it starts the exec session (client.Allocations.execImpl); the caller
// needs alloc-exec in the allocation's namespace here too, so that only the
// one who could exec learns the names.
func (a *Alloc) CheckExecBoundPolicies(args *structs.AllocSpecificRequest, reply *structs.GenericResponse) error {
	return a.checkBoundPolicies("Alloc.CheckExecBoundPolicies", "check_exec_bound_policies",
		acl.NamespaceCapabilityAllocExec, a.srv.execBoundPoliciesDenied, args, reply)
}

// boundPoliciesDenied is the form of execBoundPoliciesDenied and
// consoleBoundPoliciesDenied.
type boundPoliciesDenied func(*state.StateSnapshot, *acl.ACL, *structs.AuthenticatedIdentity,
	*structs.Allocation) (denied, err error)

// checkBoundPolicies answers a client that asks with method if its caller,
// who needs the capability, may use what denied is for.
func (a *Alloc) checkBoundPolicies(method, metric, capability string, denied boundPoliciesDenied,
	args *structs.AllocSpecificRequest, reply *structs.GenericResponse) error {

	authErr := a.srv.Authenticate(a.ctx, args)
	if done, err := a.srv.forward(method, args, args, reply); done {
		return err
	}
	a.srv.MeasureRPCRate("alloc", structs.RateMetricRead, args)
	if authErr != nil {
		return structs.ErrPermissionDenied
	}
	defer metrics.MeasureSince([]string{"server", "alloc", metric}, time.Now())

	aclObj, err := a.srv.ResolveACL(args)
	if err != nil {
		return err
	}
	snap, err := a.srv.State().Snapshot()
	if err != nil {
		return err
	}
	alloc, err := getAlloc(snap, args.AllocID)
	if err != nil {
		return err
	}
	if aclObj != nil && !aclObj.AllowNsOp(alloc.Namespace, capability) {
		return structs.ErrPermissionDenied
	}
	refusal, err := denied(snap, aclObj, args.GetIdentity(), alloc)
	if err != nil {
		return err
	}
	if refusal != nil {
		return structs.NewErrRPCCoded(http.StatusForbidden, refusal.Error())
	}
	return nil
}

// execBoundPoliciesDenied applies the rule of checkJobBoundPolicies to an
// exec into the allocation: a command run in a task sees the task's
// environment and secrets directory, and so its workload identity token and
// the ACL policies bound to the job (resolvePoliciesForClaims). When ACL
// policies are bound to the allocation's job (its parent's for a child job),
// the identity must hold each of them, by name or through a role, or be a
// management token. denied is the "Permission denied" error that names the
// policies it doesn't hold, nil when it may exec; err is a failure to read
// the state. aclObj is nil when ACLs are disabled.
func (s *Server) execBoundPoliciesDenied(snap *state.StateSnapshot, aclObj *acl.ACL,
	identity *structs.AuthenticatedIdentity, alloc *structs.Allocation) (denied, err error) {

	return s.boundPoliciesDenied(snap, aclObj, identity, alloc, "a command run in it", "exec into it")
}

// boundPoliciesDenied is execBoundPoliciesDenied for any login at a task. The
// error says that user can use the policies, and that action needs a token
// that holds them.
func (s *Server) boundPoliciesDenied(snap *state.StateSnapshot, aclObj *acl.ACL,
	identity *structs.AuthenticatedIdentity, alloc *structs.Allocation, user, action string) (denied, err error) {

	if aclObj == nil || aclObj.IsManagement() {
		return nil, nil
	}
	if alloc.Job == nil {
		// resolvePoliciesForClaims fails the same way: without the job the
		// bound policies can't be known, so refuse.
		return nil, fmt.Errorf("allocation %q has no job to check its bound ACL policies", alloc.ID)
	}
	boundID, missing, err := s.boundPoliciesNotHeld(snap, aclObj, identity, alloc.Job)
	if err != nil || len(missing) == 0 {
		return nil, err
	}
	to := "its job " + strconv.Quote(boundID)
	if boundID != alloc.Job.ID {
		to = fmt.Sprintf("the parent job %q of its job %q", boundID, alloc.Job.ID)
	}
	return fmt.Errorf("%w: allocation %q runs with the ACL policies bound to %s, and %s can use them, so %s needs a token that holds them; the token doesn't hold %s",
		structs.ErrPermissionDenied, alloc.ID, to, user, action, strings.Join(missing, ", ")), nil
}
