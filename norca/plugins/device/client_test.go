// Copyright (c) HashiCorp, Inc.
// Modifications Copyright (c) 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package device

import (
	"context"
	"errors"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/bacanoo-io/norca/norca/ci"
	"github.com/bacanoo-io/norca/norca/plugins/base"
	"github.com/bacanoo-io/norca/norca/plugins/device/proto"
	"github.com/hashicorp/go-plugin"
	"github.com/shoenig/test/must"
	"github.com/shoenig/test/wait"
	"google.golang.org/grpc"
)

type errFingerprintStream struct {
	grpc.ClientStream
}

func (errFingerprintStream) Recv() (*proto.FingerprintResponse, error) {
	return nil, errors.New("stream broken")
}

type errStatsStream struct {
	grpc.ClientStream
}

func (errStatsStream) Recv() (*proto.StatsResponse, error) {
	return nil, errors.New("stream broken")
}

// TestDeviceClient_StreamErrorAfterCancel asserts that the stream handlers
// exit when the stream fails after the consumer cancelled and stopped
// reading, instead of blocking on the error send.
func TestDeviceClient_StreamErrorAfterCancel(t *testing.T) {
	ci.Parallel(t)
	d := &devicePluginClient{doneCtx: context.Background()}

	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	fpCh := make(chan *FingerprintResponse, 1)
	fpCh <- &FingerprintResponse{} // a value the consumer never read
	statsCh := make(chan *StatsResponse, 1)
	statsCh <- &StatsResponse{}

	done := make(chan struct{}, 2)
	go func() { d.handleFingerprint(ctx, errFingerprintStream{}, fpCh); done <- struct{}{} }()
	go func() { d.handleStats(ctx, errStatsStream{}, statsCh); done <- struct{}{} }()

	for i := 0; i < 2; i++ {
		select {
		case <-done:
		case <-time.After(5 * time.Second):
			t.Fatal("stream handler blocked on the error send")
		}
	}
}

// A stream that has ended leaves no goroutine, though the context of its caller goes on.
func TestDevicePlugin_EndedStreams(t *testing.T) {
	client, server := plugin.TestPluginGRPCConn(t, false, map[string]plugin.Plugin{
		base.PluginTypeDevice: &PluginDevice{Impl: &MockDevicePlugin{
			MockPlugin: &base.MockPlugin{},
			FingerprintF: func(context.Context) (<-chan *FingerprintResponse, error) {
				ch := make(chan *FingerprintResponse)
				close(ch)
				return ch, nil
			},
			StatsF: func(context.Context, time.Duration) (<-chan *StatsResponse, error) {
				ch := make(chan *StatsResponse)
				close(ch)
				return ch, nil
			},
		}},
	})
	defer server.Stop()
	defer client.Close()
	raw, err := client.Dispense(base.PluginTypeDevice)
	must.NoError(t, err)
	dev := raw.(DevicePlugin)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	for range 10 {
		fingerprints, err := dev.Fingerprint(ctx)
		must.NoError(t, err)
		for range fingerprints {
		}
		stats, err := dev.Stats(ctx, time.Second)
		must.NoError(t, err)
		for range stats {
		}
	}
	joined := func() int {
		buf := make([]byte, 4<<20)
		return strings.Count(string(buf[:runtime.Stack(buf, true)]), "joincontext.(*joinContext).run(")
	}
	must.Wait(t, wait.InitialSuccess(
		wait.BoolFunc(func() bool { return joined() == 0 }),
		wait.Timeout(10*time.Second), wait.Gap(10*time.Millisecond)),
		must.Sprint("goroutines of ended streams are left"))
}
