// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package norca

import (
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/rpc"
	"runtime"
	"runtime/debug"

	"github.com/hashicorp/go-hclog"

	"github.com/bacanoo-io/norca/norca/norca/structs"
)

// errRPCPanic is the answer to a request whose handler panicked.
var errRPCPanic = structs.NewErrRPCCoded(http.StatusInternalServerError,
	"internal error: the server failed to handle the request, see its log")

// requestCodec serves the RPC requests of a connection, one at a time. Around
// ServeRequest of net/rpc, which answers a request before it returns and on
// the goroutine of the caller, it does two things:
//
//   - It notes whether the request was answered with an error, for the RPC
//     errors of the metrics store.
//   - It turns a panic of the handler into an error for the caller. A defect
//     that one request can reach must not end the server, and after it the next
//     leader, which gets the same request again. A panic while an entry of the Raft
//     log is applied is not caught here: that runs on a goroutine of its own, and
//     a server whose state may be wrong has to stop.
type requestCodec struct {
	rpc.ServerCodec

	request       rpc.Request // the header of the request
	handling      bool        // the request is read and not answered yet
	answeredError bool
}

func (c *requestCodec) ReadRequestHeader(r *rpc.Request) error {
	err := c.ServerCodec.ReadRequestHeader(r)
	c.request.ServiceMethod, c.request.Seq = r.ServiceMethod, r.Seq
	return err
}

func (c *requestCodec) ReadRequestBody(body any) error {
	err := c.ServerCodec.ReadRequestBody(body)
	c.handling = err == nil
	return err
}

func (c *requestCodec) WriteResponse(resp *rpc.Response, body any) error {
	c.handling = false
	if resp.Error != "" {
		c.answeredError = true
	}
	return c.ServerCodec.WriteResponse(resp, body)
}

// serve reads, handles and answers one request. After an error the connection
// can't be used any more.
func (c *requestCodec) serve(server *rpc.Server, logger hclog.Logger) (err error) {
	c.handling, c.answeredError = false, false
	defer func() {
		r := recover()
		if r == nil {
			return
		}
		logPanic(logger, "recovered a panic of an RPC request", r, "rpc_method", c.request.ServiceMethod)
		if !c.handling {
			// It happened while the request was read or the answer
			// written: what is on the connection is not known.
			c.answeredError = true
			err = errRPCPanic
			return
		}
		err = c.WriteResponse(&rpc.Response{ServiceMethod: c.request.ServiceMethod, Seq: c.request.Seq,
			Error: errRPCPanic.Error()}, struct{}{})
	}()
	return server.ServeRequest(c)
}

// recoverStreaming returns the handler of a streaming request with a recover
// around it. The connection is closed after a panic: what was sent on it is
// not known.
func recoverStreaming(handler structs.StreamingRpcHandler, method string, logger hclog.Logger) structs.StreamingRpcHandler {
	return func(conn io.ReadWriteCloser) {
		defer func() {
			if r := recover(); r != nil {
				logPanic(logger, "recovered a panic of an RPC request", r, "rpc_method", method)
				conn.Close()
			}
		}()
		handler(conn)
	}
}

// logPanic logs the panic of a request with its stack, and args as the other
// fields. The value of the panic is logged only when it is an error of the Go
// runtime, such as a nil pointer: another one may hold a sensitive value of the
// request.
func logPanic(logger hclog.Logger, msg string, value any, args ...any) {
	what := fmt.Sprintf("panic of type %T", value)
	if err, ok := value.(error); ok {
		var runtimeErr runtime.Error
		if errors.As(err, &runtimeErr) {
			what = runtimeErr.Error()
		}
	}
	logger.Error(msg, append(args, "error", what, "stack_trace", string(debug.Stack()))...)
}
