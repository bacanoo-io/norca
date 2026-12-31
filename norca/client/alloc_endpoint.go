// Copyright (c) HashiCorp, Inc.
// Modifications Copyright (c) 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package client

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"sync"
	"sync/atomic"
	"time"

	"github.com/bacanoo-io/norca/norca/acl"
	"github.com/bacanoo-io/norca/norca/client/allocrunner/interfaces"
	cstructs "github.com/bacanoo-io/norca/norca/client/structs"
	"github.com/bacanoo-io/norca/norca/helper/pointer"
	"github.com/bacanoo-io/norca/norca/helper/uuid"
	nstructs "github.com/bacanoo-io/norca/norca/norca/structs"
	"github.com/bacanoo-io/norca/norca/plugins/drivers"
	"github.com/hashicorp/go-metrics"
	"github.com/hashicorp/go-msgpack/codec"
)

// Allocations endpoint is used for interacting with client allocations
type Allocations struct {
	c *Client

	loginTimes loginTimes
}

func NewAllocationsEndpoint(c *Client) *Allocations {
	a := &Allocations{c: c, loginTimes: defaultLoginTimes}
	a.c.streamingRpcs.Register("Allocations.Exec", a.exec)
	a.c.streamingRpcs.Register("Allocations.Console", a.console)
	a.c.streamingRpcs.Register(cstructs.AllocSnapshotRPCMethod, a.snapshot)
	return a
}

// GarbageCollectAll is used to garbage collect all allocations on a client.
func (a *Allocations) GarbageCollectAll(args *nstructs.NodeSpecificRequest, reply *nstructs.GenericResponse) error {
	defer metrics.MeasureSince([]string{"client", "allocations", "garbage_collect_all"}, time.Now())

	// Check node write permissions
	if aclObj, err := a.c.ResolveToken(args.AuthToken); err != nil {
		return err
	} else if aclObj != nil && !aclObj.AllowNodeWrite() {
		return nstructs.ErrPermissionDenied
	}

	a.c.CollectAllAllocs()
	return nil
}

// GarbageCollect is used to garbage collect an allocation on a client.
func (a *Allocations) GarbageCollect(args *nstructs.AllocSpecificRequest, reply *nstructs.GenericResponse) error {
	defer metrics.MeasureSince([]string{"client", "allocations", "garbage_collect"}, time.Now())

	alloc, err := a.c.GetAlloc(args.AllocID)
	if err != nil {
		return err
	}

	// Check namespace submit job permission.
	if aclObj, err := a.c.ResolveToken(args.AuthToken); err != nil {
		return err
	} else if aclObj != nil && !aclObj.AllowNsOp(alloc.Namespace, acl.NamespaceCapabilitySubmitJob) {
		return nstructs.ErrPermissionDenied
	}

	if !a.c.CollectAllocation(args.AllocID) {
		return fmt.Errorf("No such allocation on client, or allocation not eligible for GC")
	}

	return nil
}

// Signal is used to send a signal to an allocation's tasks on a client.
func (a *Allocations) Signal(args *nstructs.AllocSignalRequest, reply *nstructs.GenericResponse) error {
	defer metrics.MeasureSince([]string{"client", "allocations", "signal"}, time.Now())

	alloc, err := a.c.GetAlloc(args.AllocID)
	if err != nil {
		return err
	}

	// Check namespace alloc-lifecycle permission.
	if aclObj, err := a.c.ResolveToken(args.AuthToken); err != nil {
		return err
	} else if aclObj != nil && !aclObj.AllowNsOp(alloc.Namespace, acl.NamespaceCapabilityAllocLifecycle) {
		return nstructs.ErrPermissionDenied
	}

	return a.c.SignalAllocation(args.AllocID, args.Task, args.Signal)
}

// Restart is used to trigger a restart of an allocation or a subtask on a client.
func (a *Allocations) Restart(args *nstructs.AllocRestartRequest, reply *nstructs.GenericResponse) error {
	defer metrics.MeasureSince([]string{"client", "allocations", "restart"}, time.Now())

	alloc, err := a.c.GetAlloc(args.AllocID)
	if err != nil {
		return err
	}

	// Check namespace alloc-lifecycle permission.
	if aclObj, err := a.c.ResolveToken(args.AuthToken); err != nil {
		return err
	} else if aclObj != nil && !aclObj.AllowNsOp(alloc.Namespace, acl.NamespaceCapabilityAllocLifecycle) {
		return nstructs.ErrPermissionDenied
	}

	return a.c.RestartAllocation(args.AllocID, args.TaskName, args.AllTasks)
}

