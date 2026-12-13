// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package norca

import (
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/hashicorp/go-hclog"
	"github.com/hashicorp/go-memdb"
	"github.com/hashicorp/hcl/v2"

	"github.com/bacanoo-io/norca/norca/acl"
	"github.com/bacanoo-io/norca/norca/helper/uuid"
	"github.com/bacanoo-io/norca/norca/norca/state"
	"github.com/bacanoo-io/norca/norca/norca/structs"
	rigger "github.com/bacanoo-io/norca/rigger"
	"github.com/bacanoo-io/norca/rigger/host"
)

// Stacks on the server (design/rig-integration.md 4.6b). A plan and the
// status of a stack answer at once; an apply and a destroy are operations
// (rigger.norca.io/Operation) that the leader runs with the token of the
// caller. The token lives only in the memory of the leader, so a running
// operation can't go on after a change of leader: the new leader marks it
// Interrupted, and an apply of the stack again finds the releases already
// done unchanged. A cancel stops an operation between two releases. One
// operation of a stack runs at a time.

const (
	// riggerLeaderCheck is how often a running operation checks that this
	// server is still the leader.
	riggerLeaderCheck = time.Second

	// riggerLogDefaultLimit and riggerLogMaxLimit bound the records of one
	// read of a log; riggerLogMaxWait the wait for the first one.
	riggerLogDefaultLimit = 500
	riggerLogMaxLimit     = 1000
	riggerLogMaxWait      = 30 * time.Second

	// riggerLogWaitSlice is how long a wait for records goes before it
	// reads the phase of the operation again.
	riggerLogWaitSlice = time.Second

	// riggerLogPurgeTimeout bounds the purge of the logs in one pass.
	riggerLogPurgeTimeout = 10 * time.Second

	// riggerEndRetry is the first wait before the end of an operation is
	// written again, riggerEndTimeout how long that is tried.
	riggerEndRetry   = time.Second
	riggerEndTimeout = time.Minute
)

// RiggerStackRequest names a stack and what to do with it: a published
// stack (Source: <namespace>/<name> of the global registry, or a git
// address; Version: a constraint), or a local stack sent as files (Files:
// the archive of rigger Stack.Archive). The namespace of the request is the
// namespace of the stack.
type RiggerStackRequest struct {
	Source, Version string
	Files           []byte
	// Values are the values of the variables, as a values file (HCL);
	// ValuesJSON the same as one JSON object, as a form sends them. One of
	// them at most.
	Values     string
	ValuesJSON json.RawMessage `json:",omitempty"`
	// Prune uninstalls the releases the stack no longer has (an apply).
	Prune bool
	// Adopt takes over releases another manager applied (an apply).
	Adopt bool
	// Origin is where the files of the stack came from; only with Files.
	Origin *RiggerStackOrigin
	// Federation runs the configuration package of the federation in the
	// region of these servers: the stack federation of the namespace
	// norca-system, which names no region and is of the region of the
	// servers that run it; its plan and its apply render a configuration
	// package (checkFederationRequest, checkFederationRun,
	// checkFederationPlan).
	Federation bool
	// PruneGuarded lets a federation run with Prune remove the resources an
	// apply holds back because removing them stops work.
	PruneGuarded bool
	// FederationObject names the package object a federation run applies,
	// <epoch>.<version>-<digest> (structs.FederationObjectName); only with
	// Federation, and only the object of the stack sent: its digest is that
	// of the stack (checkFederationRun). The operation records it
	// (RiggerOperationSpec).
	FederationObject string
	structs.WriteRequest
}

// The stack of a federation run and its namespace.
const (
	federationStackName      = "federation"
	federationStackNamespace = "norca-system"
)

// RiggerStackPlanResponse is the plan of a stack.
type RiggerStackPlanResponse struct {
	Plan     *rigger.StackPlan
	Warnings []string
	structs.WriteMeta
}

// RiggerStackStatusResponse is the status of a stack: the releases it owns,
// their revision and drift.
type RiggerStackStatusResponse struct {
	Stack    string
	Releases []rigger.ReleaseStatus
	structs.WriteMeta
}

// RiggerOperationNameRequest names an operation in the namespace of the
// request.
type RiggerOperationNameRequest struct {
	Name string
	structs.WriteRequest
}

// RiggerOperationResponse is an operation.
type RiggerOperationResponse struct {
	Operation *RiggerOperation
	structs.WriteMeta
}

// RiggerOperationLogRequest reads the log of an operation: the records after
// the sequence After, at most Limit, waiting up to Wait for the first one.
type RiggerOperationLogRequest struct {
	Name  string
	After uint64
	Limit int
	Wait  time.Duration
	structs.QueryOptions
}

// RiggerOperationLogResponse is a page of the log of an operation; Phase is
// the phase of the operation, Finished whether it has ended (no records
// will follow).
type RiggerOperationLogResponse struct {
	Lines    []RiggerLogLine
	Phase    string
	Finished bool
	// LogUnavailable says why this page has no records: the log could not
	// be read (a server without a bus), and Finished is of the phase alone.
	LogUnavailable string `json:",omitempty"`
	structs.QueryMeta
}

// riggerOperations are the operations this server runs as the leader.
type riggerOperations struct {
	mu      sync.Mutex
	running map[string]*riggerRunning // by <namespace>/<stack>
	logs    map[string]struct{}       // the subjects of the logs being written
}

// riggerRunning is a running operation.
type riggerRunning struct {
	name      string
	cancel    context.CancelFunc
	cancelled bool
}

func riggerStackKey(namespace, stack string) string { return namespace + "/" + stack }

