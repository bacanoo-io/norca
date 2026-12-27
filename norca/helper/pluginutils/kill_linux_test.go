// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package pluginutils

import (
	"context"
	"os"
	"os/exec"
	"strconv"
	"syscall"
	"testing"
	"time"

	hclog "github.com/hashicorp/go-hclog"
	plugin "github.com/hashicorp/go-plugin"
	"github.com/shoenig/test/must"
	"google.golang.org/grpc"
)

var testHandshake = plugin.HandshakeConfig{
	ProtocolVersion: 1, MagicCookieKey: "NORCA_TEST_KILL_PLUGIN", MagicCookieValue: "1",
}

// testPlugins has a plugin, by which go-plugin knows that it serves gRPC.
var testPlugins = plugin.PluginSet{"test": &grpcPlugin{}}

type grpcPlugin struct {
	plugin.NetRPCUnsupportedPlugin
}

func (*grpcPlugin) GRPCServer(*plugin.GRPCBroker, *grpc.Server) error { return nil }

func (*grpcPlugin) GRPCClient(context.Context, *plugin.GRPCBroker, *grpc.ClientConn) (any, error) {
	return nil, nil
}

// TestMain makes the test binary a plugin when it is started as one.
func TestMain(m *testing.M) {
	if os.Getenv(testHandshake.MagicCookieKey) != "" {
		plugin.Serve(&plugin.ServeConfig{
			HandshakeConfig: testHandshake,
			Plugins:         testPlugins,
			GRPCServer:      plugin.DefaultGRPCServer,
			Logger:          hclog.NewNullLogger(),
		})
		return
	}
	os.Exit(m.Run())
}

func startPlugin(t *testing.T, reattach *plugin.ReattachConfig) (*plugin.Client, int) {
	t.Helper()
	config := &plugin.ClientConfig{
		HandshakeConfig:  testHandshake,
		Plugins:          testPlugins,
		AllowedProtocols: []plugin.Protocol{plugin.ProtocolGRPC},
		Logger:           hclog.NewNullLogger(),
		Reattach:         reattach,
	}
	if reattach == nil {
		config.Cmd = exec.Command(os.Args[0])
	}
	client := plugin.NewClient(config)
	_, err := client.Client()
	must.NoError(t, err)
	pid, err := strconv.Atoi(client.ID())
	must.NoError(t, err)
	t.Cleanup(func() {
		if !client.Exited() {
			_ = syscall.Kill(pid, syscall.SIGKILL)
		}
	})
	return client, pid
}

func TestKill(t *testing.T) {
	const ask, wait = time.Second, 10 * time.Second

	t.Run("a process that answers ends by itself", func(t *testing.T) {
		client, _ := startPlugin(t, nil)
		must.True(t, kill(client, wait, time.Millisecond))
		must.True(t, client.Exited())
		must.True(t, kill(client, wait, wait)) // again
	})

	t.Run("a process that stands still is killed", func(t *testing.T) {
		client, pid := startPlugin(t, nil)
		must.NoError(t, syscall.Kill(pid, syscall.SIGSTOP))
		start := time.Now()
		must.True(t, kill(client, ask, wait))
		must.Less(t, wait, time.Since(start))
		must.True(t, client.Exited())
	})

	t.Run("also one that another client started", func(t *testing.T) {
		client, pid := startPlugin(t, nil)
		again, samePID := startPlugin(t, client.ReattachConfig())
		must.Eq(t, pid, samePID)
		must.NoError(t, syscall.Kill(pid, syscall.SIGSTOP))
		must.True(t, kill(again, ask, wait))
		must.True(t, again.Exited())
	})

	t.Run("a client that started nothing", func(t *testing.T) {
		must.True(t, kill(plugin.NewClient(&plugin.ClientConfig{}), ask, wait))
	})
}

// A process that does not end holds the caller for the two limits only.
func TestKill_Limit(t *testing.T) {
	client, pid := startPlugin(t, nil)
	must.NoError(t, syscall.Kill(pid, syscall.SIGSTOP))
	start := time.Now()
	must.False(t, kill(client, 100*time.Millisecond, 0))
	must.Less(t, 5*time.Second, time.Since(start))
}
