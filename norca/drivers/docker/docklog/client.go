// Copyright (c) HashiCorp, Inc.
// Modifications Copyright (c) 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package docklog

import (
	"context"
	"time"

	"github.com/bacanoo-io/norca/norca/drivers/docker/docklog/proto"
	"github.com/bacanoo-io/norca/norca/helper/pluginutils/grpcutils"
)

const (
	// startTimeout is how long the logger process has to take the start, which
	// it answers before it asks Docker for anything.
	startTimeout = time.Minute

	// stopTimeout is how long it has to stop: the wait for the last output, and
	// some time to close the pipes. The end of the task waits for it.
	stopTimeout = drainTimeout + 5*time.Second
)

// dockerLoggerClient implements the dockerLogger interface for client side requests
type dockerLoggerClient struct {
	client proto.DockerLoggerClient
}

// Start proxies the Start client side func to the protobuf interface
func (c *dockerLoggerClient) Start(opts *StartOpts) error {
	req := &proto.StartRequest{
		Endpoint:    opts.Endpoint,
		ContainerId: opts.ContainerID,
		StdoutFifo:  opts.Stdout,
		StderrFifo:  opts.Stderr,
		Tty:         opts.TTY,

		TlsCert: opts.TLSCert,
		TlsKey:  opts.TLSKey,
		TlsCa:   opts.TLSCA,

		StartTime: opts.StartTime,
	}
	return grpcutils.CallWithLimit(context.Background(), "Start", startTimeout, func(ctx context.Context) error {
		_, err := c.client.Start(ctx, req)
		return err
	})
}

// Stop proxies the Stop client side func to the protobuf interface
func (c *dockerLoggerClient) Stop() error {
	return grpcutils.CallWithLimit(context.Background(), "Stop", stopTimeout, func(ctx context.Context) error {
		_, err := c.client.Stop(ctx, &proto.StopRequest{})
		return err
	})
}
