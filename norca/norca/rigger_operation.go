// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package norca

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"net/http"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/hashicorp/go-hclog"
	"github.com/hashicorp/go-memdb"
	"github.com/hashicorp/hcl/v2"

	"github.com/bacanoo-io/norca/norca/acl"
	"github.com/bacanoo-io/norca/norca/api"
	"github.com/bacanoo-io/norca/norca/helper/uuid"
	"github.com/bacanoo-io/norca/norca/norca/state"
	"github.com/bacanoo-io/norca/norca/norca/structs"
	rigger "github.com/bacanoo-io/norca/rigger"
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
// address; Version: a constraint), or a stack sent as a package (Files: the
// archive of rigger Engine.Package, with every source it uses). The
// namespace of the request is the namespace of the stack.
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
	// PurgeSecrets deletes the secrets of the namespaces that the releases
	// delete with them (an apply and a destroy); the operation keeps it.
	PurgeSecrets bool
	// Origin is where the files of the stack came from; only with Files.
	Origin *RiggerStackOrigin
	structs.WriteRequest
}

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
	// term is the leadership term of the releases the operation started
	// in (releaseManager.leadershipTerm); nil when there was none.
	term context.Context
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

	eng, s, values, warnings, err := r.srv.riggerStack(ctx, args, acl.ObjectCapabilityRead, r.ctx)
	if err != nil {
		return err
	}

	defer closeRiggerEngine(eng)

	plan, diags := eng.PlanStack(ctx, s, values)
	if diags.HasErrors() {
		return riggerDiagsError(diags)
	}

	reply.Plan, reply.Warnings = plan, append(warnings, diagWarnings(diags)...)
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

	eng, s, _, _, err := r.srv.riggerStack(ctx, args, acl.ObjectCapabilityRead, r.ctx)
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
// engine of the caller's token: a published stack from its source, which
// the servers fetch and pack (rigger_sources.go), and one sent as a package
// from its files. Either way the package is loaded as one: every source it
// records is checked (rigger.Engine.LoadPackage), and the sources as
// checked go to the admission of the releases. The stack is in the
// namespace of the request and of the region of these servers: one that
// names no region is of it. warnings are what the servers tell of the
// sources of the stack.
func (s *Server) riggerStack(ctx context.Context, args *RiggerStackRequest, capability string, rpcCtx *RPCContext,
	opts ...rigger.Option) (*rigger.Engine, *rigger.Stack, rigger.Values, []string, error) {

	if err := s.authorizeRiggerStack(args, capability); err != nil {
		return nil, nil, nil, nil, err
	}

	namespace := args.RequestNamespace()
	local := len(args.Files) > 0

	src, err := s.newRiggerSources(args)
	if err != nil {
		return nil, nil, nil, nil, err
	}

	// A stack that names no region is of the region of these servers.
	h := &riggerHosts{srv: s, token: args.AuthToken, namespace: namespace}
	opts = append([]rigger.Option{rigger.WithRegion(s.Region())}, opts...)

	eng, err := s.riggerServerEngine(h, rpcCtx, src, opts...)
	if err != nil {
		return nil, nil, nil, nil, err
	}

	var (
		st    *rigger.Stack
		diags hcl.Diagnostics
	)

	origin, err := args.Origin.checked(local)
	if err != nil {
		return nil, nil, nil, nil, err
	}

	if local {
		st, diags = eng.LoadPackage(ctx, args.Files)
		if rigger.IsNotPackage(diags) {
			return nil, nil, nil, nil, structs.NewErrRPCCodedf(http.StatusBadRequest, "%s", errRiggerNotPackage)
		}

		if st != nil && origin != nil {
			// The releases of the stack's own modules record the commit.
			st.SetCommit(origin.Commit)
		}
	} else {
		st, diags = eng.FetchPackage(ctx, args.Source, args.Version)
	}

	if diags.HasErrors() {
		if err := src.refusal(); err != nil {
			return nil, nil, nil, nil, err
		}

		return nil, nil, nil, nil, riggerDiagsError(diags)
	}

	if st.Namespace() != namespace {
		return nil, nil, nil, nil, structs.NewErrRPCCodedf(http.StatusBadRequest,
			"the stack %s is of the namespace %q: send the request in that namespace", st.Name(), st.Namespace())
	}

	// A stack that names another region is refused before any plan, with
	// the error of every request for another region: every region is its
	// own cluster, and rigger.region would not be true here.
	if st.Region() != s.Region() {
		return nil, nil, nil, nil, structs.NewErrRegionNotServed(st.Region())
	}

	var values rigger.Values
	if values, err = riggerValues(args.Values, args.ValuesJSON); err != nil {
		return nil, nil, nil, nil, err
	}

	// Never nil: a stack the server rendered has its sources, its plain
	// files a local one (CheckedSources), so that a rule on release.sources
	// sees every file the servers did not take from a registry.
	h.sources = append([]rigger.CheckedSource{}, st.CheckedSources()...)

	return eng, st, values, src.sourceWarnings(), nil
}