// Stats is used to collect allocation statistics
func (a *Allocations) Stats(args *cstructs.AllocStatsRequest, reply *cstructs.AllocStatsResponse) error {
	defer metrics.MeasureSince([]string{"client", "allocations", "stats"}, time.Now())

	alloc, err := a.c.GetAlloc(args.AllocID)
	if err != nil {
		return err
	}

	// Check read-job permission.
	if aclObj, err := a.c.ResolveToken(args.AuthToken); err != nil {
		return err
	} else if aclObj != nil && !aclObj.AllowNsOp(alloc.Namespace, acl.NamespaceCapabilityReadJob) {
		return nstructs.ErrPermissionDenied
	}

	clientStats := a.c.StatsReporter()
	aStats, err := clientStats.GetAllocStats(args.AllocID)
	if err != nil {
		return err
	}

	stats, err := aStats.LatestAllocStats(args.Task)
	if err != nil {
		return err
	}

	reply.Stats = stats
	return nil
}

// Checks is used to retrieve nomad service discovery check status information.
func (a *Allocations) Checks(args *cstructs.AllocChecksRequest, reply *cstructs.AllocChecksResponse) error {
	defer metrics.MeasureSince([]string{"client", "allocations", "checks"}, time.Now())

	// Get the allocation
	alloc, err := a.c.GetAlloc(args.AllocID)
	if err != nil {
		return err
	}

	// Check read-job permission
	if aclObj, aclErr := a.c.ResolveToken(args.AuthToken); aclErr != nil {
		return aclErr
	} else if aclObj != nil && !aclObj.AllowNsOp(alloc.Namespace, acl.NamespaceCapabilityReadJob) {
		return nstructs.ErrPermissionDenied
	}

	// Get the status information for the allocation
	reply.Results = a.c.checkStore.List(alloc.ID)

	return nil
}

// exec is used to execute command in a running task
func (a *Allocations) exec(conn io.ReadWriteCloser) {
	defer metrics.MeasureSince([]string{"client", "allocations", "exec"}, time.Now())
	defer conn.Close()

	execID := uuid.Generate()
	decoder := codec.NewDecoder(conn, nstructs.MsgpackHandle)
	encoder := codec.NewEncoder(conn, nstructs.MsgpackHandle)

	ctx, cancel := context.WithCancelCause(context.Background())
	defer cancel(nil)
	stream := newExecStream(decoder, encoder, func() { cancel(errExecUserGone) })

	code, err := a.execImpl(ctx, stream, decoder, execID, func(why error) {
		endExec(conn, stream, cancel, fmt.Errorf("the session has ended: %w", why), execEndTimeout)
	})
	if err != nil {
		a.c.logger.Info("task exec session ended with an error", "exec_id", execID, "error", err, "code", code)
		if !errors.Is(err, errExecUserGone) {
			stream.tellEnd(err, code)
		}
		return
	}

	a.c.logger.Info("task exec session ended", "exec_id", execID)
}

// errExecUserGone is the end of an exec session whose connection has ended.
// Nobody is there to be told, and output may be on its way to the connection.
var errExecUserGone = errors.New("the user of the exec session is gone")

// execEndTimeout is how long the last messages of an exec session may take
// that Norca ends. A user behind a slow line can have the time to get them.
const execEndTimeout = 30 * time.Second

// endExec ends an open exec session with a reason of Norca. The command ends
// first, as when the user goes away: neither a user who takes nothing nor a
// driver that does not end holds up the other. limit is how long the user may
// take for the output that is on its way and the reason. The exit code of the
// ended command does not take the place of the reason.
func endExec(conn io.Closer, stream *execStream, cancel context.CancelCauseFunc, why error, limit time.Duration) {
	stream.ending.Store(true)
	cancel(why)
	cut := time.AfterFunc(limit, func() { conn.Close() })
	defer cut.Stop()
	stream.tellEnd(why, pointer.Of(int64(http.StatusForbidden)))
	conn.Close()
}

