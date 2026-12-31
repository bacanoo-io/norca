// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package norca

import (
	"io"
	"net/http"
	"time"

	"github.com/hashicorp/go-metrics"
	"github.com/hashicorp/go-msgpack/codec"

	"github.com/bacanoo-io/norca/norca/acl"
	cstructs "github.com/bacanoo-io/norca/norca/client/structs"
	"github.com/bacanoo-io/norca/norca/helper/pointer"
	"github.com/bacanoo-io/norca/norca/norca/state"
	"github.com/bacanoo-io/norca/norca/norca/structs"
)

// console connects a user with the console of a VM. The node checks the
// rights again: a user can also come to it without a server. It writes the
// audit records of a console too, but a user who is refused here never comes
// to it.
func (a *ClientAllocations) console(conn io.ReadWriteCloser) {
	defer conn.Close()
	defer metrics.MeasureSince([]string{"server", "alloc", "console"}, time.Now())

	var args cstructs.AllocConsoleRequest
	decoder := codec.NewDecoder(conn, structs.MsgpackHandle)
	encoder := codec.NewEncoder(conn, structs.MsgpackHandle)
	if err := decoder.Decode(&args); err != nil {
		handleStreamResultError(err, pointer.Of(int64(http.StatusInternalServerError)), encoder)
		return
	}

	if err := args.CheckLengths(); err != nil {
		handleStreamResultError(err, pointer.Of(int64(http.StatusBadRequest)), encoder)
		return
	}
	snap, alloc, code, err := a.allocOfStream(&args, args.AllocID)
	if err == nil {
		code, err = a.mayOpenConsole(snap, alloc, &args)
	}
	if err != nil {
		if structs.IsErrPermissionDenied(err) {
			a.auditConsoleDenied(&args, err)
		}
		handleStreamResultError(err, code, encoder)
		return
	}
	a.bridgeToNode(conn, encoder, snap, alloc.NodeID, "Allocations.Console", args)
}

func (a *ClientAllocations) mayOpenConsole(snap *state.StateSnapshot, alloc *structs.Allocation,
	args *cstructs.AllocConsoleRequest) (*int64, error) {

	aclObj, err := a.srv.ResolveACL(args)
	if err != nil {
		return nil, err
	}
	if aclObj != nil && !aclObj.AllowNsOp(alloc.Namespace, acl.NamespaceCapabilityVMConsole) {
		return nil, structs.ErrPermissionDenied
	}
	denied, err := a.srv.consoleBoundPoliciesDenied(snap, aclObj, args.GetIdentity(), alloc)
	if err != nil {
		return nil, err
	}
	if denied != nil {
		return pointer.Of(int64(http.StatusForbidden)), denied
	}
	return nil, nil
}

func (a *ClientAllocations) auditConsoleDenied(args *cstructs.AllocConsoleRequest, err error) {
	fields := []any{
		"audit", true,
		"operation", "Allocations.Console",
		"server", a.srv.config.NodeName,
		"region", a.srv.config.Region,
		"phase", "start",
		"console_alloc_id", args.AllocID,
		"console_task", args.Task,
		"take_over", args.TakeOver,
	}
	fields = append(fields, args.GetIdentity().AuditFields()...)
	a.srv.logger.Named("audit").Info("console of a VM", append(fields, "result", "denied", "error", err)...)
}

// CheckConsoleBoundPolicies is CheckExecBoundPolicies for the console of a VM:
// the caller needs the right for the console, not the one for exec.
func (a *Alloc) CheckConsoleBoundPolicies(args *structs.AllocSpecificRequest, reply *structs.GenericResponse) error {
	return a.checkBoundPolicies("Alloc.CheckConsoleBoundPolicies", "check_console_bound_policies",
		acl.NamespaceCapabilityVMConsole, a.srv.consoleBoundPoliciesDenied, args, reply)
}

// consoleBoundPoliciesDenied is execBoundPoliciesDenied for the console of a
// VM: who logs in there can come to the workload identity token of the task.
func (s *Server) consoleBoundPoliciesDenied(snap *state.StateSnapshot, aclObj *acl.ACL,
	identity *structs.AuthenticatedIdentity, alloc *structs.Allocation) (denied, err error) {

	return s.boundPoliciesDenied(snap, aclObj, identity, alloc, "a user at its console", "opening the console")
}
