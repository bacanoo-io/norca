// Copyright (c) 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package docker

import (
	"testing"

	"github.com/bacanoo-io/norca/norca/ci"
	"github.com/shoenig/test/must"
)

func TestDockerDriver_CreateContainerConfig_HostNamespaces(t *testing.T) {
	ci.Parallel(t)

	cases := []struct {
		name            string
		set             func(*TaskConfig)
		allowPrivileged bool
		wantErr         string
	}{
		{name: "ipc host refused", set: func(c *TaskConfig) { c.IPCMode = "host" }, wantErr: `ipc_mode = "host"`},
		{name: "pid host refused", set: func(c *TaskConfig) { c.PidMode = "host" }, wantErr: `pid_mode = "host"`},
		{name: "uts host refused", set: func(c *TaskConfig) { c.UTSMode = "host" }, wantErr: `uts_mode = "host"`},
		{name: "userns host refused", set: func(c *TaskConfig) { c.UsernsMode = "host" }, wantErr: `userns_mode = "host"`},
		{name: "upper case refused", set: func(c *TaskConfig) { c.PidMode = "HOST" }, wantErr: `pid_mode = "HOST"`},
		{name: "first option named", set: func(c *TaskConfig) { c.UTSMode = "host"; c.IPCMode = "host" }, wantErr: `ipc_mode = "host"`},
		{name: "host allowed when privileged", set: func(c *TaskConfig) {
			c.IPCMode, c.PidMode, c.UTSMode, c.UsernsMode = "host", "host", "host", "host"
		}, allowPrivileged: true},
		{name: "container mode stays allowed", set: func(c *TaskConfig) {
			c.IPCMode, c.PidMode = "container:abc", "container:abc"
		}},
		{name: "private modes allowed", set: func(c *TaskConfig) { c.IPCMode = "private"; c.PidMode = "" }},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			task, cfg, _ := dockerTask(t)
			tc.set(cfg)
			must.NoError(t, task.EncodeConcreteDriverConfig(cfg))

			dh := dockerDriverHarness(t, map[string]interface{}{
				"allow_privileged": tc.allowPrivileged,
			})
			driver := dh.Impl().(*Driver)

			c, err := driver.createContainerConfig(task, cfg, "org/repo:0.1")
			if tc.wantErr != "" {
				must.ErrorContains(t, err, tc.wantErr)
				must.ErrorContains(t, err, "allow_privileged")
				return
			}
			must.NoError(t, err)
			must.Eq(t, cfg.IPCMode, c.HostConfig.IpcMode)
			must.Eq(t, cfg.PidMode, c.HostConfig.PidMode)
			must.Eq(t, cfg.UTSMode, c.HostConfig.UTSMode)
			must.Eq(t, cfg.UsernsMode, c.HostConfig.UsernsMode)
		})
	}
}