// reserve takes the place of the one running operation of a stack, or
// refuses it (409) while another runs.
func (o *riggerOperations) reserve(key, stack string) (*riggerRunning, error) {
	o.mu.Lock()
	defer o.mu.Unlock()

	if o.running == nil {
		o.running = map[string]*riggerRunning{}
	}

	if running := o.running[key]; running != nil {
		return nil, structs.NewErrRPCCodedf(http.StatusConflict,
			"the stack %s has a running operation, %s: cancel it or wait for its end", stack, running.name)
	}

	run := &riggerRunning{name: "pending"}
	o.running[key] = run

	return run, nil
}

// release frees the place of the running operation of a stack.
func (o *riggerOperations) release(key string) {
	o.mu.Lock()
	defer o.mu.Unlock()

	delete(o.running, key)
}

// isRunning reports whether this server runs the operation.
func (o *riggerOperations) isRunning(namespace, stack, name string) bool {
	o.mu.Lock()
	defer o.mu.Unlock()

	r := o.running[riggerStackKey(namespace, stack)]

	return r != nil && r.name == name
}

// StackPlan plans a stack: what an apply would do to each release. It runs
// on the leader with the caller's token.
func (r *Rigger) StackPlan(args *RiggerStackRequest, reply *RiggerStackPlanResponse) (retErr error) {
	defer r.srv.recoverRigger("Rigger.StackPlan", &retErr)

	authErr := r.srv.Authenticate(r.ctx, args)
	if done, err := r.srv.forward("Rigger.StackPlan", args, args, reply); done {
		return err
	}

	if authErr != nil {
		return structs.ErrPermissionDenied
	}

	ctx, cancel := context.WithTimeout(context.Background(), riggerInstallTimeout)
	defer cancel()

	eng, s, values, err := r.srv.riggerStack(ctx, args, acl.ObjectCapabilityRead, r.ctx)
	if err != nil {
		return err
	}

	defer closeRiggerEngine(eng)

	plan, diags := eng.PlanStack(ctx, s, values)
	if diags.HasErrors() {
		return riggerDiagsError(diags)
	}

	warnings := diagWarnings(diags)

	if args.Federation {
		more, err := r.srv.checkFederationPlan(plan)
		if err != nil {
			return err
		}

		warnings = append(warnings, more...)

		if err := planHeldRemovals(ctx, eng, plan, args); err != nil {
			return err
		}
	}

	reply.Plan, reply.Warnings = plan, warnings
	reply.Index = max(1, r.srv.raft.AppliedIndex())

	return nil
}

// StackStatus answers with the releases a stack owns, their revision and
// their drift.
func (r *Rigger) StackStatus(args *RiggerStackRequest, reply *RiggerStackStatusResponse) (retErr error) {
	defer r.srv.recoverRigger("Rigger.StackStatus", &retErr)

	authErr := r.srv.Authenticate(r.ctx, args)
	if done, err := r.srv.forward("Rigger.StackStatus", args, args, reply); done {
		return err
	}

	if authErr != nil {
		return structs.ErrPermissionDenied
	}

	ctx, cancel := context.WithTimeout(context.Background(), riggerInstallTimeout)
	defer cancel()

	eng, s, _, err := r.srv.riggerStack(ctx, args, acl.ObjectCapabilityRead, r.ctx)
	if err != nil {
		return err
	}

	defer closeRiggerEngine(eng)

	releases, err := eng.StackStatus(ctx, s)
	if err != nil {
		return err
	}

	reply.Stack, reply.Releases = s.Name(), releases
	reply.Index = max(1, r.srv.raft.AppliedIndex())

	return nil
}

// StackApply plans a stack and runs its apply as an operation on the
// leader; it answers with the operation at once.
func (r *Rigger) StackApply(args *RiggerStackRequest, reply *RiggerOperationResponse) (retErr error) {
	defer r.srv.recoverRigger("Rigger.StackApply", &retErr)

	return r.stackOperation(args, reply, riggerOperationApply, "Rigger.StackApply")
}

// StackDestroy runs the uninstall of the releases of a stack as an
// operation on the leader; it answers with the operation at once.
func (r *Rigger) StackDestroy(args *RiggerStackRequest, reply *RiggerOperationResponse) (retErr error) {
	defer r.srv.recoverRigger("Rigger.StackDestroy", &retErr)

	return r.stackOperation(args, reply, riggerOperationDestroy, "Rigger.StackDestroy")
}

func (r *Rigger) stackOperation(args *RiggerStackRequest, reply *RiggerOperationResponse, action, method string) error {
	authErr := r.srv.Authenticate(r.ctx, args)
	if done, err := r.srv.forward(method, args, args, reply); done {
		return err
	}

	if authErr != nil {
		return structs.ErrPermissionDenied
	}

	op, err := r.srv.startRiggerOperation(args, action, r.ctx)
	if err != nil {
		return err
	}

	reply.Operation = op
	reply.Index = max(1, r.srv.raft.AppliedIndex())

	return nil
}

// CancelOperation asks a running operation to stop before its next
// release. It needs the right to write releases in the namespace.
func (r *Rigger) CancelOperation(args *RiggerOperationNameRequest, reply *RiggerOperationResponse) (retErr error) {
	defer r.srv.recoverRigger("Rigger.CancelOperation", &retErr)

	authErr := r.srv.Authenticate(r.ctx, args)
	if done, err := r.srv.forward("Rigger.CancelOperation", args, args, reply); done {
		return err
	}

	if authErr != nil {
		return structs.ErrPermissionDenied
	}

	namespace := args.RequestNamespace()
	if err := r.srv.authorizeNamespaceObject(args, namespace, structs.ReleaseKindRef, acl.ObjectCapabilityWrite); err != nil {
		return err
	}

	op, err := r.srv.cancelRiggerOperation(namespace, args.Name)
	if err != nil {
		return err
	}

	reply.Operation = op
	reply.Index = max(1, r.srv.raft.AppliedIndex())

	return nil
}

