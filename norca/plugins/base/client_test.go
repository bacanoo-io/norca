// Copyright (c) 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package base

import (
	"context"
	"testing"
	"testing/synctest"
	"time"

	"github.com/shoenig/test/must"
	"google.golang.org/grpc"
	"google.golang.org/grpc/status"

	"github.com/bacanoo-io/norca/norca/plugins/base/proto"
	"github.com/bacanoo-io/norca/norca/plugins/base/structs"
)

// slowPlugin answers each call after delay.
type slowPlugin struct {
	proto.BasePluginClient
	delay time.Duration
}

func (p *slowPlugin) wait(ctx context.Context) error {
	select {
	case <-time.After(p.delay):
		return nil
	case <-ctx.Done():
		return status.FromContextError(ctx.Err()).Err()
	}
}

func (p *slowPlugin) PluginInfo(ctx context.Context, _ *proto.PluginInfoRequest, _ ...grpc.CallOption) (*proto.PluginInfoResponse, error) {
	return &proto.PluginInfoResponse{Type: proto.PluginType_DEVICE, Name: "slow"}, p.wait(ctx)
}

func (p *slowPlugin) ConfigSchema(ctx context.Context, _ *proto.ConfigSchemaRequest, _ ...grpc.CallOption) (*proto.ConfigSchemaResponse, error) {
	return &proto.ConfigSchemaResponse{}, p.wait(ctx)
}

func (p *slowPlugin) SetConfig(ctx context.Context, _ *proto.SetConfigRequest, _ ...grpc.CallOption) (*proto.SetConfigResponse, error) {
	return &proto.SetConfigResponse{}, p.wait(ctx)
}

// The agent loads its plugins at its start: one that hangs must not hold it up
// for ever, and a slow one must not be taken for one that hangs.
func TestBasePluginClient_Limits(t *testing.T) {
	calls := map[string]func(*BasePluginClient) error{
		"PluginInfo":   func(c *BasePluginClient) error { _, err := c.PluginInfo(); return err },
		"ConfigSchema": func(c *BasePluginClient) error { _, err := c.ConfigSchema(); return err },
		"SetConfig":    func(c *BasePluginClient) error { return c.SetConfig(&Config{}) },
	}
	for name, call := range calls {
		t.Run(name+" slow", func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				must.NoError(t, call(&BasePluginClient{
					Client:  &slowPlugin{delay: 30 * time.Second},
					DoneCtx: t.Context(),
				}))
			})
		})
		t.Run(name+" hangs", func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				start := time.Now()
				err := call(&BasePluginClient{Client: &slowPlugin{delay: 24 * time.Hour}, DoneCtx: t.Context()})
				must.ErrorContains(t, err, "the plugin did not answer "+name)
				must.LessEq(t, 5*time.Minute, time.Since(start))
			})
		})
		t.Run(name+" plugin ends", func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				done, end := context.WithCancel(t.Context())
				time.AfterFunc(time.Second, end)
				err := call(&BasePluginClient{Client: &slowPlugin{delay: 24 * time.Hour}, DoneCtx: done})
				must.EqError(t, err, structs.ErrPluginShutdown.Error())
			})
		})
	}
}