// errRiggerNotPackage is the refusal of a stack sent as files that are not
// a package.
const errRiggerNotPackage = "the stack is not a package: send it with norca rigger"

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

	// What the record of the stack says of this apply should it succeed in
	// full. The servers' part is read before the stack is evaluated: a
	// setting changed meanwhile makes the record older than the evaluation,
	// and the stack is sent again, never the other way round.
	snap, err := s.State().Snapshot()
	if err != nil {
		return nil, err
	}

	evaluation, err := s.riggerEvaluationDigest(snap)
	if err != nil {
		return nil, err
	}

	applied := &structs.RiggerStackRecord{
		ValuesHash: api.RiggerValuesHash(args.Values, args.ValuesJSON), EvaluationDigest: evaluation,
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

	eng, st, values, warnings, err := s.riggerStack(planCtx, args, acl.ObjectCapabilityWrite, rpcCtx, rigger.WithLogger(logger))
	if err != nil {
		return nil, err
	}

	for _, w := range warnings {
		logger.Warn(w)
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

		applied.Secrets = riggerPlanSecrets(namespace, plan)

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

		if err := plan.CheckPurge(rigger.ApplyOptions{Prune: args.Prune, PurgeSecrets: args.PurgeSecrets}); err != nil {
			return nil, structs.NewErrRPCCodedf(http.StatusConflict, "%v", err)
		}

		for _, rp := range plan.Releases {
			steps = append(steps, RiggerOperationRelease{
				Namespace: rp.Release.Namespace, Release: rp.Release.Name, Action: string(rp.Action), Warnings: rp.Warnings,
			})
		}
	default:
		err := eng.CheckDestroy(planCtx, st, rigger.DestroyOptions{PurgeSecrets: args.PurgeSecrets})
		if errors.Is(err, rigger.ErrPurgeNeeded) {
			return nil, structs.NewErrRPCCodedf(http.StatusConflict, "%v", err)
		}

		if err != nil {
			return nil, err
		}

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
			Prune: args.Prune, Adopt: args.Adopt, PurgeSecrets: args.PurgeSecrets,
			RequestedBy: s.tokenAccessor(args), Sources: st.CheckedSources(),
		},
		Status: RiggerOperationStatus{
			Phase: riggerOpRunning, Plan: steps, LogSubject: subject,
			StartedAt: time.Now().UTC().Format(time.RFC3339),
		},
	}

	if len(args.Files) > 0 {
		op.Spec.FilesDigest = rigger.PackageDigest(args.Files)
		applied.PackageDigest = op.Spec.FilesDigest

		// Checked when the stack was loaded (riggerStack).
		op.Spec.Origin, _ = args.Origin.checked(true)
	}

	// The leadership term of the releases: none between the election and
	// the start of the term (establishLeadership), when a release write
	// would be refused all the same.
	term := s.releases.leadershipTerm()
	if term == nil {
		return nil, structs.NewErrRPCCodedf(http.StatusServiceUnavailable, "%s", releaseNotLeaderMessage)
	}

	ctx, cancel := context.WithCancel(context.Background())

	// Named before the operation is written: the operator of the leader
	// takes a Running operation it does not run as Interrupted.
	s.riggerOps.mu.Lock()
	run.name, run.cancel, run.term = op.Name, cancel, term
	s.riggerOps.mu.Unlock()

	// The record of the stack says from now on that its last apply did not
	// succeed in full (an apply), or is gone (a destroy).
	obj, err := s.writeRiggerOperationWith(nil, op, riggerRecordAtStart(op))
	if err != nil {
		cancel()

		return nil, err
	}

	started = true

	go s.runRiggerOperation(ctx, cancel, run, release, w, eng, st, plan, op, obj, applied)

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
// server is no longer the leader, and writes its end, with the record of
// its stack: applied (the digests of the apply) when it succeeded in full.
func (s *Server) runRiggerOperation(ctx context.Context, cancel context.CancelFunc, run *riggerRunning, release func(),
	w *riggerLogWriter, eng *rigger.Engine, st *rigger.Stack, plan *rigger.StackPlan, op *RiggerOperation, obj *structs.CustomObject,
	applied *structs.RiggerStackRecord) {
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
		}, riggerRecordNotApplied(op))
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
		// releaseStopped: a release write answered that a leader change
		// interrupted it.
		releaseStopped bool
	)

	if op.Spec.Action == riggerOperationApply {
		out, diags := eng.ApplyStack(ctx, plan, rigger.ApplyOptions{
			Prune: op.Spec.Prune, Adopt: op.Spec.Adopt, PurgeSecrets: op.Spec.PurgeSecrets,
		})
		releaseStopped = riggerDiagsInterrupted(diags)
		for _, o := range out {
			outcomes = append(outcomes, RiggerOperationRelease{
				Namespace: o.Release.Namespace, Release: o.Release.Name, Action: string(o.Action), Revision: o.Revision, Skipped: o.Skipped, Failed: o.Failed,
				Warnings: o.Warnings, Gate: o.Gate,
			})
		}

		if diags.HasErrors() {
			runErr = errors.New(diagsText(diags))
		}
	} else {
		removed, err := eng.DestroyStack(ctx, st, rigger.DestroyOptions{PurgeSecrets: op.Spec.PurgeSecrets})
		for _, ref := range removed {
			outcomes = append(outcomes, RiggerOperationRelease{Namespace: ref.Namespace, Release: ref.Name, Action: "remove"})
		}

		runErr = err
		releaseStopped = err != nil && strings.Contains(err.Error(), errReleaseInterrupted.Error())
	}

	logClosed = true
	dropped := w.close()

	s.riggerOps.mu.Lock()
	cancelled, term := run.cancelled, run.term
	s.riggerOps.mu.Unlock()

	// A leader change cut the operation short: this server saw that it is
	// no longer the leader; or the leadership term of the releases it
	// started in ended, which stops the writes of its releases (503) even
	// when the server is the leader again by now; or a release write was
	// stopped by the leader change all the same (its release was changed by
	// a new leader). The operation ends Interrupted, which the deployer and
	// the UI apply again; Failed would be final. This server writes it when
	// it can: a server that is the leader again would otherwise leave the
	// operation Running, as its operator found it running when the term
	// began. A server that is not the leader writes nothing, and the new
	// leader marks the operation Interrupted.
	//
	// An operation whose term ended and that then failed for another reason
	// in the next term (a release refused after the term began again) ends
	// Interrupted too: the stack is applied once more than it would be, and
	// fails there again for its own reason. Telling the two apart is not
	// worth that one apply.
	interrupted := riggerOperationInterrupted(lost, term, releaseStopped)

	s.writeRiggerOperationEnd(op, obj, riggerOperationEnd{
		outcomes: outcomes, runErr: runErr, cancelled: cancelled, interrupted: interrupted,
		logStored: w.stored.Load(), logDropped: dropped, applied: applied,
	})
}