// OperationLog reads a page of the log of an operation from the bus. It
// needs read on operations in the namespace. The log is beside the
// operation: without it a reader still follows the phase.
func (r *Rigger) OperationLog(args *RiggerOperationLogRequest, reply *RiggerOperationLogResponse) (retErr error) {
	defer r.srv.recoverRigger("Rigger.OperationLog", &retErr)

	authErr := r.srv.Authenticate(r.ctx, args)
	if done, err := r.srv.forward("Rigger.OperationLog", args, args, reply); done {
		return err
	}

	if authErr != nil {
		return structs.ErrPermissionDenied
	}

	namespace := args.RequestNamespace()
	if err := r.srv.authorizeNamespaceObject(args, namespace, structs.RiggerOperationKindRef, acl.ObjectCapabilityRead); err != nil {
		return err
	}

	op, _, err := r.srv.riggerOperation(namespace, args.Name)
	if err != nil {
		return err
	}

	limit := cmp.Or(args.Limit, riggerLogDefaultLimit)
	limit = min(max(limit, 1), riggerLogMaxLimit)
	wait := min(max(args.Wait, 0), riggerLogMaxWait)

	ctx, cancel := context.WithTimeout(context.Background(), wait+10*time.Second)
	defer cancel()

	page := riggerLogPage{
		after: args.After, limit: limit,
		phase: func() string {
			if now, _, err := r.srv.riggerOperation(namespace, args.Name); err == nil {
				op = now
			}

			return op.Status.Phase
		},
		read: func(after uint64, limit int, wait time.Duration) ([]RiggerLogLine, error) {
			return r.srv.readRiggerLog(ctx, op.Status.LogSubject, after, limit, wait)
		},
	}

	var unavailable error

	reply.Lines, reply.Phase, reply.Finished, unavailable = page.next(wait)
	if unavailable != nil {
		reply.LogUnavailable = operatorMessage(unavailable.Error())
	}

	reply.Index = max(1, r.srv.raft.AppliedIndex())

	return nil
}

// authorizeNamespaceObject checks an object capability on a kind in a
// namespace.
func (s *Server) authorizeNamespaceObject(args structs.RequestWithIdentity, namespace, kindRef, capability string) error {
	aclObj, err := s.ResolveACL(args)
	if err != nil {
		return err
	}

	if aclObj != nil && !aclObj.AllowObjectOperation(namespace, kindRef, capability) {
		return structs.ErrPermissionDenied
	}

	return nil
}

// authorizeRiggerStack checks what a stack request needs before the
// servers do anything for it: its form, the capability on releases in its
// namespace (read for a plan or a status, which write nothing; write for an
// apply or a destroy), and read on the kind of registries for a published
// stack.
func (s *Server) authorizeRiggerStack(args *RiggerStackRequest, capability string) error {
	local := len(args.Files) > 0
	if local == (args.Source != "") {
		return structs.NewErrRPCCodedf(http.StatusBadRequest, "a stack is either published (a source) or sent as files")
	}

	if err := s.authorizeNamespaceObject(args, args.RequestNamespace(), structs.ReleaseKindRef, capability); err != nil {
		return err
	}

	if local {
		return nil
	}

	return s.authorizeNamespaceObject(args, acl.ObjectClusterNamespace, structs.RiggerRegistryKindRef, acl.ObjectCapabilityRead)
}

// riggerStack checks the rights of a stack request (capability on releases,
// see authorizeRiggerStack) and loads the stack and its values with an
// engine of the caller's token: a published stack from its source, a local
// one from its files, both with the sources a server fetches from
// (rigger_sources.go). The stack is in the namespace of the request.
func (s *Server) riggerStack(ctx context.Context, args *RiggerStackRequest, capability string, rpcCtx *RPCContext,
	opts ...rigger.Option) (*rigger.Engine, *rigger.Stack, rigger.Values, error) {

	if err := s.authorizeRiggerStack(args, capability); err != nil {
		return nil, nil, nil, err
	}

	if err := s.checkFederationRequest(args); err != nil {
		return nil, nil, nil, err
	}

	namespace := args.RequestNamespace()
	local := len(args.Files) > 0

	src, err := s.newRiggerSources(args)
	if err != nil {
		return nil, nil, nil, err
	}

	if args.Federation {
		// A federation stack names no region: it is of the region of these
		// servers (checkFederationRun).
		opts = append(slices.Clip(opts), rigger.WithRegion(s.Region()))
	}

	// The dry runs of a federation run show the resources it would take
	// over from no release (riggerHosts.federation), and with PruneGuarded
	// make what such a run holds otherwise (riggerHosts.pruneGuarded).
	h := &riggerHosts{
		srv: s, token: args.AuthToken, namespace: namespace, federation: args.Federation, pruneGuarded: args.PruneGuarded,
	}

	eng, err := s.riggerServerEngine(h, !local, rpcCtx, src, opts...)
	if err != nil {
		return nil, nil, nil, err
	}

	var (
		st    *rigger.Stack
		diags hcl.Diagnostics
	)

	origin, err := args.Origin.checked(local)
	if err != nil {
		return nil, nil, nil, err
	}

	if local {
		st, diags = eng.LoadStackFiles(ctx, args.Files)
		if st != nil && origin != nil {
			// The releases of the stack's own modules record the commit.
			st.SetCommit(origin.Commit)
		}
	} else {
		st, diags = eng.FetchStack(ctx, args.Source, args.Version)
	}

	if diags.HasErrors() {
		if err := src.refusal(); err != nil {
			return nil, nil, nil, err
		}

		return nil, nil, nil, riggerDiagsError(diags)
	}

	if st.Namespace() != namespace {
		return nil, nil, nil, structs.NewErrRPCCodedf(http.StatusBadRequest,
			"the stack %s is of the namespace %q: send the request in that namespace", st.Name(), st.Namespace())
	}

	if args.Federation {
		if err := checkFederationRun(st, args.FederationObject); err != nil {
			return nil, nil, nil, err
		}
	} else if region := s.Region(); st.Region() != region {
		// A stack without a region is of global, as the CLI sends it.
		return nil, nil, nil, structs.NewErrRPCCodedf(http.StatusBadRequest,
			"the stack %s is of the region %q, these servers of %q: send the request to that region", st.Name(), st.Region(), region)
	}

	var values rigger.Values
	if values, err = riggerValues(args.Values, args.ValuesJSON); err != nil {
		return nil, nil, nil, err
	}

	return eng, st, values, nil
}

