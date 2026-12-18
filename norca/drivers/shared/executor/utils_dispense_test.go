// Copyright (c) 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

//go:build linux

package executor

import (
	"encoding/json"
	"os"
	"os/exec"
	"syscall"
	"testing"
	"time"

	"github.com/bacanoo-io/norca/norca/ci"
	"github.com/bacanoo-io/norca/norca/helper/testlog"
	"github.com/bacanoo-io/norca/norca/plugins/base"
	"github.com/hashicorp/go-plugin"
	"github.com/shoenig/test/must"
	"github.com/shoenig/test/wait"
)

// TestNewExecutorClient_DispenseFails checks that the executor process is
// stopped when the executor cannot be dispensed from it. The test binary
// serves as the executor (see z_executor_cmd.go); the client asks for a
// plugin the process does not serve.
func TestNewExecutorClient_DispenseFails(t *testing.T) {
	ci.Parallel(t)

	bin, err := os.Executable()
	must.NoError(t, err)
	cfg, err := json.Marshal(&ExecutorConfig{LogFile: t.TempDir() + "/executor.out", LogLevel: "debug"})
	must.NoError(t, err)

	logger := testlog.HCLogger(t)
	cmd := exec.Command(bin, "executor", string(cfg))
	config := &plugin.ClientConfig{
		HandshakeConfig:  base.Handshake,
		Plugins:          map[string]plugin.Plugin{"not-the-executor": &ExecutorPlugin{logger: logger}},
		Cmd:              cmd,
		AllowedProtocols: []plugin.Protocol{plugin.ProtocolGRPC},
		Logger:           logger,
	}
	t.Cleanup(func() {
		if cmd.Process != nil {
			_ = cmd.Process.Kill()
		}
	})

	_, client, err := newExecutorClient(config, logger)
	must.ErrorContains(t, err, "unable to dispense the executor plugin")
	must.Nil(t, client)
	must.NotNil(t, cmd.Process)

	must.Wait(t, wait.InitialSuccess(
		wait.BoolFunc(func() bool {
			return syscall.Kill(cmd.Process.Pid, 0) == syscall.ESRCH
		}),
		wait.Timeout(5*time.Second),
		wait.Gap(50*time.Millisecond),
	), must.Sprint("the executor process is still running"))
}