// riggerOperationEnd is how an operation the leader ran ended: what it did
// to each release, its error, whether it was cancelled or interrupted by a
// leader change, what went of its log to the bus, and the record of its
// apply should it have succeeded in full.
type riggerOperationEnd struct {
	outcomes    []RiggerOperationRelease
	runErr      error
	cancelled   bool
	interrupted bool
	logStored   bool
	logDropped  int64
	applied     *structs.RiggerStackRecord
}

// riggerInterruptedError is the error of an operation that a leader change
// cut short on the server that ran it.
const riggerInterruptedError = "a leader change interrupted it: " + riggerApplyAgain

// riggerOperationInterrupted reports whether a leader change cut an
// operation short (runRiggerOperation): the server saw the loss of its
// leadership (lost is closed), the leadership term of the releases the
// operation started in ended (term), or a release write said so
// (releaseStopped).
func riggerOperationInterrupted(lost <-chan struct{}, term context.Context, releaseStopped bool) bool {
	select {
	case <-lost:
		return true
	default:
	}

	return (term != nil && term.Err() != nil) || releaseStopped
}

// riggerDiagsInterrupted reports whether a diagnostic of an apply, its
// summary or its detail, says that a leader change interrupted a release
// write. Each one is read: the text of the diagnostics keeps the first
// error only (diagsText).
func riggerDiagsInterrupted(diags hcl.Diagnostics) bool {
	for _, d := range diags {
		if d != nil && (strings.Contains(d.Summary, errReleaseInterrupted.Error()) || strings.Contains(d.Detail, errReleaseInterrupted.Error())) {
			return true
		}
	}

	return false
}