// planHeldRemovals shows in the plan of a federation run with Prune and
// without PruneGuarded what its apply holds of the releases it removes
// (rigger.Engine.PlanHeldRemovals): such a release is kept with only what it
// holds, not uninstalled. Without Prune the removes are skipped.
func planHeldRemovals(ctx context.Context, eng *rigger.Engine, plan *rigger.StackPlan, args *RiggerStackRequest) error {
	if !args.Federation || !args.Prune || args.PruneGuarded {
		return nil
	}

	return eng.PlanHeldRemovals(ctx, plan)
}

// riggerStepHeld reports whether the apply of a run holds resources of a
// release of its plan: only a federation run without PruneGuarded holds,
// a remove only with Prune, and only what the servers' plan of the release
// holds (host.Change.Held): a resource the release takes back or that is
// gone is not held.
func riggerStepHeld(rp rigger.ReleasePlan, args *RiggerStackRequest) bool {
	if !args.Federation || args.PruneGuarded || rp.Action == rigger.ActionRemove && !args.Prune {
		return false
	}

	return slices.ContainsFunc(rp.Changes, func(c host.Change) bool { return c.Held })
}

// checkFederationRequest checks what a stack request says of a federation
// run before its stack is loaded or fetched. A package object is named only
// by a federation run (RiggerStackRequest.Federation), and is a name of one.
// A federation run needs servers of a federation and runs in the namespace
// norca-system: the namespace of the request is that of its stack. Its stack
// is sent as files, as a package holds it: a region fetches nothing when it
// applies a package, and a stack fetched from a source is no package.
func (s *Server) checkFederationRequest(args *RiggerStackRequest) error {
	if !args.Federation {
		if args.FederationObject != "" {
			return structs.NewErrRPCCodedf(http.StatusBadRequest,
				"a federation object %q goes only with a federation run", args.FederationObject)
		}
		if args.PruneGuarded {
			return structs.NewErrRPCCodedf(http.StatusBadRequest, "%s", pruneGuardedOnlyFederation)
		}

		return nil
	}

	if s.federationConfig() == nil {
		return structs.NewErrRPCCodedf(http.StatusBadRequest,
			"this region is in no federation: a federation run needs the federation block in the configuration of the servers")
	}

	if namespace := args.RequestNamespace(); namespace != federationStackNamespace {
		return structs.NewErrRPCCodedf(http.StatusBadRequest,
			"a federation run is in the namespace %q, not %q", federationStackNamespace, namespace)
	}

	if len(args.Files) == 0 {
		return structs.NewErrRPCCodedf(http.StatusBadRequest,
			"a federation run is of a stack sent as files, not of the published stack %q", args.Source)
	}

	if args.FederationObject != "" {
		if _, _, _, err := structs.ParseFederationObjectName(args.FederationObject); err != nil {
			return structs.NewErrRPCCodedf(http.StatusBadRequest, "%v", err)
		}
	}

	return nil
}

// checkFederationRun checks the stack of a federation run in place of its
// region, after checkFederationRequest: it is the stack federation, at the
// root of its files, as a publish requires it of a package (its digest then
// covers every file sent), and names no region, as it is of the region of
// the servers that run it. The package object the run names (object, may be
// empty) is the object of this stack: its name ends in the digest of the
// stack, so the object a successful apply pins (riggerFederationPins) is
// what was applied.
func checkFederationRun(st *rigger.Stack, object string) error {
	if st.Name() != federationStackName {
		return structs.NewErrRPCCodedf(http.StatusBadRequest,
			"a federation run is of the stack %q, not %q", federationStackName, st.Name())
	}

	if dir := st.Dir(); dir != "." {
		return structs.NewErrRPCCodedf(http.StatusBadRequest,
			"the stack %s is in the directory %s, not at the root of its files, as the stack of a package is", st.Name(), dir)
	}

	if region := st.NamedRegion(); region != "" {
		return structs.NewErrRPCCodedf(http.StatusBadRequest,
			"the stack %s names the region %q: a federation stack names no region, as it is of the region of the servers that run it",
			st.Name(), region)
	}

	if object == "" {
		return nil
	}

	_, _, named, err := structs.ParseFederationObjectName(object)
	if err != nil {
		return structs.NewErrRPCCodedf(http.StatusBadRequest, "%v", err)
	}

	digest, err := st.Digest()
	if err != nil {
		return structs.NewErrRPCCodedf(http.StatusBadRequest, "the digest of the stack %s: %v", st.Name(), err)
	}

	if digest != named {
		return structs.NewErrRPCCodedf(http.StatusBadRequest,
			"the stack sent, of the digest %s, is not the stack of the federation object %q", digest, object)
	}

	return nil
}

