// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package client

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"sync"
	"time"

	"github.com/hashicorp/go-metrics"
	"github.com/hashicorp/go-msgpack/codec"

	"github.com/bacanoo-io/norca/norca/client/allocrunner/interfaces"
	"github.com/bacanoo-io/norca/norca/client/pluginmanager/drivermanager"
	cstructs "github.com/bacanoo-io/norca/norca/client/structs"
	"github.com/bacanoo-io/norca/norca/helper/pointer"
	"github.com/bacanoo-io/norca/norca/helper/uuid"
	"github.com/bacanoo-io/norca/norca/norca/structs"
	"github.com/bacanoo-io/norca/norca/plugins/drivers"
	dproto "github.com/bacanoo-io/norca/norca/plugins/drivers/proto"
)

const (
	// consoleSendTimeout is how long a user may take no output. It is long, because a terminal
	// takes none while its user marks a text in it.
	consoleSendTimeout = 5 * time.Minute

	// consoleInputLimit is how much input waits for a guest that takes none.
	consoleInputLimit = 1024 * 1024

	// consoleEndTimeout is how long each message may take after the end of a session. The console
	// is free by then, so a user behind a slow line can have the time to get the last output and
	// the reason.
	consoleEndTimeout = 30 * time.Second

	// consoleMessageSize is the most output in one message. It is small, so that a slow line takes
	// a message in much less than consoleEndTimeout.
	consoleMessageSize = 4 * 1024

	// consoleOpenTimeout is how long a driver may take to open a console.
	consoleOpenTimeout = 30 * time.Second
)

// The ends of a session, beside those that the driver names.
var (
	errConsoleUserGone   = errors.New("the user is gone")
	errConsoleUserStuck  = errors.New("the user did not take the output")
	errConsoleVMEnded    = errors.New("the VM has ended")
	errConsoleInputFull  = errors.New("the VM does not take the input")
	errConsoleClientEnds = errors.New("the agent of the node ends")
	errConsoleNoReason   = errors.New("the console has ended")
)

// console connects a user with the console of a VM. The messages are those of an exec session
// with a terminal.
//
// The console is a login at the machine. A user can come to a node without a server, so the
// node writes the audit records: one at the start, also of a user who is refused, and one at the
// end. What is shown and typed is in none, and in no log.
func (a *Allocations) console(conn io.ReadWriteCloser) {
	defer metrics.MeasureSince([]string{"client", "allocations", "console"}, time.Now())
	defer conn.Close()
	decoder := codec.NewDecoder(conn, structs.MsgpackHandle)
	encoder := codec.NewEncoder(conn, structs.MsgpackHandle)

	var req cstructs.AllocConsoleRequest
	if err := decoder.Decode(&req); err != nil {
		handleStreamResultError(err, pointer.Of(int64(http.StatusInternalServerError)), encoder)
		return
	}
	who, open, ar, code, err := a.checkConsole(&req)
	audit := a.auditConsole(&req, who)
	var console drivers.Console
	if err == nil {
		console, code, err = openConsoleOf(open, &req)
	}
	if err != nil {
		result := "error"
		if structs.IsErrPermissionDenied(err) {
			result = "denied"
		}
		audit("start", "result", result, "error", err)
		handleStreamResultError(err, code, encoder)
		return
	}

	audit("start", "result", "success")
	start := time.Now()
	ctx, cancel := context.WithCancelCause(context.Background())
	defer cancel(nil)
	go func() {
		select {
		case <-a.c.shutdownCh:
			cancel(errConsoleClientEnds)
		case <-ctx.Done():
		}
	}()
	a.watchLogin(ctx, consoleLogin, ar, req.Task, req.QueryOptions.AuthToken, who, cancel)
	stream := newExecStream(decoder, encoder, func() {}) // runConsole sees the errors itself
	err = runConsole(ctx, stream, console, func() { conn.Close() }, func(why error) {
		audit("end", "reason", why, "duration", time.Since(start).Round(time.Millisecond))
	})
	tellConsoleEnd(conn, encoder, err)
}

