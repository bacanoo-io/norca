// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package executor

import (
	"context"
	"testing"

	"github.com/bacanoo-io/norca/norca/ci"
	"github.com/bacanoo-io/norca/norca/drivers/shared/executor/proto"
	"github.com/shoenig/test/must"
	"google.golang.org/grpc"
	"google.golang.org/protobuf/types/known/timestamppb"
)

// waitClient answers Wait at once and keeps the context of the call.
type waitClient struct {
	proto.ExecutorClient
	ctx context.Context
}

func (c *waitClient) Wait(ctx context.Context, _ *proto.WaitRequest, _ ...grpc.CallOption) (*proto.WaitResponse, error) {
	c.ctx = ctx
	return &proto.WaitResponse{Process: &proto.ProcessState{Time: timestamppb.Now()}}, nil
}

// The context of a call that is over has ended, and with it the goroutine behind it,
// though the context of the caller goes on.
func TestGRPCExecutorClient_Wait_EndsContext(t *testing.T) {
	ci.Parallel(t)

	client := &waitClient{}
	_, err := (&grpcExecutorClient{client: client, doneCtx: context.Background()}).Wait(t.Context())
	must.NoError(t, err)
	must.ErrorIs(t, client.ctx.Err(), context.Canceled)
}