// writeRiggerOperationEnd writes the end of an operation this server ran,
// and the record of its stack with it in the same apply, then the event of
// the end in the log of the operation.
func (s *Server) writeRiggerOperationEnd(op *RiggerOperation, obj *structs.CustomObject, end riggerOperationEnd) {
	phase := riggerOpSucceeded

	switch {
	case end.runErr != nil && end.cancelled:
		phase = riggerOpCancelled
	case end.runErr != nil && end.interrupted:
		phase = riggerOpInterrupted
	case end.runErr != nil:
		phase = riggerOpFailed
	}

	record := riggerRecordAtEnd(op, end.applied, phase, end.outcomes)
	if record.record.Succeeded {
		// The secrets as the apply left them; a state that can't be read
		// leaves the record of an apply that did not succeed in full.
		snap, err := s.State().Snapshot()
		if err == nil {
			err = riggerSecretIndexes(snap, record.record)
		}

		if err != nil {
			s.logger.Named("rigger").Warn("the secrets of a stack were not read; its record says its apply did not succeed in full",
				"operation", op.Namespace+"/"+op.Name, "error", err)

			record = riggerRecordNotApplied(op)
		}
	}

	s.endRiggerOperation(op.Namespace, op.Name, func(st *RiggerOperationStatus) {
		// Ended already: the new leader marked it Interrupted (or a write
		// of this end that seemed to fail was applied). A late end does
		// not overwrite that phase.
		if st.Phase != riggerOpRunning {
			return
		}

		st.Phase, st.Outcomes = phase, end.outcomes
		st.FinishedAt = time.Now().UTC().Format(time.RFC3339)
		st.LogStored, st.LogDropped = end.logStored, end.logDropped

		switch {
		case phase == riggerOpInterrupted:
			st.Error = operatorMessage(riggerInterruptedError + "; " + end.runErr.Error())
		case end.runErr != nil:
			st.Error = operatorMessage(end.runErr.Error())
		}
	}, record)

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
// The write that ends the operation (its phase was Running and is no
// longer) changes the record of its stack as record says, in the same
// apply; nil leaves it.
func (s *Server) finishRiggerOperation(namespace, name string, change func(*RiggerOperationStatus), record *riggerRecordChange) error {
	var err error

	for range 5 {
		var (
			op  *RiggerOperation
			obj *structs.CustomObject
		)

		if op, obj, err = s.riggerOperation(namespace, name); err != nil {
			break
		}

		wasRunning := op.Status.Phase == riggerOpRunning
		before := op.Status
		change(&op.Status)

		// A change that changed nothing (the operation ended already) is
		// not written.
		if reflect.DeepEqual(before, op.Status) {
			return nil
		}

		ends := record
		if !wasRunning || !isFinishedRiggerOperation(op.Status.Phase) {
			ends = nil
		}

		if _, err = s.writeRiggerOperationWith(obj, op, ends); err == nil {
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
// until it returns. The record of the stack changes with the end as record
// says (finishRiggerOperation).
func (s *Server) endRiggerOperation(namespace, name string, change func(*RiggerOperationStatus), record *riggerRecordChange) {
	deadline := time.Now().Add(riggerEndTimeout)

	for wait := riggerEndRetry; ; wait = min(2*wait, operatorsRetry) {
		err := s.finishRiggerOperation(namespace, name, change, record)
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
	return s.writeRiggerOperationWith(stored, op, nil)
}

// writeRiggerOperationWith is writeRiggerOperation that changes the record
// of the stack of the operation in the same Raft apply, as record says; nil
// leaves the record.
func (s *Server) writeRiggerOperationWith(stored *structs.CustomObject, op *RiggerOperation,
	record *riggerRecordChange) (*structs.CustomObject, error) {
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

	if record == nil {
		return s.writeOperatorObject(obj)
	}

	return s.writeOperatorObjectBy(obj, func(req *structs.CustomObjectUpsertStateRequest) (uint64, error) {
		_, index, err := s.raftApply(structs.RiggerOperationWriteRequestType|structs.IgnoreUnknownTypeFlag, &structs.RiggerOperationWriteRequest{
			Object: req.Object, ExpectedModifyIndex: req.ExpectedModifyIndex,
			Record: record.record, DeleteRecord: record.remove, RecordAtEnd: record.atEnd,
			WriteRequest: req.WriteRequest,
		})

		return index, err
	})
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
	}, nil)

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
					st.Error = "the server that ran it is no longer the leader, or could not write its end: " + riggerApplyAgain
				}
			}, riggerRecordNotApplied(op))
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
func (o *riggerOperationOperator) keepLast(objs []*structs.CustomObject) {
	if len(objs) <= riggerOperationsKept {
		return
	}

	slices.SortFunc(objs, func(a, b *structs.CustomObject) int { return cmp.Compare(b.CreateIndex, a.CreateIndex) })

	for _, obj := range objs[riggerOperationsKept:] {
		op, err := riggerOperationFromObject(obj)
		if err != nil || !isFinishedRiggerOperation(op.Status.Phase) {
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
