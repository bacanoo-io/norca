// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package csi

import (
	"context"
	"maps"
	"net"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"sync/atomic"
	"testing"
	"time"

	csipbv1 "github.com/container-storage-interface/spec/lib/go/csi"
	"github.com/hashicorp/go-hclog"
	"github.com/shoenig/test/must"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/bacanoo-io/norca/norca/ci"
)

// servePlugin runs a plugin on a unix socket and returns the client for it.
func servePlugin(t *testing.T, register func(*grpc.Server)) CSIPlugin {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("CSI plugins listen on unix sockets")
	}
	// short path: a unix socket path has a length limit
	dir, err := os.MkdirTemp("", "csi")
	must.NoError(t, err)
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	sock := filepath.Join(dir, "csi.sock")
	l, err := net.Listen("unix", sock)
	must.NoError(t, err)
	srv := grpc.NewServer()
	register(srv)
	go func() { _ = srv.Serve(l) }()
	t.Cleanup(srv.Stop)
	c := NewClient(sock, hclog.NewNullLogger())
	t.Cleanup(func() { _ = c.Close() })
	return c
}

// startingNode refuses its first call.
type startingNode struct {
	csipbv1.UnimplementedNodeServer
	calls atomic.Int32
}

func (n *startingNode) NodePublishVolume(context.Context, *csipbv1.NodePublishVolumeRequest) (*csipbv1.NodePublishVolumeResponse, error) {
	if n.calls.Add(1) == 1 {
		return nil, status.Error(codes.Unavailable, "starting")
	}
	return &csipbv1.NodePublishVolumeResponse{}, nil
}

func TestClient_PluginNotReadyYet(t *testing.T) {
	ci.Parallel(t)
	node := &startingNode{}
	c := servePlugin(t, func(srv *grpc.Server) { csipbv1.RegisterNodeServer(srv, node) })
	must.NoError(t, c.NodePublishVolume(context.Background(), &NodePublishVolumeRequest{
		ExternalID: "v", TargetPath: "/t",
		VolumeCapability: &VolumeCapability{AccessType: VolumeAccessTypeMount, AccessMode: VolumeAccessModeSingleNodeWriter},
	}))
	must.Eq(t, 2, node.calls.Load())
}

func TestRetryInterceptor(t *testing.T) {
	ci.Parallel(t)
	const stage, probe = "/csi.v1.Node/NodeStageVolume", "/csi.v1.Identity/Probe"
	answer := func(code codes.Code) func(context.Context) error {
		return func(context.Context) error { return status.Error(code, "answer") }
	}
	hang := func(ctx context.Context) error {
		<-ctx.Done()
		return status.FromContextError(ctx.Err()).Err()
	}
	for name, tc := range map[string]struct {
		method string
		answer func(context.Context) error
		calls  int
		code   codes.Code
	}{
		"unavailable":                 {stage, answer(codes.Unavailable), 3, codes.Unavailable},
		"no answer":                   {stage, hang, 3, codes.DeadlineExceeded},
		"success":                     {stage, answer(codes.OK), 1, codes.OK},
		"no room":                     {stage, answer(codes.ResourceExhausted), 1, codes.ResourceExhausted},
		"works on it":                 {stage, answer(codes.Aborted), 1, codes.Aborted},
		"internal error":              {stage, answer(codes.Internal), 1, codes.Internal},
		"time limit inside of plugin": {stage, answer(codes.DeadlineExceeded), 1, codes.DeadlineExceeded},
		"health check":                {probe, answer(codes.Unavailable), 1, codes.Unavailable},
	} {
		t.Run(name, func(t *testing.T) {
			calls := 0
			err := retryInterceptor(50*time.Millisecond, time.Millisecond)(context.Background(), tc.method, nil, nil, nil,
				func(ctx context.Context, _ string, _, _ any, _ *grpc.ClientConn, _ ...grpc.CallOption) error {
					calls++
					return tc.answer(ctx)
				})
			must.Eq(t, tc.code, status.Code(err))
			must.Eq(t, tc.calls, calls)
		})
	}
}

// The end of the caller's context ends the tries, also in the wait between two.
func TestRetryInterceptor_CallerGone(t *testing.T) {
	ci.Parallel(t)
	ctx, cancel := context.WithCancel(context.Background())
	calls, start := 0, time.Now()
	err := retryInterceptor(time.Minute, time.Minute)(ctx, "/csi.v1.Node/NodeStageVolume", nil, nil, nil,
		func(context.Context, string, any, any, *grpc.ClientConn, ...grpc.CallOption) error {
			calls++
			time.AfterFunc(20*time.Millisecond, cancel)
			return status.Error(codes.Unavailable, "starting")
		})
	must.Error(t, err)
	must.Eq(t, 1, calls)
	must.Less(t, 10*time.Second, time.Since(start))
}

// Every call of the protocol is either repeated or known as one that is not: a call that a new
// version of the protocol brings needs the decision.
func TestRepeatable_AllCalls(t *testing.T) {
	ci.Parallel(t)
	srv := grpc.NewServer()
	csipbv1.RegisterIdentityServer(srv, &csipbv1.UnimplementedIdentityServer{})
	csipbv1.RegisterControllerServer(srv, &csipbv1.UnimplementedControllerServer{})
	csipbv1.RegisterNodeServer(srv, &csipbv1.UnimplementedNodeServer{})
	var once []string
	unknown := maps.Clone(repeatable)
	for _, service := range srv.GetServiceInfo() {
		for _, method := range service.Methods {
			if !repeatable[method.Name] {
				once = append(once, method.Name)
			}
			delete(unknown, method.Name)
		}
	}
	slices.Sort(once)
	must.Eq(t, []string{"ControllerGetCapabilities", "GetPluginCapabilities", "GetPluginInfo",
		"NodeGetCapabilities", "NodeGetInfo", "NodeGetVolumeStats", "Probe"}, once)
	must.MapEmpty(t, unknown)
}
