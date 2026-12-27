// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package norca

import (
	"errors"
	"io"
	"net"
	"net/rpc"
	"testing"
	"time"

	msgpackrpc "github.com/hashicorp/net-rpc-msgpackrpc"
	"github.com/shoenig/test/must"

	"github.com/bacanoo-io/norca/norca/ci"
	"github.com/bacanoo-io/norca/norca/helper/pool"
	"github.com/bacanoo-io/norca/norca/helper/testlog"
	"github.com/bacanoo-io/norca/norca/norca/structs"
	"github.com/bacanoo-io/norca/norca/testutil"
)

// PanicTester is an RPC endpoint with a defect.
type PanicTester struct{}

func (PanicTester) Nil(_ *structs.GenericRequest, reply *structs.GenericResponse) error {
	var node *structs.Node
	reply.Index = node.ModifyIndex
	return nil
}

func (PanicTester) Works(_ *structs.GenericRequest, reply *structs.GenericResponse) error {
	reply.Index = 7
	return nil
}

func TestRPC_PanicEndsOnlyTheRequest(t *testing.T) {
	ci.Parallel(t)

	s1, cleanup := TestServer(t, func(c *Config) { c.NumSchedulers = 0 })
	defer cleanup()
	testutil.WaitForLeader(t, s1.RPC)

	server := rpc.NewServer()
	must.NoError(t, server.Register(PanicTester{}))
	near, far := net.Pipe()
	defer near.Close()
	go s1.handleNomadConn(t.Context(), far, server)

	// The connection answers the next requests.
	codec := pool.NewClientCodec(near)
	for range 2 {
		var out structs.GenericResponse
		err := msgpackrpc.CallWithCodec(codec, "PanicTester.Nil", &structs.GenericRequest{}, &out)
		must.EqError(t, err, errRPCPanic.Error())
		must.NoError(t, msgpackrpc.CallWithCodec(codec, "PanicTester.Works", &structs.GenericRequest{}, &out))
		must.Eq(t, 7, out.Index)
	}

	// A call within the process gets the error too.
	must.NoError(t, s1.rpcServer.Register(PanicTester{}))
	must.EqError(t, s1.RPC("PanicTester.Nil", &structs.GenericRequest{}, &structs.GenericResponse{}), errRPCPanic.Error())
}

// brokenAnswerCodec panics while it writes the answer.
type brokenAnswerCodec struct{ discardServerCodec }

func (brokenAnswerCodec) ReadRequestHeader(r *rpc.Request) error {
	r.ServiceMethod = "PanicTester.Works"
	return nil
}
func (brokenAnswerCodec) ReadRequestBody(any) error              { return nil }
func (brokenAnswerCodec) WriteResponse(*rpc.Response, any) error { panic(errors.New("no answer")) }

// After a panic within an answer nobody knows what was sent of it: the
// connection must be closed.
func TestRPC_PanicWithinTheAnswer(t *testing.T) {
	ci.Parallel(t)

	server := rpc.NewServer()
	must.NoError(t, server.Register(PanicTester{}))
	c := &requestCodec{ServerCodec: brokenAnswerCodec{}}
	must.ErrorIs(t, c.serve(server, testlog.HCLogger(t)), errRPCPanic)
	must.True(t, c.answeredError)
}

func TestRPC_PanicOfAStreamingRequest(t *testing.T) {
	ci.Parallel(t)

	s1, cleanup := TestServer(t, func(c *Config) { c.NumSchedulers = 0 })
	defer cleanup()
	testutil.WaitForLeader(t, s1.RPC)
	s1.streamingRpcs.Register("PanicTester.Stream", func(io.ReadWriteCloser) { panic("defect") })

	handler, err := s1.StreamingRpcHandler("PanicTester.Stream")
	must.NoError(t, err)
	near, far := net.Pipe()
	defer near.Close()
	go handler(far)

	must.NoError(t, near.SetReadDeadline(time.Now().Add(10*time.Second)))
	_, err = near.Read(make([]byte, 1))
	must.ErrorIs(t, err, io.EOF)
}
