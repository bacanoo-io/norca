// Copyright (c) HashiCorp, Inc.
// Modifications Copyright (c) 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package base

import (
	"context"
	"fmt"
	"time"

	"github.com/bacanoo-io/norca/norca/helper/pluginutils/grpcutils"
	"github.com/bacanoo-io/norca/norca/plugins/base/proto"
	"github.com/bacanoo-io/norca/norca/plugins/shared/hclspec"
)

// The agent waits for these calls when it loads its plugins. The limits are for
// a plugin that hangs, not for a slow one on a busy host (Norca).
const (
	// infoTimeout is for what the plugin knows by itself.
	infoTimeout = time.Minute

	// setConfigTimeout is longer, as a plugin may look for its devices or
	// connect to a service with its new configuration.
	setConfigTimeout = 5 * time.Minute
)

// BasePluginClient implements the client side of a remote base plugin, using
// gRPC to communicate to the remote plugin.
type BasePluginClient struct {
	Client proto.BasePluginClient

	// DoneCtx is closed when the plugin exits
	DoneCtx context.Context
}

func (b *BasePluginClient) PluginInfo() (*PluginInfoResponse, error) {
	var presp *proto.PluginInfoResponse
	err := grpcutils.CallWithLimit(b.DoneCtx, "PluginInfo", infoTimeout, func(ctx context.Context) (err error) {
		presp, err = b.Client.PluginInfo(ctx, &proto.PluginInfoRequest{})
		return err
	})
	if err != nil {
		return nil, err
	}

	var ptype string
	switch presp.GetType() {
	case proto.PluginType_DRIVER:
		ptype = PluginTypeDriver
	case proto.PluginType_DEVICE:
		ptype = PluginTypeDevice
	default:
		return nil, fmt.Errorf("plugin is of unknown type: %q", presp.GetType().String())
	}

	resp := &PluginInfoResponse{
		Type:              ptype,
		PluginApiVersions: presp.GetPluginApiVersions(),
		PluginVersion:     presp.GetPluginVersion(),
		Name:              presp.GetName(),
	}

	return resp, nil
}

func (b *BasePluginClient) ConfigSchema() (*hclspec.Spec, error) {
	var presp *proto.ConfigSchemaResponse
	err := grpcutils.CallWithLimit(b.DoneCtx, "ConfigSchema", infoTimeout, func(ctx context.Context) (err error) {
		presp, err = b.Client.ConfigSchema(ctx, &proto.ConfigSchemaRequest{})
		return err
	})
	if err != nil {
		return nil, err
	}

	return presp.GetSpec(), nil
}

func (b *BasePluginClient) SetConfig(c *Config) error {
	return grpcutils.CallWithLimit(b.DoneCtx, "SetConfig", setConfigTimeout, func(ctx context.Context) error {
		_, err := b.Client.SetConfig(ctx, &proto.SetConfigRequest{
			MsgpackConfig:    c.PluginConfig,
			NomadConfig:      c.AgentConfig.toProto(),
			PluginApiVersion: c.ApiVersion,
		})
		return err
	})
}