// checkFederationPlan checks that the plan of a federation run renders a
// configuration package of the federation of these servers
// (federationCheck). A refusal is a 400 with the text of its diagnostics;
// the warnings of the check are returned.
func (s *Server) checkFederationPlan(plan *rigger.StackPlan) ([]string, error) {
	diags := plan.CheckFederation(federationCheck(s.federationConfig()))
	if diags.HasErrors() {
		return nil, riggerDiagsError(diags)
	}

	return diagWarnings(diags), nil
}

// noGlobalDir is an empty index: that of a global registry never synced.
func (r *riggerRegistries) noGlobalDir() (string, error) {
	if err := os.MkdirAll(r.noGlobal, 0o750); err != nil {
		return "", err
	}

	return filepath.Abs(r.noGlobal)
}

// startRiggerOperation plans an apply or a destroy of a stack, records it as
// an operation and runs it on this server, the leader.
func (s *Server) startRiggerOperation(args *RiggerStackRequest, action string, rpcCtx *RPCContext) (*RiggerOperation, error) {
	// Before the log: its writer connects to the bus and may wait for it
	// and make its stream.
	if err := s.authorizeRiggerStack(args, acl.ObjectCapabilityWrite); err != nil {
		return nil, err
	}

	opID := uuid.Generate()
	subject := s.riggerLogSubject(opID)
	w := s.newRiggerLogWriter(subject)

	// Until the goroutine of the operation takes them over, the log and the
	// place of the stack are let go on every way out, a panic too.
	started := false

	defer func() {
		if !started {
			w.close()
		}
	}()

	logger := slog.New(teeHandler{a: &hclogHandler{logger: s.logger.Named("rigger")}, b: &busLogHandler{w: w}})

	planCtx, cancelPlan := context.WithTimeout(context.Background(), riggerInstallTimeout)
	defer cancelPlan()

	eng, st, values, err := s.riggerStack(planCtx, args, acl.ObjectCapabilityWrite, rpcCtx, rigger.WithLogger(logger))
	if err != nil {
		return nil, err
	}

	// The engine and its process of the evaluations go to the goroutine of
	// the operation, which closes them at its end.
	defer func() {
		if !started {
			closeRiggerEngine(eng)
		}
	}()

	namespace := st.Namespace()
	key := riggerStackKey(namespace, st.Name())

	// Reserved before the plan, so that two calls do not both start.
	run, err := s.riggerOps.reserve(key, st.Name())
	if err != nil {
		return nil, err
	}

	release := func() { s.riggerOps.release(key) }

	defer func() {
		if !started {
			release()
		}
	}()

	var (
		plan  *rigger.StackPlan
		steps []RiggerOperationRelease
	)

	switch action {
	case riggerOperationApply:
		var diags hcl.Diagnostics

		if plan, diags = eng.PlanStack(planCtx, st, values); diags.HasErrors() {
			return nil, riggerDiagsError(diags)
		}

		// The render at the apply is checked again: the plan applied is
		// this one, not the one a caller saw before.
		if args.Federation {
			if _, err := s.checkFederationPlan(plan); err != nil {
				return nil, err
			}

			if err := planHeldRemovals(planCtx, eng, plan, args); err != nil {
				return nil, err
			}
		}

		// A plan the servers would refuse a change of is not started: its
		// apply would stop there after the releases before it (review of
		// fix/rigger-review-2026-12-01, item B4). Engine.ApplyStack refuses
		// it too.
		if err := plan.CheckRefused(); err != nil {
			return nil, structs.NewErrRPCCodedf(http.StatusConflict, "%v", err)
		}

		if err := plan.CheckAdopt(args.Adopt); err != nil {
			return nil, structs.NewErrRPCCodedf(http.StatusConflict, "%v", err)
		}

		for _, rp := range plan.Releases {
			steps = append(steps, RiggerOperationRelease{
				Namespace: rp.Release.Namespace, Release: rp.Release.Name, Action: string(rp.Action), Warnings: rp.Warnings,
				Held: riggerStepHeld(rp, args),
			})
		}
	default:
		owned, err := eng.StackStatus(planCtx, st)
		if err != nil {
			return nil, err
		}

		for _, rs := range owned {
			steps = append(steps, RiggerOperationRelease{Namespace: rs.Revision.Release.Namespace, Release: rs.Revision.Release.Name, Action: "remove"})
		}
	}

	op := &RiggerOperation{
		Namespace: namespace,
		Name:      riggerOperationName(st.Name()),
		Spec: RiggerOperationSpec{
			Stack: st.Name(), Action: action, Source: args.Source, Version: args.Version,
			Prune: args.Prune, Adopt: args.Adopt, Federation: args.Federation, PruneGuarded: args.PruneGuarded,
			FederationObject: args.FederationObject, RequestedBy: s.tokenAccessor(args),
		},
		Status: RiggerOperationStatus{
			Phase: riggerOpRunning, Plan: steps, LogSubject: subject,
			StartedAt: time.Now().UTC().Format(time.RFC3339),
		},
	}

	if len(args.Files) > 0 {
		sum := sha256.Sum256(args.Files)
		op.Spec.FilesDigest = "sha256:" + hex.EncodeToString(sum[:])

		// Checked when the stack was loaded (riggerStack).
		op.Spec.Origin, _ = args.Origin.checked(true)
	}

	ctx, cancel := context.WithCancel(context.Background())

	// Named before the operation is written: the operator of the leader
	// takes a Running operation it does not run as Interrupted.
	s.riggerOps.mu.Lock()
	run.name, run.cancel = op.Name, cancel
	s.riggerOps.mu.Unlock()

	obj, err := s.writeRiggerOperation(nil, op)
	if err != nil {
		cancel()

		return nil, err
	}

	started = true

	go s.runRiggerOperation(ctx, cancel, run, release, w, eng, st, plan, op, obj)

	return op, nil
}

