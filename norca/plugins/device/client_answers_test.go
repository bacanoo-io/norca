// Copyright (c) 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package device

import (
	"context"
	"testing"
	"testing/synctest"
	"time"

	"github.com/shoenig/test/must"
	"google.golang.org/grpc"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/bacanoo-io/norca/norca/plugins/device/proto"
)

// answeringPlugin answers a reservation with resp after delay.
type answeringPlugin struct {
	proto.DevicePluginClient
	delay time.Duration
	resp  *proto.ReserveResponse
}

func (p *answeringPlugin) Reserve(ctx context.Context, _ *proto.ReserveRequest, _ ...grpc.CallOption) (*proto.ReserveResponse, error) {
	select {
	case <-time.After(p.delay):
		return p.resp, nil
	case <-ctx.Done():
		return nil, status.FromContextError(ctx.Err()).Err()
	}
}

// A device may need nothing in the container.
func TestDevicePluginClient_ReserveEmptyAnswer(t *testing.T) {
	c := &devicePluginClient{client: &answeringPlugin{resp: &proto.ReserveResponse{}}, doneCtx: t.Context()}
	res, err := c.Reserve([]string{"a"})
	must.NoError(t, err)
	must.Eq(t, &ContainerReservation{}, res)
}

func TestDevicePluginClient_ReserveLimit(t *testing.T) {
	t.Run("slow", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			c := &devicePluginClient{
				client:  &answeringPlugin{delay: 2 * time.Minute, resp: &proto.ReserveResponse{}},
				doneCtx: t.Context(),
			}
			_, err := c.Reserve([]string{"a"})
			must.NoError(t, err)
		})
	})
	t.Run("hangs", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			c := &devicePluginClient{client: &answeringPlugin{delay: 24 * time.Hour}, doneCtx: t.Context()}
			start := time.Now()
			_, err := c.Reserve([]string{"a"})
			must.ErrorContains(t, err, "the plugin did not answer Reserve")
			must.LessEq(t, reserveTimeout, time.Since(start))
		})
	})
}

// Statistics without a time are kept, as those of now.
func TestConvertProtoDeviceStats_NoTime(t *testing.T) {
	before := time.Now()
	stats := convertProtoDeviceStats(&proto.DeviceStats{})
	must.NotNil(t, stats)
	must.False(t, stats.Timestamp.Before(before))

	want := time.Unix(1766800000, 0).UTC()
	stats = convertProtoDeviceStats(&proto.DeviceStats{Timestamp: timestamppb.New(want)})
	must.Eq(t, want, stats.Timestamp)
}