// tellConsoleEnd tells the user why the session has ended.
func tellConsoleEnd(conn io.Closer, encoder *codec.Encoder, why error) {
	code := http.StatusInternalServerError
	var lost *loginEnd
	switch {
	case errors.As(why, &lost):
		code = http.StatusForbidden
	case errors.Is(why, errConsoleUserGone), errors.Is(why, errConsoleUserStuck):
		return // nobody is there
	case errors.Is(why, drivers.ErrConsoleTaken):
		code = http.StatusConflict
	case errors.Is(why, errConsoleVMEnded):
		code = http.StatusNotFound
	}
	last := time.AfterFunc(consoleEndTimeout, func() { conn.Close() })
	defer last.Stop()
	handleStreamResultError(why, pointer.Of(int64(code)), encoder)
}

type consoleOpener = drivermanager.TaskConsoleOpener

// checkConsole checks a request in the order in which exec does it. It returns who sent it, if
// that is known, also with an error. The code goes with the error.
func (a *Allocations) checkConsole(req *cstructs.AllocConsoleRequest) (
	who *structs.AuthenticatedIdentity, open consoleOpener, ar interfaces.AllocRunner, code *int64, err error) {

	badRequest := pointer.Of(int64(http.StatusBadRequest))
	aclObj, who, aclErr := a.c.resolveTokenAndACL(req.QueryOptions.AuthToken, cacheFirst)
	if a.c.GetConfig().DisableRemoteExec {
		return who, nil, nil, nil, structs.ErrPermissionDenied
	}
	if err := req.CheckLengths(); err != nil {
		return who, nil, nil, badRequest, err
	}
	if req.AllocID == "" {
		return who, nil, nil, badRequest, allocIDNotPresentErr
	}
	ar, err = a.c.getAllocRunner(req.AllocID)
	if structs.IsErrUnknownAllocation(err) {
		return who, nil, nil, pointer.Of(int64(http.StatusNotFound)), err
	}
	if err != nil {
		return who, nil, nil, pointer.Of(int64(http.StatusInternalServerError)), err
	}
	if aclErr != nil {
		return who, nil, nil, nil, aclErr
	}
	if err := consoleLogin.checkRight(aclObj, ar.Alloc().Namespace); err != nil {
		return who, nil, nil, nil, err
	}

	if req.Task == "" {
		return who, nil, nil, badRequest, taskNotPresentErr
	}
	open, err = ar.GetTaskConsole(req.Task)
	if errors.Is(err, drivers.ErrNoConsole) {
		return who, nil, nil, badRequest, fmt.Errorf("task %q has no console: %w", req.Task, err)
	}
	if err != nil {
		return who, nil, nil, badRequest, err
	}
	code, err = a.checkTaskLogin(consoleLogin, ar, aclObj, req.Task, req.QueryOptions.AuthToken)
	return who, open, ar, code, err
}

func openConsoleOf(open consoleOpener, req *cstructs.AllocConsoleRequest) (drivers.Console, *int64, error) {
	ctx, cancel := context.WithTimeout(context.Background(), consoleOpenTimeout)
	defer cancel()
	console, err := open(ctx, req.TakeOver)
	if err == nil && console == nil {
		err = drivers.ErrNoConsole
	}
	code := http.StatusInternalServerError
	switch {
	case err == nil:
		return console, nil, nil
	case errors.Is(err, drivers.ErrNoConsole):
		code, err = http.StatusBadRequest, fmt.Errorf("task %q has no console: %w", req.Task, err)
	case errors.Is(err, drivers.ErrConsoleInUse):
		code = http.StatusConflict
	case errors.Is(err, drivers.ErrTaskNotFound):
		code, err = http.StatusNotFound, fmt.Errorf("task %q is not running", req.Task)
	}
	return nil, pointer.Of(int64(code)), err
}

// auditConsole returns the call that writes the audit records of one session.
func (a *Allocations) auditConsole(req *cstructs.AllocConsoleRequest, who *structs.AuthenticatedIdentity) func(phase string, more ...any) {
	logger := a.c.logger.ResetNamed("client.audit")
	allocID, task := req.AuditNames()
	fields := []any{
		"audit", true,
		"operation", "Allocations.Console",
		"node_id", a.c.NodeID(),
		"region", a.c.Region(),
		"console_id", uuid.Generate(),
		// Not alloc_id and task: those are of a caller with a workload identity
		"console_alloc_id", allocID,
		"console_task", task,
		"take_over", req.TakeOver,
	}
	fields = append(fields, who.AuditFields()...)
	return func(phase string, more ...any) {
		logger.Info("console of a VM", append(append(fields[:len(fields):len(fields)], "phase", phase), more...)...)
	}
}