// riggerOperationName is the name of a new operation of a stack: the stack,
// the time and a few random characters.
func riggerOperationName(stack string) string {
	name := fmt.Sprintf("%s-%s-%s", stack, time.Now().UTC().Format("20060102-150405"), uuid.Generate()[:4])

	return strings.ToLower(name)
}

// tokenAccessor is the accessor of the token of a request, for the record
// of who asked; empty without ACLs.
func (s *Server) tokenAccessor(args structs.RequestWithIdentity) string {
	if id := args.GetIdentity(); id != nil && id.ACLToken != nil {
		return id.ACLToken.AccessorID
	}

	return ""
}

// runRiggerOperation runs an operation until it ends, is cancelled, or this
// server is no longer the leader, and writes its end.
func (s *Server) runRiggerOperation(ctx context.Context, cancel context.CancelFunc, run *riggerRunning, release func(),
	w *riggerLogWriter, eng *rigger.Engine, st *rigger.Stack, plan *rigger.StackPlan, op *RiggerOperation, obj *structs.CustomObject) {
	// Last, its process of the evaluations ends: the place of the stack is
	// free once the end of the operation is written.
	defer closeRiggerEngine(eng)
	defer release()
	defer cancel()

	// Nobody waits for the error of this goroutine: after a panic it ends
	// the log and writes the end of the operation itself, before its place
	// is let go.
	var panicked error

	logClosed := false

	defer func() {
		if panicked == nil {
			return
		}

		if !logClosed {
			w.close()
		}

		s.endRiggerOperation(op.Namespace, op.Name, func(status *RiggerOperationStatus) {
			if status.Phase == riggerOpRunning {
				status.Phase = riggerOpFailed
				status.FinishedAt = time.Now().UTC().Format(time.RFC3339)
				status.Error = rigger.ErrInternal.Error()
			}
		})
	}()
	defer s.recoverRigger("operation "+op.Name, &panicked)

	var deposed sync.Once

	lost := make(chan struct{})

	go func() {
		t := time.NewTicker(riggerLeaderCheck)
		defer t.Stop()

		for {
			select {
			case <-ctx.Done():
				return
			case <-t.C:
				if !s.IsLeader() {
					deposed.Do(func() { close(lost) })
					cancel()

					return
				}
			}
		}
	}()

	var (
		outcomes []RiggerOperationRelease
		runErr   error
	)

	if op.Spec.Action == riggerOperationApply {
		out, diags := eng.ApplyStack(ctx, plan, rigger.ApplyOptions{
			Prune: op.Spec.Prune, Adopt: op.Spec.Adopt, Federation: op.Spec.Federation, PruneGuarded: op.Spec.PruneGuarded,
		})
		for _, o := range out {
			outcomes = append(outcomes, RiggerOperationRelease{
				Namespace: o.Release.Namespace, Release: o.Release.Name, Action: string(o.Action), Revision: o.Revision, Skipped: o.Skipped, Failed: o.Failed,
				Warnings: o.Warnings, Gate: o.Gate, Held: o.Held, Holds: o.Holds,
			})
		}

		if diags.HasErrors() {
			runErr = errors.New(diagsText(diags))
		}
	} else {
		// A federation destroy holds what a federation run holds of a
		// release it removes, unless PruneGuarded.
		out, err := eng.DestroyStackWith(ctx, st, rigger.DestroyOptions{Federation: op.Spec.Federation, PruneGuarded: op.Spec.PruneGuarded})
		for _, o := range out {
			outcomes = append(outcomes, RiggerOperationRelease{
				Namespace: o.Release.Namespace, Release: o.Release.Name, Action: string(o.Action), Revision: o.Revision,
				Warnings: o.Warnings, Held: o.Held, Holds: o.Holds,
			})
		}

		runErr = err
	}

	logClosed = true
	dropped := w.close()

	select {
	case <-lost:
		// The new leader marks the operation Interrupted.
		return
	default:
	}

	s.riggerOps.mu.Lock()
	cancelled := run.cancelled
	s.riggerOps.mu.Unlock()

	phase := riggerOpSucceeded

	switch {
	case runErr != nil && cancelled:
		phase = riggerOpCancelled
	case runErr != nil:
		phase = riggerOpFailed
	}

	s.endRiggerOperation(op.Namespace, op.Name, func(st *RiggerOperationStatus) {
		st.Phase, st.Outcomes = phase, outcomes
		st.FinishedAt = time.Now().UTC().Format(time.RFC3339)
		st.LogStored, st.LogDropped = w.stored.Load(), dropped

		if runErr != nil {
			st.Error = operatorMessage(runErr.Error())
		}
	})

	if o, err := s.State().CustomObjectByName(nil, obj.Group, obj.Kind, obj.Namespace, obj.Name); err == nil && o != nil {
		s.operatorEvent(o, eventTypeOf(phase), phase, fmt.Sprintf("%s of the stack %s: %s", op.Spec.Action, op.Spec.Stack, phase))
	}
}