// execImpl runs an exec session on the stream until ctx is done. It calls end
// when the user has lost the right to the session.
func (a *Allocations) execImpl(ctx context.Context, stream *execStream, decoder *codec.Decoder, execID string,
	end func(why error)) (code *int64, err error) {

	// Decode the arguments
	var req cstructs.AllocExecRequest
	if err := decoder.Decode(&req); err != nil {
		return pointer.Of(int64(500)), err
	}

	if a.c.GetConfig().DisableRemoteExec {
		return nil, nstructs.ErrPermissionDenied
	}

	if req.AllocID == "" {
		return pointer.Of(int64(400)), allocIDNotPresentErr
	}
	ar, err := a.c.getAllocRunner(req.AllocID)
	if err != nil {
		code := pointer.Of(int64(500))
		if nstructs.IsErrUnknownAllocation(err) {
			code = pointer.Of(int64(404))
		}

		return code, err
	}
	alloc := ar.Alloc()

	aclObj, ident, err := a.c.resolveTokenAndACL(req.QueryOptions.AuthToken, cacheFirst)
	{
		// log access
		logArgs := []any{
			"exec_id", execID,
			"alloc_id", req.AllocID,
			"task", req.Task,
			"command", req.Cmd,
			"tty", req.Tty,
		}
		if ident != nil {
			if ident.ACLToken != nil {
				logArgs = append(logArgs,
					"access_token_name", ident.ACLToken.Name,
					"access_token_id", ident.ACLToken.AccessorID,
				)
			} else if ident.Claims != nil {
				logArgs = append(logArgs,
					"caller_namespace", ident.Claims.Namespace,
					"caller_job_id", ident.Claims.JobID,
					"caller_alloc_id", ident.Claims.AllocationID,
					"caller_task", ident.Claims.TaskName,
				)
			}
		}

		a.c.logger.Info("task exec session starting", logArgs...)
	}

	// Check alloc-exec permission.
	if err != nil {
		return nil, err
	} else if err := execLogin.checkRight(aclObj, alloc.Namespace); err != nil {
		return nil, err
	}

	// Validate the arguments
	if req.Task == "" {
		return pointer.Of(int64(400)), taskNotPresentErr
	}
	if len(req.Cmd) == 0 {
		return pointer.Of(int64(400)), errors.New("command is not present")
	}

	if code, err := a.checkTaskLogin(execLogin, ar, aclObj, req.Task, req.QueryOptions.AuthToken); err != nil {
		return code, err
	}

	h := ar.GetTaskExecHandler(req.Task)
	if h == nil {
		return pointer.Of(int64(404)), fmt.Errorf("task %q is not running.", req.Task)
	}

	a.watchLogin(ctx, execLogin, ar, req.Task, req.QueryOptions.AuthToken, ident, end)
	err = h(ctx, req.Cmd, req.Tty, stream)
	var lost *loginEnd
	if why := context.Cause(ctx); errors.As(why, &lost) && !stream.hasExited() {
		return pointer.Of(int64(http.StatusForbidden)), why
	}
	if err != nil && ctx.Err() != nil {
		return nil, errExecUserGone
	}
	if err != nil {
		code := pointer.Of(int64(500))
		return code, err
	}

	return nil, nil
}

// checkTaskLogin checks what exec and the console of a VM have in common, after
// the right for them: a login at the task gives what the task has. The code
// goes with the error.
func (a *Allocations) checkTaskLogin(login taskLogin, ar interfaces.AllocRunner, aclObj *acl.ACL, task, token string) (*int64, error) {
	alloc := ar.Alloc()
	capabilities, err := ar.GetTaskDriverCapabilities(task)
	if err != nil {
		code := pointer.Of(int64(500))
		if nstructs.IsErrUnknownAllocation(err) {
			code = pointer.Of(int64(404))
		}

		return code, err
	}

	// check node access
	if aclObj != nil && capabilities.FSIsolation == drivers.FSIsolationNone {
		exec := aclObj.AllowNsOp(alloc.Namespace, acl.NamespaceCapabilityAllocNodeExec)
		if !exec {
			return nil, nstructs.ErrPermissionDenied
		}
	}

	// check the ACL policies bound to the allocation's job
	if aclObj != nil && !aclObj.IsManagement() {
		if code, err := a.checkBoundPolicies(alloc, token, login.method, login.name); err != nil {
			return code, err
		}
	}

	allocState, err := a.c.GetAllocState(alloc.ID)
	if err != nil {
		code := pointer.Of(int64(500))
		if nstructs.IsErrUnknownAllocation(err) {
			code = pointer.Of(int64(404))
		}

		return code, err
	}

	// Check that the task is there
	taskState := allocState.TaskStates[task]
	if taskState == nil {
		return pointer.Of(int64(400)), fmt.Errorf("unknown task name %q", task)
	}

	if taskState.StartedAt.IsZero() {
		return pointer.Of(int64(404)), fmt.Errorf("task %q not started yet.", task)
	}
	return nil, nil
}