// runConsole connects the stream of a user with a console until one of them ends or ctx is done,
// closes the console and returns the reason. It calls ended with the reason as soon as that is
// known: a user who takes the output slowly, or not at all, holds up the rest. cut ends each call
// of the stream that waits. When runConsole returns, nothing more is sent, and the caller has to
// cut the stream to end what still receives.
func runConsole(ctx context.Context, stream drivers.ExecTaskStream, console drivers.Console, cut func(), ended func(why error)) error {
	defer console.Close()
	ctx, end := context.WithCancelCause(ctx)
	defer end(nil)

	// The input is received also while the guest takes none, so that the end of the connection
	// is seen.
	input := &consoleInput{more: make(chan struct{}, 1)}
	go input.copyTo(ctx, console)
	go func() {
		for {
			msg, err := stream.Recv()
			if err != nil {
				end(errConsoleUserGone)
				return
			}
			// The end of the input is not the end of the session: the output goes on. The size
			// of the terminal cannot be told to a serial port.
			if !input.add(msg.GetStdin().GetData()) {
				end(errConsoleInputFull)
				return
			}
		}
	}()

	sending := &sendLimit{limit: consoleSendTimeout, over: func() {
		end(errConsoleUserStuck)
		cut()
	}}
	sent := make(chan struct{}) // closed when nothing more is sent
	go func() {
		defer close(sent)
		buf := make([]byte, consoleMessageSize)
		for {
			n, err := console.Read(buf)
			if n > 0 {
				sending.begin()
				sendErr := stream.Send(&drivers.ExecTaskStreamingResponseMsg{
					Stdout: &dproto.ExecTaskStreamingIOOperation{Data: buf[:n]}})
				sending.done()
				if sendErr != nil {
					err = errConsoleUserGone
				}
			}
			if err != nil {
				end(err) // if there is no other reason yet
				return
			}
		}
	}()

	var why error
	select {
	case <-console.Done():
		why = console.Err()
	case <-ctx.Done():
		why = context.Cause(ctx)
	}
	hasVMEnded := errors.Is(why, io.EOF)
	if hasVMEnded {
		why = errConsoleVMEnded
	} else if why == nil {
		why = errConsoleNoReason
	}
	ended(why)
	sending.shorten(consoleEndTimeout)
	if hasVMEnded { // the user still gets the last output, as long as he takes it
		select {
		case <-sent:
			return why
		case <-ctx.Done():
		}
	}
	console.Close()
	<-sent
	return why
}

// sendLimit calls over when one message is sent for too long.
type sendLimit struct {
	mu    sync.Mutex
	limit time.Duration
	over  func()
	timer *time.Timer // nil while nothing is sent
}

func (l *sendLimit) begin() {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.timer = time.AfterFunc(l.limit, l.over)
}

func (l *sendLimit) done() {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.timer.Stop()
	l.timer = nil
}

// shorten sets another limit, also for the message that is sent now.
func (l *sendLimit) shorten(limit time.Duration) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.limit = limit
	if l.timer != nil {
		l.timer.Reset(limit)
	}
}

// consoleInput is the input that the guest has not taken yet.
type consoleInput struct {
	mu   sync.Mutex
	data []byte
	more chan struct{} // has an element if there is data
}

// add returns false if too much waits.
func (i *consoleInput) add(data []byte) bool {
	if len(data) == 0 {
		return true
	}
	i.mu.Lock()
	defer i.mu.Unlock()
	if len(i.data)+len(data) > consoleInputLimit {
		return false
	}
	i.data = append(i.data, data...)
	select {
	case i.more <- struct{}{}:
	default:
	}
	return true
}

// copyTo writes the input to the console until ctx is done or the console has ended. What it
// waits for ends when the console is closed.
func (i *consoleInput) copyTo(ctx context.Context, console io.Writer) {
	for {
		select {
		case <-ctx.Done():
			return
		case <-i.more:
		}
		i.mu.Lock()
		data := i.data
		i.data = nil
		i.mu.Unlock()
		if _, err := console.Write(data); err != nil {
			return // the output ends too, and has the reason
		}
	}
}
