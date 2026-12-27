// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package drivers

import (
	"context"
	"errors"
	"io"
	"sync/atomic"
	"testing"
	"time"

	"github.com/bacanoo-io/norca/norca/plugins/drivers/proto"
	"github.com/shoenig/test/must"
	"google.golang.org/grpc"
)

// execClient answers ExecTaskStreaming with a stream that records CloseSend.
// Without a TTY the stream ends once it was half-closed, with one once the
// caller's input ended.
type execClient struct {
	proto.DriverClient
	stream *execStreamClient
}

func (c *execClient) ExecTaskStreaming(context.Context, ...grpc.CallOption) (proto.Driver_ExecTaskStreamingClient, error) {
	return c.stream, nil
}

type execStreamClient struct {
	grpc.ClientStream
	tty        bool
	closedSend atomic.Bool
	halfClosed chan struct{}
	inputDone  chan struct{}
}

func (s *execStreamClient) Send(*proto.ExecTaskStreamingRequest) error { return nil }
func (s *execStreamClient) CloseSend() error {
	if !s.closedSend.Swap(true) {
		close(s.halfClosed)
	}
	return nil
}
func (s *execStreamClient) Recv() (*proto.ExecTaskStreamingResponse, error) {
	if s.tty {
		<-s.inputDone
	} else {
		<-s.halfClosed
	}
	return nil, io.EOF
}

// callerInput is the caller's side: its input ends at once.
type callerInput struct{ done chan struct{} }

func (c *callerInput) Send(*ExecTaskStreamingResponseMsg) error { return nil }
func (c *callerInput) Recv() (*ExecTaskStreamingRequestMsg, error) {
	close(c.done)
	return nil, io.EOF
}

// The end of the caller's input half-closes the stream of a session without a
// TTY, which ends the command's stdin; a TTY session keeps it open (review
// finding PLG-1).
func TestExecTaskStreamingRaw_HalfCloseOnlyWithoutTTY(t *testing.T) {
	for _, tty := range []bool{false, true} {
		stream := &execStreamClient{tty: tty, halfClosed: make(chan struct{}), inputDone: make(chan struct{})}
		d := &driverPluginClient{client: &execClient{stream: stream}, doneCtx: context.Background()}
		must.NoError(t, d.ExecTaskStreamingRaw(context.Background(), "task", []string{"sh"}, tty,
			&callerInput{done: stream.inputDone}))
		must.Eq(t, !tty, stream.closedSend.Load(), must.Sprintf("tty %v", tty))
	}
}

// quietExecClient is the plugin's side of a command that writes nothing: its
// stream ends with the context of the call.
type quietExecClient struct {
	proto.DriverClient
	grpc.ClientStream
	ctx context.Context
}

func (c *quietExecClient) ExecTaskStreaming(ctx context.Context, _ ...grpc.CallOption) (proto.Driver_ExecTaskStreamingClient, error) {
	c.ctx = ctx
	return c, nil
}
func (c *quietExecClient) Send(*proto.ExecTaskStreamingRequest) error { return nil }
func (c *quietExecClient) CloseSend() error                           { return nil }
func (c *quietExecClient) Recv() (*proto.ExecTaskStreamingResponse, error) {
	<-c.ctx.Done()
	return nil, c.ctx.Err()
}

// A session ends with an error of the caller's stream, also when the command
// writes nothing.
func TestExecTaskStreamingRaw_EndsWithCaller(t *testing.T) {
	for _, tty := range []bool{false, true} {
		gone := errors.New("connection reset by peer")
		d := &driverPluginClient{client: &quietExecClient{}, doneCtx: context.Background()}
		done := make(chan error, 1)
		go func() {
			done <- d.ExecTaskStreamingRaw(context.Background(), "task", []string{"sh"}, tty, endedStream{gone})
		}()
		select {
		case err := <-done:
			must.ErrorIs(t, err, gone)
		case <-time.After(5 * time.Second):
			t.Fatalf("the session goes on without its caller, tty %v", tty)
		}
	}
}