// checkBoundPolicies asks the servers whether the bearer token may exec
// into the allocation as far as the ACL policies bound to its job go (review
// finding JOG-14). A command run in a task sees the task's environment and
// secrets directory, and with them its workload identity token and the
// policies bound to the job; only the servers know those policies and the
// token's roles. So every exec with a token that isn't management asks
// Alloc.CheckExecBoundPolicies, whichever way the exec reached the client (the
// console of a VM has a method of its own, for the same reason),
// and nothing is cached: a policy bound or a role changed a moment ago
// counts. When the servers can't answer, the exec is refused (fail closed),
// even into an allocation whose job has no bound policies: the client
// doesn't know which ones have.
func (a *Allocations) checkBoundPolicies(alloc *nstructs.Allocation, bearerToken, method, login string) (*int64, error) {
	args := nstructs.AllocSpecificRequest{
		AllocID: alloc.ID,
		QueryOptions: nstructs.QueryOptions{
			Region:    a.c.Region(),
			Namespace: alloc.Namespace,
			AuthToken: bearerToken,
		},
	}
	var reply nstructs.GenericResponse
	err := a.c.RPC(method, &args, &reply)

	// Client.RPC returns nil without asking when the client shuts down.
	select {
	case <-a.c.shutdownCh:
		return nil, errors.New("client is shutting down")
	default:
	}

	if err == nil {
		return nil, nil
	}
	if code, msg, ok := nstructs.CodeFromRPCCodedErr(err); ok {
		return pointer.Of(int64(code)), errors.New(msg)
	}
	if nstructs.IsErrPermissionDenied(err) {
		return pointer.Of(int64(403)), err
	}
	return nil, fmt.Errorf("%s needs the servers to check the ACL policies bound to the job of allocation %q, and they could not: %w", login, alloc.ID, err)
}

// newExecStream returns a new exec stream as expected by drivers that interpolate with RPC streaming format.
// It calls gone when the connection of the user has ended.
func newExecStream(decoder *codec.Decoder, encoder *codec.Encoder, gone func()) *execStream {
	buf := new(bytes.Buffer)
	return &execStream{
		decoder: decoder,
		gone:    gone,

		buf:        buf,
		encoder:    encoder,
		frameCodec: codec.NewEncoder(buf, nstructs.JsonHandle),
	}
}

type execStream struct {
	decoder *codec.Decoder
	gone    func()
	ending  atomic.Bool // Norca ends the session: the driver sends nothing more

	mu         sync.Mutex // of what is below: the driver and the end of the session both send
	encoder    *codec.Encoder
	buf        *bytes.Buffer
	frameCodec *codec.Encoder
	exited     bool // the exit code of the command was sent
	ended      bool // nothing more is sent, after the exit code or an error
}

// errExecEnded is what a driver gets that sends after the end of the session.
var errExecEnded = errors.New("the exec session is over")

// tellEnd sends the reason why the session has ended, if the user does not
// have an end yet.
func (s *execStream) tellEnd(why error, code *int64) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.ended {
		return
	}
	s.ended = true
	handleStreamResultError(why, code, s.encoder)
}

func (s *execStream) hasExited() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.exited
}

// Send sends driver output response across RPC mechanism using cstructs.StreamErrWrapper
func (s *execStream) Send(m *drivers.ExecTaskStreamingResponseMsg) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.ended || s.ending.Load() {
		return errExecEnded
	}
	s.buf.Reset()
	s.frameCodec.Reset(s.buf)

	s.frameCodec.MustEncode(m)
	err := s.encoder.Encode(cstructs.StreamErrWrapper{
		Payload: s.buf.Bytes(),
	})
	if err != nil {
		s.gone()
	} else if m.Exited {
		s.exited, s.ended = true, true
	}
	return err
}

// Recv returns next exec user input from the RPC to be passed to driver exec handler.
//
// The end of the input is a message, so the end of the connection is always an
// error here. It must not be an io.EOF, which the drivers take for the end of
// the input only and let the command go on.
func (s *execStream) Recv() (*drivers.ExecTaskStreamingRequestMsg, error) {
	req := drivers.ExecTaskStreamingRequestMsg{}
	if err := s.decoder.Decode(&req); err != nil {
		s.gone()
		return nil, fmt.Errorf("the connection of the exec session ended: %v", err)
	}
	return &req, nil
}