func eventTypeOf(phase string) string {
	if phase == riggerOpSucceeded {
		return "Normal"
	}

	return "Warning"
}

// finishRiggerOperation changes the status of an operation as it is stored,
// with a check-and-set, trying again after a concurrent write (a cancel).
func (s *Server) finishRiggerOperation(namespace, name string, change func(*RiggerOperationStatus)) error {
	var err error

	for range 5 {
		var (
			op  *RiggerOperation
			obj *structs.CustomObject
		)

		if op, obj, err = s.riggerOperation(namespace, name); err != nil {
			break
		}

		change(&op.Status)

		if _, err = s.writeRiggerOperation(obj, op); err == nil {
			return nil
		}

		if code, _, ok := structs.CodeFromRPCCodedErr(err); (!ok || code != http.StatusConflict) && !strings.Contains(err.Error(), "modify index") {
			break
		}
	}

	s.logger.Named("rigger").Warn("the end of an operation could not be written", "operation", namespace+"/"+name, "error", err)

	return err
}

// endRiggerOperation writes the end of an operation this server ran, again
// until it is written: nobody else knows this end. It gives up when the
// operation is gone, with the leadership, and after riggerEndTimeout; then
// the operator marks the operation Interrupted. The stack keeps its place
// until it returns.
func (s *Server) endRiggerOperation(namespace, name string, change func(*RiggerOperationStatus)) {
	deadline := time.Now().Add(riggerEndTimeout)

	for wait := riggerEndRetry; ; wait = min(2*wait, operatorsRetry) {
		err := s.finishRiggerOperation(namespace, name, change)
		if err == nil || !s.IsLeader() || time.Now().After(deadline) {
			return
		}

		if code, _, ok := structs.CodeFromRPCCodedErr(err); ok && code == http.StatusNotFound {
			return
		}

		timer := time.NewTimer(wait)

		select {
		case <-s.shutdownCh:
			timer.Stop()

			return
		case <-timer.C:
		}
	}
}

// writeRiggerOperation writes an operation: a new one (stored nil) or a
// change of the stored one, with a check-and-set on its modify index.
func (s *Server) writeRiggerOperation(stored *structs.CustomObject, op *RiggerOperation) (*structs.CustomObject, error) {
	spec, err := objectMap(op.Spec)
	if err != nil {
		return nil, err
	}

	status, err := objectMap(op.Status)
	if err != nil {
		return nil, err
	}

	obj := &structs.CustomObject{
		Group: structs.RiggerObjectGroup, Kind: structs.RiggerOperationKind, Namespace: op.Namespace, Name: op.Name,
		ManagedBy: structs.OperatorsManagedBy,
	}
	if stored != nil {
		obj = stored.Copy()
	}

	obj.Spec, obj.Status = spec, status

	return s.writeOperatorObject(obj)
}

// riggerOperation reads an operation.
func (s *Server) riggerOperation(namespace, name string) (*RiggerOperation, *structs.CustomObject, error) {
	obj, err := s.State().CustomObjectByName(nil, structs.RiggerObjectGroup, structs.RiggerOperationKind, namespace, name)
	if err != nil {
		return nil, nil, err
	}

	if obj == nil {
		return nil, nil, structs.NewErrRPCCodedf(http.StatusNotFound, "%s %s/%s not found", structs.RiggerOperationKindRef, namespace, name)
	}

	op, err := riggerOperationFromObject(obj)

	return op, obj, err
}

// openLog and closeLog keep what openLogs returns: the subjects of the
// logs this server writes.
func (o *riggerOperations) openLog(subject string) {
	o.mu.Lock()
	defer o.mu.Unlock()

	if o.logs == nil {
		o.logs = map[string]struct{}{}
	}

	o.logs[subject] = struct{}{}
}

func (o *riggerOperations) closeLog(subject string) {
	o.mu.Lock()
	defer o.mu.Unlock()

	delete(o.logs, subject)
}

func (o *riggerOperations) openLogs() []string {
	o.mu.Lock()
	defer o.mu.Unlock()

	return slices.Collect(maps.Keys(o.logs))
}

// riggerLogPage reads a page of the log of an operation and says whether
// more may follow.
type riggerLogPage struct {
	after uint64
	limit int
	// phase is the phase of the operation now; read the records after a
	// sequence, waiting up to wait for the first.
	phase func() string
	read  func(after uint64, limit int, wait time.Duration) ([]RiggerLogLine, error)
}

// next returns the records, the phase, whether the log ends with them, and
// why there are none when the log can't be read: then it waits by the
// phase and ends with it, as nothing more can be read.
// The log ends with a page that is not full and was read after the phase
// was seen final: the last records are written before the end, so a read
// before it may miss them. The wait goes in slices, the phase read between
// them: the end of an operation writes no record, and a reader that has
// read its last one learns of the end within a slice, not after the whole
// wait.
func (p riggerLogPage) next(wait time.Duration) ([]RiggerLogLine, string, bool, error) {
	deadline := time.Now().Add(wait)
	phase := p.phase()

	for {
		ended := isFinishedRiggerOperation(phase)

		var slice time.Duration
		if !ended {
			slice = max(min(time.Until(deadline), riggerLogWaitSlice), 0)
		}

		lines, err := p.read(p.after, p.limit, slice)
		if len(lines) > 0 && err != nil {
			return lines, phase, false, nil // the rest is read again
		}

		if ended {
			return lines, phase, len(lines) < p.limit, err
		}

		if err != nil {
			time.Sleep(slice) // a read that fails doesn't wait
		}

		phase = p.phase()

		// With records the reader asks again; without, what came before
		// the end is read now.
		if len(lines) > 0 || (slice == 0 && !isFinishedRiggerOperation(phase)) {
			return lines, phase, false, err
		}
	}
}

// cancelRiggerOperation asks a running operation of this server to stop
// before its next release, and records the cancel.
func (s *Server) cancelRiggerOperation(namespace, name string) (*RiggerOperation, error) {
	op, _, err := s.riggerOperation(namespace, name)
	if err != nil {
		return nil, err
	}

	if op.Status.Phase != riggerOpRunning {
		return nil, structs.NewErrRPCCodedf(http.StatusConflict, "the operation %s has ended: %s", name, op.Status.Phase)
	}

	s.riggerOps.mu.Lock()
	run := s.riggerOps.running[riggerStackKey(namespace, op.Spec.Stack)]

	if run != nil && run.name == name && run.cancel != nil {
		run.cancelled = true
		run.cancel()
	}
	s.riggerOps.mu.Unlock()

	// The cancel itself is done; a failure to record it is logged.
	_ = s.finishRiggerOperation(namespace, name, func(st *RiggerOperationStatus) {
		if st.Phase == riggerOpRunning {
			st.CancelRequested = true
		}
	})

	op, _, err = s.riggerOperation(namespace, name)

	return op, err
}

// riggerOperationOperator marks the running operations the leader does not
// run as Interrupted (their leader changed), keeps the last
// riggerOperationsKept operations of each stack, and purges the logs no
// operation has.
type riggerOperationOperator struct {
	srv    *Server
	logger hclog.Logger
}

func newRiggerOperationOperator(srv *Server, logger hclog.Logger) *riggerOperationOperator {
	return &riggerOperationOperator{srv: srv, logger: logger.Named("rigger_operation")}
}

func (o *riggerOperationOperator) kinds() []*structs.ObjectKind { return builtinRiggerOperationKinds() }

func (o *riggerOperationOperator) reconcile(ws memdb.WatchSet) (time.Time, error) {
	iter, err := o.srv.State().CustomObjects(ws, structs.RiggerObjectGroup, structs.RiggerOperationKind, structs.AllNamespacesSentinel, state.SortDefault)
	if err != nil {
		return time.Time{}, err
	}

	byStack := map[string][]*structs.CustomObject{}

	// again is when an end that could not be written is tried again.
	var again time.Time

	for raw := iter.Next(); raw != nil; raw = iter.Next() {
		obj := raw.(*structs.CustomObject)

		op, err := riggerOperationFromObject(obj)
		if err != nil {
			continue
		}

		if op.Status.Phase == riggerOpRunning && !o.srv.riggerOps.isRunning(op.Namespace, op.Spec.Stack, op.Name) {
			err := o.srv.finishRiggerOperation(op.Namespace, op.Name, func(st *RiggerOperationStatus) {
				if st.Phase == riggerOpRunning {
					st.Phase = riggerOpInterrupted
					st.FinishedAt = time.Now().UTC().Format(time.RFC3339)
					st.Error = "the server that ran it is no longer the leader, or could not write its end: apply the stack again (the releases already done come back unchanged)"
				}
			})
			if err != nil {
				again = time.Now().Add(operatorsRetry)
			}

			continue
		}

		key := riggerStackKey(op.Namespace, op.Spec.Stack)
		byStack[key] = append(byStack[key], obj)
	}

	for _, objs := range byStack {
		o.keepLast(objs)
	}

	ctx, cancel := context.WithTimeout(context.Background(), riggerLogPurgeTimeout)
	defer cancel()

	// The bus may be away; the next pass, a minute later at most, goes on.
	if err := o.srv.purgeRiggerLogs(ctx); err != nil {
		o.logger.Debug("the logs of deleted operations could not be purged", "error", err)
	}

	return again, nil
}

// keepLast deletes the finished operations of a stack beyond the newest
// riggerOperationsKept; the pass that follows the delete purges their logs.
// The newest successful apply of the federation stack that names a package
// object is kept at any age: the pruning keeps that object
// (riggerFederationPins). An operation that does not decode is kept and
// logged.
func (o *riggerOperationOperator) keepLast(objs []*structs.CustomObject) {
	if len(objs) <= riggerOperationsKept {
		return
	}

	slices.SortFunc(objs, func(a, b *structs.CustomObject) int { return cmp.Compare(b.CreateIndex, a.CreateIndex) })

	pinKept := false

	for i, obj := range objs {
		op, err := riggerOperationFromObject(obj)
		if err != nil {
			o.logger.Debug("an operation that does not decode is kept", "operation", obj.Namespace+"/"+obj.Name, "error", err)

			continue
		}

		if !pinKept && isPinnedFederationApply(op) {
			pinKept = true

			continue
		}

		if i < riggerOperationsKept || !isFinishedRiggerOperation(op.Status.Phase) {
			continue
		}

		if _, err := o.srv.removeCustomObject(obj, ""); err != nil {
			o.logger.Debug("an old operation could not be deleted", "operation", obj.Namespace+"/"+obj.Name, "error", err)
		}
	}
}

// diagWarnings are the warnings of diagnostics.
func diagWarnings(diags hcl.Diagnostics) []string {
	var out []string

	for _, d := range diags {
		if d.Severity == hcl.DiagWarning {
			out = append(out, strings.TrimSpace(d.Summary+": "+d.Detail))
		}
	}

	return out
}
